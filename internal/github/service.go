package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
	"golang.org/x/oauth2"
)

// Browser opens URLs in the learner's web browser for GitHub's device sign-in.
type Browser interface {
	OpenURL(url string) error
}

// BusyChecker reports whether a workspace currently has an active tutor or
// writer thread. Background sync skips busy workspaces so git never moves files
// out from under a running agent.
type BusyChecker interface {
	IsBusy(wsID string) bool
}

// SyncState describes a workspace's current GitHub sync state.
type SyncState string

const (
	StateLocal    SyncState = "local"    // not linked to a GitHub repository
	StateSynced   SyncState = "synced"   // linked and up to date
	StateSyncing  SyncState = "syncing"  // sync currently in progress
	StateConflict SyncState = "conflict" // diverged with conflicting edits; needs user choice
	StateError    SyncState = "error"    // last sync failed (e.g. offline)
)

type busyPolicy int

const (
	checkBusy  busyPolicy = iota // defer if an agent thread is running
	ignoreBusy                   // manual call already checked or user forced
)

// Account is the GitHub sync setup shown in Settings and Home.
type Account struct {
	Configured   bool              `json:"configured"`
	GitInstalled bool              `json:"gitInstalled"`
	User         string            `json:"user,omitempty"`
	Mode         settings.SyncMode `json:"mode"`
	Problem      string            `json:"problem,omitempty"`
}

// WorkspaceStatus is one workspace's GitHub sync state for the UI.
type WorkspaceStatus struct {
	WorkspaceID  string    `json:"workspaceId"`
	State        SyncState `json:"state"`
	RepoURL      string    `json:"repoUrl,omitempty"`
	LastSyncedAt time.Time `json:"lastSyncedAt,omitzero"`
	Error        string    `json:"error,omitempty"`
	Conflicts    []string  `json:"conflicts"`
}

// Service manages GitHub authentication, repository linking, and automatic
// background synchronization for Tutortop workspaces.
type Service struct {
	store    *workspace.Store
	settings *settings.Store
	tokens   *tokenStore
	deleted  *deletedStore
	api      *apiClient
	browser  Browser
	busy     BusyChecker

	// Scheduler durations; overridable in tests.
	milestoneDelay  time.Duration
	inactivityDelay time.Duration
	idlePullEvery   time.Duration
	shutdownTimeout time.Duration

	mu           sync.Mutex
	signIn       *oauth2.DeviceAuthResponse
	cancelSignIn context.CancelFunc
	signInGen    uint64
	authExpired  bool
	statuses     map[string]WorkspaceStatus
	timers       map[string]*time.Timer
	timerDue     map[string]time.Time
	pendingBusy  map[string]bool
	stopped      bool

	stopOnce sync.Once
	runCtx   context.Context
	stopRun  context.CancelFunc
	wg       sync.WaitGroup
}

// NewService builds the GitHub sync service. configDir holds github.json and
// github-deleted.json.
func NewService(store *workspace.Store, settingsStore *settings.Store, configDir string, browser Browser, busy BusyChecker) *Service {
	runCtx, stopRun := context.WithCancel(context.Background())
	return &Service{
		store:           store,
		settings:        settingsStore,
		tokens:          newTokenStore(configDir),
		deleted:         newDeletedStore(configDir),
		api:             newAPIClient(),
		browser:         browser,
		busy:            busy,
		milestoneDelay:  defaultMilestoneDelay,
		inactivityDelay: defaultInactivityDelay,
		idlePullEvery:   defaultIdlePullEvery,
		shutdownTimeout: defaultShutdownTimeout,
		statuses:        map[string]WorkspaceStatus{},
		timers:          map[string]*time.Timer{},
		timerDue:        map[string]time.Time{},
		pendingBusy:     map[string]bool{},
		runCtx:          runCtx,
		stopRun:         stopRun,
	}
}

// Account returns the cached GitHub sync configuration without making live
// network calls, so Home and Settings stay responsive offline.
func (s *Service) Account() (Account, error) {
	acct := Account{
		Configured:   s.api.clientID() != "",
		GitInstalled: workspace.GitAvailable(),
		Mode:         s.settings.Load().SyncMode,
	}
	rec, _, err := s.tokens.load()
	if err != nil {
		return acct, err
	}
	if rec.Token == "" {
		return acct, nil
	}
	acct.User = rec.User
	s.mu.Lock()
	expired := s.authExpired
	s.mu.Unlock()
	if expired {
		acct.Problem = ErrAuthExpired.Error()
	}
	return acct, nil
}

// SignIn starts GitHub's OAuth Device Flow and returns the one-time user code.
func (s *Service) SignIn(ctx context.Context) (DeviceCode, error) {
	da, err := s.api.startDeviceFlow(ctx)
	if err != nil {
		return DeviceCode{}, err
	}
	s.mu.Lock()
	if s.cancelSignIn != nil {
		s.cancelSignIn()
		s.cancelSignIn = nil
	}
	s.signIn = da
	s.mu.Unlock()
	return DeviceCode{UserCode: da.UserCode, VerificationURI: da.VerificationURI}, nil
}

// FinishSignIn opens GitHub's verification page and polls until the learner
// approves the device code or it expires.
func (s *Service) FinishSignIn(ctx context.Context) (Account, error) {
	pollCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	da := s.signIn
	var myGen uint64
	if da != nil {
		if s.cancelSignIn != nil {
			s.cancelSignIn()
		}
		s.signInGen++
		myGen = s.signInGen
		s.cancelSignIn = cancel
	}
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		if s.signInGen == myGen {
			s.cancelSignIn = nil
		}
		s.mu.Unlock()
	}()
	if da == nil {
		return Account{}, errors.New("start signing in first")
	}
	if s.browser != nil {
		_ = s.browser.OpenURL(da.VerificationURI) // best effort; URL is also shown in Settings
	}
	rec, err := s.api.pollDeviceFlow(pollCtx, da)
	if err != nil {
		return Account{}, err
	}
	user, err := s.api.currentUser(pollCtx, rec.Token)
	if err != nil {
		return Account{}, fmt.Errorf("reading GitHub account: %w", err)
	}
	rec.User = user
	if err := s.tokens.save(rec); err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	s.signIn = nil
	s.authExpired = false
	s.mu.Unlock()

	prefs := s.settings.Load()
	if prefs.SyncMode == settings.SyncOff {
		prefs.SyncMode = settings.SyncSelected
		_ = s.settings.Save(prefs) // best effort; sign-in still succeeded
	}
	events.Emit(events.SyncChanged, events.Sync{})
	return Account{
		Configured:   true,
		GitInstalled: workspace.GitAvailable(),
		User:         user,
		Mode:         prefs.SyncMode,
	}, nil
}

// SignOut clears the stored GitHub token, cancels in-flight sign-ins and timers,
// clears cached statuses, and switches sync mode to Local only.
func (s *Service) SignOut() error {
	s.mu.Lock()
	s.signIn = nil
	s.authExpired = false
	if s.cancelSignIn != nil {
		s.cancelSignIn()
		s.cancelSignIn = nil
	}
	for id, t := range s.timers {
		t.Stop()
		delete(s.timers, id)
	}
	clear(s.timerDue)
	clear(s.pendingBusy)
	clear(s.statuses)
	s.mu.Unlock()

	if err := s.tokens.clear(); err != nil {
		return err
	}
	prefs := s.settings.Load()
	if prefs.SyncMode != settings.SyncOff {
		prefs.SyncMode = settings.SyncOff
		_ = s.settings.Save(prefs) // best effort; token is already removed
	}
	events.Emit(events.SyncChanged, events.Sync{})
	return nil
}

// WorkspaceStatus returns the current sync status of wsID.
func (s *Service) WorkspaceStatus(wsID string) WorkspaceStatus {
	s.mu.Lock()
	st, ok := s.statuses[wsID]
	s.mu.Unlock()
	if ok {
		return normalizeStatus(st)
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return normalizeStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateLocal})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	origin := w.OriginURL(ctx)
	if origin == "" {
		return normalizeStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateLocal})
	}
	return normalizeStatus(WorkspaceStatus{
		WorkspaceID: wsID,
		State:       StateSynced,
		RepoURL:     repoHTMLURL(origin),
	})
}

// Statuses returns the sync status of every local workspace.
func (s *Service) Statuses() map[string]WorkspaceStatus {
	out := map[string]WorkspaceStatus{}
	list, err := s.store.List()
	if err != nil {
		return out
	}
	for _, sum := range list {
		out[sum.ID] = s.WorkspaceStatus(sum.ID)
	}
	return out
}

// LinkWorkspace creates (or adopts) a private GitHub repository for wsID, sets
// it as origin, and pushes the workspace.
func (s *Service) LinkWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	if !workspace.GitAvailable() {
		return WorkspaceStatus{}, workspace.ErrMissingGit
	}
	if s.isBusy(wsID) {
		return WorkspaceStatus{}, ErrBusy
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	return s.linkAndSync(ctx, w, rec, ignoreBusy)
}

// UnlinkWorkspace removes the local origin remote without deleting the GitHub
// repository.
func (s *Service) UnlinkWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	if err := w.RemoveOrigin(ctx); err != nil {
		return WorkspaceStatus{}, err
	}
	st := normalizeStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateLocal})
	s.setStatus(st)
	return st, nil
}

// SyncWorkspace syncs one workspace. In SyncAll mode it links unlinked
// workspaces automatically.
func (s *Service) SyncWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	if !workspace.GitAvailable() {
		return WorkspaceStatus{}, workspace.ErrMissingGit
	}
	if s.isBusy(wsID) {
		return WorkspaceStatus{}, ErrBusy
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	return s.syncWorkspace(ctx, w, rec, s.settings.Load().SyncMode, ignoreBusy)
}

// SyncAll syncs every linked workspace. In SyncAll mode it also links unlinked
// local workspaces and clones remote workspaces that are not yet on this PC
// (skipping ones the learner explicitly deleted locally).
func (s *Service) SyncAll(ctx context.Context) error {
	mode := s.settings.Load().SyncMode
	if mode == settings.SyncOff {
		return nil
	}
	if !workspace.GitAvailable() {
		return workspace.ErrMissingGit
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return err
	}
	list, err := s.store.List()
	if err != nil {
		return err
	}
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)
	for _, sum := range list {
		if s.isBusy(sum.ID) {
			s.markPendingBusy(sum.ID)
			continue
		}
		id := sum.ID
		wg.Go(func() {
			w, err := s.store.Open(id)
			if err != nil {
				return
			}
			if _, err := s.syncWorkspace(ctx, w, rec, mode, checkBusy); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if mode == settings.SyncAll {
		if err := s.cloneMissingRemotes(ctx, rec.Token); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoteWorkspaces lists GitHub repositories tagged tutortop-workspace that do
// not yet exist in the local workspaces folder (matched by folder ID or origin
// repository URL).
func (s *Service) RemoteWorkspaces(ctx context.Context) ([]RemoteWorkspace, error) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return []RemoteWorkspace{}, nil
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return []RemoteWorkspace{}, err
	}
	repos, err := s.api.listWorkspaceRepos(ctx, rec.Token)
	if err != nil {
		s.noteAuthError(err)
		return []RemoteWorkspace{}, err
	}
	localIDs, localRepos := s.localInventory(ctx)
	missing := []RemoteWorkspace{}
	for _, r := range repos {
		if localIDs[normalizeID(r.WorkspaceID)] || localRepos[strings.ToLower(r.Repo)] {
			continue
		}
		missing = append(missing, r)
	}
	return missing, nil
}

// DownloadWorkspace clones a synced GitHub repository into the local
// workspaces folder and returns its workspace id.
func (s *Service) DownloadWorkspace(ctx context.Context, repoFullName string) (string, error) {
	if !workspace.GitAvailable() {
		return "", workspace.ErrMissingGit
	}
	owner, name, ok := strings.Cut(repoFullName, "/")
	if !ok || owner == "" || name == "" {
		return "", fmt.Errorf("invalid repository name %q", repoFullName)
	}
	wsID := strings.TrimPrefix(name, repoPrefix)
	if !workspace.ValidName(wsID) {
		return "", fmt.Errorf("invalid workspace repository %q", repoFullName)
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return "", err
	}
	repo, err := s.api.getRepo(ctx, rec.Token, owner, name)
	if err != nil {
		s.noteAuthError(err)
		return "", fmt.Errorf("reading %s from GitHub: %w", repoFullName, err)
	}
	if !repo.Private {
		return "", fmt.Errorf("GitHub repository %s is public; Tutortop only downloads private workspace repositories", repo.FullName)
	}
	if !slices.Contains(repo.Topics, workspaceTopic) {
		return "", fmt.Errorf("GitHub repository %s does not carry the %s topic", repo.FullName, workspaceTopic)
	}
	_ = s.deleted.remove(repo.FullName) // explicit download re-enables SyncAll
	return s.cloneRemote(ctx, repo.toRemote(wsID), rec.Token)
}

// ResolveConflict resolves a sync conflict by keeping local changes or taking
// GitHub's version, then pushes the resulting merge commit.
func (s *Service) ResolveConflict(ctx context.Context, wsID string, choice workspace.ConflictChoice) (WorkspaceStatus, error) {
	if !choice.Valid() {
		return WorkspaceStatus{}, fmt.Errorf("unknown conflict choice %q", choice)
	}
	if !workspace.GitAvailable() {
		return WorkspaceStatus{}, workspace.ErrMissingGit
	}
	if s.isBusy(wsID) {
		return WorkspaceStatus{}, ErrBusy
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	repoURL := repoHTMLURL(w.OriginURL(ctx))
	s.setStatus(normalizeStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateSyncing, RepoURL: repoURL}))
	if err := w.ResolveConflict(ctx, rec.Token, choice); err != nil {
		return s.failStatus(wsID, repoURL, err), err
	}
	st := normalizeStatus(WorkspaceStatus{
		WorkspaceID:  wsID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
	})
	s.setStatus(st)
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: wsID})
	return st, nil
}

// NotifyOpen triggers a background pull when the learner opens a workspace.
func (s *Service) NotifyOpen(wsID string) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.goRun(func() {
		ctx, cancel := context.WithTimeout(s.runCtx, 30*time.Second)
		defer cancel()
		s.syncIfIdle(ctx, wsID)
	})
}

func (s *Service) syncWorkspace(ctx context.Context, w *workspace.Workspace, rec tokenRecord, mode settings.SyncMode, policy busyPolicy) (WorkspaceStatus, error) {
	if w.OriginURL(ctx) == "" {
		if mode == settings.SyncAll {
			return s.linkAndSync(ctx, w, rec, policy)
		}
		return normalizeStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateLocal}), nil
	}
	return s.syncLinked(ctx, w, rec.Token, "", policy)
}

func (s *Service) linkAndSync(ctx context.Context, w *workspace.Workspace, rec tokenRecord, policy busyPolicy) (WorkspaceStatus, error) {
	s.setStatus(normalizeStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateSyncing}))
	repo, err := s.api.ensureRepo(ctx, rec.Token, rec.User, w.ID, w.Meta.Title)
	if err != nil {
		s.noteAuthError(err)
		return s.failStatus(w.ID, "", err), err
	}
	_ = s.deleted.remove(repo.FullName) // explicit link clears any earlier local deletion record
	if err := w.SetOrigin(ctx, repo.CloneURL); err != nil {
		return s.failStatus(w.ID, repo.HTMLURL, err), err
	}
	return s.syncLinked(ctx, w, rec.Token, repo.HTMLURL, policy)
}

func (s *Service) syncLinked(ctx context.Context, w *workspace.Workspace, token, hintURL string, policy busyPolicy) (WorkspaceStatus, error) {
	prev, hadPrev := s.cachedStatus(w.ID)
	repoURL := cmp.Or(repoHTMLURL(w.OriginURL(ctx)), hintURL, prev.RepoURL)
	s.setStatus(normalizeStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateSyncing, RepoURL: repoURL}))

	var canMutate func() bool
	if policy == checkBusy {
		canMutate = func() bool { return !s.isBusy(w.ID) }
	}
	res, err := w.SyncRemote(ctx, token, canMutate)
	if res.Pulled {
		// Always refresh the UI when remote commits landed on disk, even if a
		// follow-up push failed.
		events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	}
	if res.Skipped {
		s.markPendingBusy(w.ID)
		restored := prev
		if !hadPrev || prev.State == StateSyncing {
			restored = WorkspaceStatus{WorkspaceID: w.ID, State: StateSynced, RepoURL: repoURL}
		}
		restored = normalizeStatus(restored)
		s.setStatus(restored)
		return restored, nil
	}
	if errors.Is(err, workspace.ErrConflict) {
		st := normalizeStatus(WorkspaceStatus{
			WorkspaceID: w.ID,
			State:       StateConflict,
			RepoURL:     repoURL,
			Error:       "Conflicting edits on another device. Choose which version to keep.",
			Conflicts:   res.Conflicts,
		})
		s.setStatus(st)
		return st, workspace.ErrConflict
	}
	if err != nil {
		return s.failStatus(w.ID, repoURL, err), err
	}
	st := normalizeStatus(WorkspaceStatus{
		WorkspaceID:  w.ID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
	})
	s.setStatus(st)
	return st, nil
}

func (s *Service) cloneMissingRemotes(ctx context.Context, token string) error {
	repos, err := s.api.listWorkspaceRepos(ctx, token)
	if err != nil {
		s.noteAuthError(err)
		return err
	}
	localIDs, localRepos := s.localInventory(ctx)
	deleted := s.deleted.load()
	var errs []error
	for _, r := range repos {
		if localIDs[normalizeID(r.WorkspaceID)] || localRepos[strings.ToLower(r.Repo)] || deleted[r.Repo] {
			continue
		}
		if _, err := s.cloneRemote(ctx, r, token); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) cloneRemote(ctx context.Context, r RemoteWorkspace, token string) (string, error) {
	w, err := s.store.Clone(ctx, r.cloneURL, r.WorkspaceID, token)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", r.Title, err)
	}
	s.setStatus(normalizeStatus(WorkspaceStatus{
		WorkspaceID:  w.ID,
		State:        StateSynced,
		RepoURL:      r.htmlURL,
		LastSyncedAt: time.Now(),
	}))
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	return w.ID, nil
}

func (s *Service) localInventory(ctx context.Context) (ids, repos map[string]bool) {
	ids = map[string]bool{}
	repos = map[string]bool{}
	list, err := s.store.List()
	if err != nil {
		return ids, repos
	}
	for _, sum := range list {
		ids[normalizeID(sum.ID)] = true
		if w, err := s.store.Open(sum.ID); err == nil {
			if repo := repoFullName(w.OriginURL(ctx)); repo != "" {
				repos[strings.ToLower(repo)] = true
			}
		}
	}
	return ids, repos
}

func (s *Service) validateToken(ctx context.Context) {
	rec, gen, err := s.tokens.load()
	if err != nil || rec.Token == "" {
		return
	}
	user, err := s.api.currentUser(ctx, rec.Token)
	if err != nil {
		s.noteAuthError(err)
		return
	}
	s.mu.Lock()
	wasExpired := s.authExpired
	s.authExpired = false
	s.mu.Unlock()
	if user != rec.User {
		rec.User = user
		_ = s.tokens.saveIfGen(gen, rec) // best effort; skip if SignOut raced us
	}
	if wasExpired {
		events.Emit(events.SyncChanged, events.Sync{})
	}
}

func (s *Service) requireAuth(ctx context.Context) (tokenRecord, error) {
	rec, gen, err := s.tokens.load()
	if err != nil {
		return tokenRecord{}, err
	}
	if rec.Token == "" {
		return tokenRecord{}, ErrNotSignedIn
	}
	if rec.User == "" {
		user, err := s.api.currentUser(ctx, rec.Token)
		if err != nil {
			s.noteAuthError(err)
			return tokenRecord{}, err
		}
		rec.User = user
		_ = s.tokens.saveIfGen(gen, rec) // best effort; skip if SignOut raced us
	}
	return rec, nil
}

func (s *Service) noteAuthError(err error) {
	if !errors.Is(err, ErrAuthExpired) {
		return
	}
	s.mu.Lock()
	changed := !s.authExpired
	s.authExpired = true
	s.mu.Unlock()
	if changed {
		events.Emit(events.SyncChanged, events.Sync{})
	}
}

func (s *Service) cachedStatus(wsID string) (WorkspaceStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.statuses[wsID]
	return st, ok
}

func (s *Service) setStatus(st WorkspaceStatus) {
	st = normalizeStatus(st)
	s.mu.Lock()
	s.statuses[st.WorkspaceID] = st
	s.mu.Unlock()
	events.Emit(events.SyncChanged, events.Sync{
		Workspace:    st.WorkspaceID,
		State:        string(st.State),
		RepoURL:      st.RepoURL,
		LastSyncedAt: st.LastSyncedAt,
		Error:        st.Error,
		Conflicts:    st.Conflicts,
	})
}

func (s *Service) failStatus(wsID, repoURL string, err error) WorkspaceStatus {
	st := normalizeStatus(WorkspaceStatus{
		WorkspaceID: wsID,
		State:       StateError,
		RepoURL:     repoURL,
		Error:       err.Error(),
	})
	s.setStatus(st)
	return st
}

func normalizeStatus(st WorkspaceStatus) WorkspaceStatus {
	if st.Conflicts == nil {
		st.Conflicts = []string{}
	}
	return st
}

func normalizeID(id string) string {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(id)
	}
	return id
}

// repoHTMLURL turns a GitHub HTTPS clone URL into a browser URL, or "" for
// non-GitHub remotes.
func repoHTMLURL(remoteURL string) string {
	u := strings.TrimSpace(remoteURL)
	if !strings.HasPrefix(u, "https://github.com/") {
		return ""
	}
	return strings.TrimSuffix(u, ".git")
}

// repoFullName extracts "owner/name" from a GitHub HTTPS remote URL, or "" for
// other URLs (such as local test bare repos).
func repoFullName(remoteURL string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(remoteURL), "https://github.com/")
	if !ok {
		return ""
	}
	return strings.TrimSuffix(rest, ".git")
}
