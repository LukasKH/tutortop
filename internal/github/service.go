package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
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
	LastSyncedAt time.Time `json:"lastSyncedAt,omitempty"`
	Error        string    `json:"error,omitempty"`
	Conflicts    []string  `json:"conflicts"`
}

// Service manages GitHub authentication, repository linking, and automatic
// background synchronization for Tutortop workspaces.
type Service struct {
	store    *workspace.Store
	settings *settings.Store
	tokens   *tokenStore
	api      *apiClient
	browser  Browser
	busy     BusyChecker

	// Scheduler durations; overridable in tests.
	milestoneDelay  time.Duration
	inactivityDelay time.Duration
	idlePullEvery   time.Duration
	shutdownTimeout time.Duration

	mu       sync.Mutex
	signIn   *deviceSession
	statuses map[string]WorkspaceStatus
	wsLocks  map[string]*sync.Mutex
	timers   map[string]*time.Timer
	stopped  bool

	stopOnce sync.Once
	runCtx   context.Context
	stopRun  context.CancelFunc
	wg       sync.WaitGroup
}

const (
	defaultMilestoneDelay  = 5 * time.Second
	defaultInactivityDelay = 5 * time.Minute
	defaultIdlePullEvery   = 10 * time.Minute
	defaultShutdownTimeout = 15 * time.Second
)

// NewService builds the GitHub sync service. configDir holds github.json.
func NewService(store *workspace.Store, settingsStore *settings.Store, configDir string, browser Browser, busy BusyChecker) *Service {
	runCtx, stopRun := context.WithCancel(context.Background())
	return &Service{
		store:           store,
		settings:        settingsStore,
		tokens:          newTokenStore(configDir),
		api:             newAPIClient(),
		browser:         browser,
		busy:            busy,
		milestoneDelay:  defaultMilestoneDelay,
		inactivityDelay: defaultInactivityDelay,
		idlePullEvery:   defaultIdlePullEvery,
		shutdownTimeout: defaultShutdownTimeout,
		statuses:        map[string]WorkspaceStatus{},
		wsLocks:         map[string]*sync.Mutex{},
		timers:          map[string]*time.Timer{},
		runCtx:          runCtx,
		stopRun:         stopRun,
	}
}

// Start launches startup sync and the background idle-pull loop.
func (s *Service) Start() {
	s.wg.Go(func() {
		ctx, cancel := context.WithTimeout(s.runCtx, 2*time.Minute)
		defer cancel()
		if err := s.SyncAll(ctx); err != nil && !errors.Is(err, ErrNotSignedIn) {
			log.Printf("startup github sync: %v", err)
		}
	})
	s.wg.Go(s.idleLoop)
}

// ServiceShutdown is called by Wails after the window closes. It stops the
// background loop and flushes any uncommitted work to GitHub within a bounded
// timeout so the app exits cleanly without interrupting the learner.
func (s *Service) ServiceShutdown() error {
	s.stopTimers()
	s.stopOnce.Do(s.stopRun)

	if s.settings.Load().SyncMode == settings.SyncOff {
		s.wg.Wait()
		return nil
	}
	rec, err := s.tokens.load()
	if err != nil || rec.Token == "" || !gitAvailable() {
		s.wg.Wait()
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	if err := s.syncAllWorkspaces(ctx, rec); err != nil {
		log.Printf("shutdown github sync: %v", err)
	}
	s.wg.Wait()
	return nil
}

// Account returns whether GitHub sync is configured, whether git is available,
// who is signed in, and the active sync mode.
func (s *Service) Account(ctx context.Context) (Account, error) {
	acct := Account{
		Configured:   s.api.clientID() != "",
		GitInstalled: gitAvailable(),
		Mode:         s.settings.Load().SyncMode,
	}
	rec, err := s.tokens.load()
	if err != nil {
		return acct, err
	}
	if rec.Token == "" {
		return acct, nil
	}
	acct.User = rec.User
	if user, err := s.api.currentUser(ctx, rec.Token); err == nil {
		acct.User = user
		if user != rec.User {
			rec.User = user
			_ = s.tokens.save(rec)
		}
	} else if errors.Is(err, ErrAuthExpired) {
		acct.Problem = ErrAuthExpired.Error()
	}
	return acct, nil
}

// SignIn starts GitHub's OAuth Device Flow and returns the one-time user code.
func (s *Service) SignIn(ctx context.Context) (DeviceCode, error) {
	sess, err := s.api.startDeviceFlow(ctx)
	if err != nil {
		return DeviceCode{}, err
	}
	s.mu.Lock()
	s.signIn = &sess
	s.mu.Unlock()
	return DeviceCode{UserCode: sess.UserCode, VerificationURI: sess.VerificationURI}, nil
}

// FinishSignIn opens GitHub's verification page and polls until the learner
// approves the device code or it expires.
func (s *Service) FinishSignIn(ctx context.Context) (Account, error) {
	s.mu.Lock()
	sess := s.signIn
	s.mu.Unlock()
	if sess == nil {
		return Account{}, errors.New("start signing in first")
	}
	if s.browser != nil {
		_ = s.browser.OpenURL(sess.VerificationURI) // best effort; URL is also shown in Settings
	}
	rec, err := s.api.pollDeviceFlow(ctx, *sess)
	if err != nil {
		return Account{}, err
	}
	user, err := s.api.currentUser(ctx, rec.Token)
	if err != nil {
		return Account{}, fmt.Errorf("reading GitHub account: %w", err)
	}
	rec.User = user
	if err := s.tokens.save(rec); err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	s.signIn = nil
	s.mu.Unlock()

	// Connecting from Local only defaults to Selected workspaces so the user
	// can start syncing right away (or switch to All workspaces).
	prefs := s.settings.Load()
	if prefs.SyncMode == settings.SyncOff {
		prefs.SyncMode = settings.SyncSelected
		_ = s.settings.Save(prefs)
	}
	events.Emit(events.SyncChanged, events.Sync{})
	return s.Account(ctx)
}

// SignOut clears the stored GitHub token and switches sync mode to Local only.
func (s *Service) SignOut() error {
	s.mu.Lock()
	s.signIn = nil
	s.mu.Unlock()
	if err := s.tokens.clear(); err != nil {
		return err
	}
	prefs := s.settings.Load()
	if prefs.SyncMode != settings.SyncOff {
		prefs.SyncMode = settings.SyncOff
		_ = s.settings.Save(prefs)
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
		return WorkspaceStatus{WorkspaceID: wsID, State: StateLocal, Conflicts: []string{}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	origin := gitOriginURL(ctx, w.Dir)
	if origin == "" {
		return WorkspaceStatus{WorkspaceID: wsID, State: StateLocal, Conflicts: []string{}}
	}
	return WorkspaceStatus{
		WorkspaceID: wsID,
		State:       StateSynced,
		RepoURL:     repoHTMLURL(origin),
		Conflicts:   []string{},
	}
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
	if !gitAvailable() {
		return WorkspaceStatus{}, errMissingGit
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	lock := s.workspaceLock(wsID)
	lock.Lock()
	defer lock.Unlock()

	return s.linkAndSyncLocked(ctx, w, rec)
}

// UnlinkWorkspace removes the local origin remote without deleting the GitHub
// repository.
func (s *Service) UnlinkWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	lock := s.workspaceLock(wsID)
	lock.Lock()
	defer lock.Unlock()

	if err := gitRemoveOrigin(ctx, w.Dir); err != nil {
		return WorkspaceStatus{}, err
	}
	st := WorkspaceStatus{WorkspaceID: wsID, State: StateLocal, Conflicts: []string{}}
	s.setStatus(st)
	return st, nil
}

// SyncWorkspace syncs one workspace. In SyncAll mode it links unlinked
// workspaces automatically.
func (s *Service) SyncWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	if !gitAvailable() {
		return WorkspaceStatus{}, errMissingGit
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	lock := s.workspaceLock(wsID)
	lock.Lock()
	defer lock.Unlock()

	if gitOriginURL(ctx, w.Dir) == "" {
		if s.settings.Load().SyncMode == settings.SyncAll {
			return s.linkAndSyncLocked(ctx, w, rec)
		}
		return WorkspaceStatus{WorkspaceID: wsID, State: StateLocal, Conflicts: []string{}}, nil
	}
	return s.syncLocked(ctx, w, rec.Token)
}

// SyncAll syncs every linked workspace. In SyncAll mode it also links unlinked
// local workspaces and clones remote workspaces that are not yet on this PC.
func (s *Service) SyncAll(ctx context.Context) error {
	mode := s.settings.Load().SyncMode
	if mode == settings.SyncOff {
		return nil
	}
	if !gitAvailable() {
		return errMissingGit
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return err
	}
	return s.syncAllWorkspaces(ctx, rec)
}

// RemoteWorkspaces lists GitHub repositories tagged tutortop-workspace that do
// not yet exist in the local workspaces folder.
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
		return []RemoteWorkspace{}, err
	}
	local := map[string]bool{}
	if list, err := s.store.List(); err == nil {
		for _, w := range list {
			local[w.ID] = true
		}
	}
	missing := []RemoteWorkspace{}
	for _, r := range repos {
		if !local[r.WorkspaceID] {
			missing = append(missing, r)
		}
	}
	return missing, nil
}

// DownloadWorkspace clones a synced GitHub repository into the local
// workspaces folder and returns its workspace id.
func (s *Service) DownloadWorkspace(ctx context.Context, repoFullName string) (string, error) {
	if !gitAvailable() {
		return "", errMissingGit
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return "", err
	}
	repos, err := s.api.listWorkspaceRepos(ctx, rec.Token)
	if err != nil {
		return "", err
	}
	idx := slices.IndexFunc(repos, func(r RemoteWorkspace) bool { return r.Repo == repoFullName })
	if idx < 0 {
		return "", fmt.Errorf("workspace repository %q not found on GitHub", repoFullName)
	}
	return s.cloneRemote(ctx, repos[idx], rec.Token)
}

// ResolveConflict resolves a sync conflict by keeping local changes or taking
// GitHub's version, then pushes the resulting merge commit.
func (s *Service) ResolveConflict(ctx context.Context, wsID string, choice ConflictChoice) (WorkspaceStatus, error) {
	if !choice.valid() {
		return WorkspaceStatus{}, fmt.Errorf("unknown conflict choice %q", choice)
	}
	if !gitAvailable() {
		return WorkspaceStatus{}, errMissingGit
	}
	rec, err := s.requireAuth(ctx)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	lock := s.workspaceLock(wsID)
	lock.Lock()
	defer lock.Unlock()

	repoURL := repoHTMLURL(gitOriginURL(ctx, w.Dir))
	s.setStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateSyncing, RepoURL: repoURL, Conflicts: []string{}})
	if err := w.EnsureSyncFiles(); err != nil {
		return s.failStatus(wsID, repoURL, err), err
	}
	if dirty, err := gitIsDirty(ctx, w.Dir); err != nil {
		return s.failStatus(wsID, repoURL, err), err
	} else if dirty {
		w.Commit("Sync workspace progress")
	}
	if err := gitFetch(ctx, w.Dir, rec.Token); err != nil {
		return s.failStatus(wsID, repoURL, err), err
	}
	branch := gitCurrentBranch(ctx, w.Dir)
	remoteRef, exists := gitRemoteBranch(ctx, w.Dir, branch)
	if exists {
		if err := gitResolveMerge(ctx, w.Dir, remoteRef, choice); err != nil {
			return s.failStatus(wsID, repoURL, err), err
		}
	}
	if err := gitPush(ctx, w.Dir, branch, remoteRef, rec.Token); err != nil {
		return s.failStatus(wsID, repoURL, err), err
	}
	st := WorkspaceStatus{
		WorkspaceID:  wsID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
		Conflicts:    []string{},
	}
	s.setStatus(st)
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: wsID})
	return st, nil
}

// NotifyMilestone schedules a short-delay push for static milestones (plan
// approved, lesson/task written, quiz answered, task passed, mission/notes
// edited).
func (s *Service) NotifyMilestone(wsID string) {
	s.scheduleSync(wsID, s.milestoneDelay)
}

// NotifyEdit resets the inactivity timer for in-progress exercise edits so work
// syncs if the learner steps away without closing Tutortop.
func (s *Service) NotifyEdit(wsID string) {
	s.scheduleSync(wsID, s.inactivityDelay)
}

// NotifyOpen triggers a background pull when the learner opens a workspace.
func (s *Service) NotifyOpen(wsID string) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.wg.Go(func() {
		ctx, cancel := context.WithTimeout(s.runCtx, 30*time.Second)
		defer cancel()
		s.syncIfIdle(ctx, wsID)
	})
}

// ForgetWorkspace drops any pending sync timer and cached status for a deleted
// local workspace without touching its GitHub repository.
func (s *Service) ForgetWorkspace(wsID string) {
	s.mu.Lock()
	if t := s.timers[wsID]; t != nil {
		t.Stop()
		delete(s.timers, wsID)
	}
	delete(s.statuses, wsID)
	s.mu.Unlock()
}

func (s *Service) idleLoop() {
	ticker := time.NewTicker(s.idlePullEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.runCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.runCtx, 2*time.Minute)
			_ = s.SyncAll(ctx)
			cancel()
		}
	}
}

func (s *Service) scheduleSync(wsID string, delay time.Duration) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	if prev := s.timers[wsID]; prev != nil {
		prev.Stop()
	}
	s.timers[wsID] = time.AfterFunc(delay, func() {
		s.wg.Go(func() {
			ctx, cancel := context.WithTimeout(s.runCtx, 45*time.Second)
			defer cancel()
			s.syncIfIdle(ctx, wsID)
		})
	})
}

func (s *Service) stopTimers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for id, t := range s.timers {
		t.Stop()
		delete(s.timers, id)
	}
}

func (s *Service) syncIfIdle(ctx context.Context, wsID string) {
	if s.busy != nil && s.busy.IsBusy(wsID) {
		return
	}
	mode := s.settings.Load().SyncMode
	if mode == settings.SyncOff {
		return
	}
	rec, err := s.tokens.load()
	if err != nil || rec.Token == "" || !gitAvailable() {
		return
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return
	}
	lock := s.workspaceLock(wsID)
	lock.Lock()
	defer lock.Unlock()

	if gitOriginURL(ctx, w.Dir) == "" {
		if mode == settings.SyncAll {
			_, _ = s.linkAndSyncLocked(ctx, w, rec)
		}
		return
	}
	_, _ = s.syncLocked(ctx, w, rec.Token)
}

func (s *Service) syncAllWorkspaces(ctx context.Context, rec tokenRecord) error {
	mode := s.settings.Load().SyncMode
	list, err := s.store.List()
	if err != nil {
		return err
	}
	localIDs := map[string]bool{}
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)
	for _, sum := range list {
		localIDs[sum.ID] = true
		if s.busy != nil && s.busy.IsBusy(sum.ID) {
			continue
		}
		id := sum.ID
		wg.Go(func() {
			w, err := s.store.Open(id)
			if err != nil {
				return
			}
			lock := s.workspaceLock(id)
			lock.Lock()
			defer lock.Unlock()

			if gitOriginURL(ctx, w.Dir) == "" {
				if mode != settings.SyncAll {
					return
				}
				if _, err := s.linkAndSyncLocked(ctx, w, rec); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
				return
			}
			if _, err := s.syncLocked(ctx, w, rec.Token); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if mode == settings.SyncAll {
		if err := s.cloneMissingRemotes(ctx, rec.Token, localIDs); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) cloneMissingRemotes(ctx context.Context, token string, localIDs map[string]bool) error {
	repos, err := s.api.listWorkspaceRepos(ctx, token)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range repos {
		if localIDs[r.WorkspaceID] {
			continue
		}
		if _, err := s.cloneRemote(ctx, r, token); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) cloneRemote(ctx context.Context, r RemoteWorkspace, token string) (string, error) {
	if !validWorkspaceID(r.WorkspaceID) {
		return "", fmt.Errorf("invalid workspace id %q", r.WorkspaceID)
	}
	if err := os.MkdirAll(s.store.Root, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(s.store.Root, r.WorkspaceID)
	if _, err := os.Stat(dst); err == nil {
		return r.WorkspaceID, fmt.Errorf("workspace %q already exists locally", r.WorkspaceID)
	}
	if err := gitClone(ctx, r.CloneURL, dst, token); err != nil {
		_ = os.RemoveAll(dst)
		return "", fmt.Errorf("downloading %s: %w", r.Title, err)
	}
	w, err := s.store.Open(r.WorkspaceID)
	if err != nil {
		_ = os.RemoveAll(dst)
		return "", fmt.Errorf("downloaded %s isn't a valid Tutortop workspace: %w", r.Repo, err)
	}
	_ = w.EnsureSyncFiles()
	s.setStatus(WorkspaceStatus{
		WorkspaceID:  w.ID,
		State:        StateSynced,
		RepoURL:      r.HTMLURL,
		LastSyncedAt: time.Now(),
		Conflicts:    []string{},
	})
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	return w.ID, nil
}

func (s *Service) linkAndSyncLocked(ctx context.Context, w *workspace.Workspace, rec tokenRecord) (WorkspaceStatus, error) {
	s.setStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateSyncing, Conflicts: []string{}})
	if !isGitRepo(w.Dir) {
		if err := gitInit(ctx, w.Dir); err != nil {
			return s.failStatus(w.ID, "", err), err
		}
	}
	if err := w.EnsureSyncFiles(); err != nil {
		return s.failStatus(w.ID, "", err), err
	}
	owner := rec.User
	if owner == "" {
		var err error
		if owner, err = s.api.currentUser(ctx, rec.Token); err != nil {
			return s.failStatus(w.ID, "", err), err
		}
	}
	repo, err := s.api.ensureRepo(ctx, rec.Token, owner, w.ID, w.Meta.Title)
	if err != nil {
		return s.failStatus(w.ID, "", err), err
	}
	if err := gitSetOrigin(ctx, w.Dir, repo.CloneURL); err != nil {
		return s.failStatus(w.ID, repo.HTMLURL, err), err
	}
	return s.syncLocked(ctx, w, rec.Token)
}

func (s *Service) syncLocked(ctx context.Context, w *workspace.Workspace, token string) (WorkspaceStatus, error) {
	origin := gitOriginURL(ctx, w.Dir)
	repoURL := repoHTMLURL(origin)
	s.setStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateSyncing, RepoURL: repoURL, Conflicts: []string{}})

	if err := w.EnsureSyncFiles(); err != nil {
		return s.failStatus(w.ID, repoURL, err), err
	}
	dirty, err := gitIsDirty(ctx, w.Dir)
	if err != nil {
		return s.failStatus(w.ID, repoURL, err), err
	}
	if dirty {
		w.Commit("Sync workspace progress")
	}
	if err := gitFetch(ctx, w.Dir, token); err != nil {
		return s.failStatus(w.ID, repoURL, err), err
	}
	branch := gitCurrentBranch(ctx, w.Dir)
	remoteRef, _ := gitRemoteBranch(ctx, w.Dir, branch)
	pulled, err := s.reconcileBranches(ctx, w, branch, remoteRef, repoURL, token)
	if err != nil {
		return s.WorkspaceStatus(w.ID), err
	}
	st := WorkspaceStatus{
		WorkspaceID:  w.ID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
		Conflicts:    []string{},
	}
	s.setStatus(st)
	if pulled {
		events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	}
	return st, nil
}

func (s *Service) reconcileBranches(ctx context.Context, w *workspace.Workspace, branch, remoteRef, repoURL, token string) (pulled bool, err error) {
	if remoteRef == "" {
		if err := gitPush(ctx, w.Dir, branch, "", token); err != nil {
			s.failStatus(w.ID, repoURL, err)
			return false, err
		}
		return false, nil
	}
	ahead, behind, err := gitAheadBehind(ctx, w.Dir, remoteRef)
	if err != nil {
		s.failStatus(w.ID, repoURL, err)
		return false, err
	}
	switch {
	case ahead == 0 && behind == 0:
		return false, nil
	case behind == 0:
		if err := gitPush(ctx, w.Dir, branch, remoteRef, token); err != nil {
			s.failStatus(w.ID, repoURL, err)
			return false, err
		}
		return false, nil
	case ahead == 0:
		if err := gitMergeFF(ctx, w.Dir, remoteRef); err != nil {
			s.failStatus(w.ID, repoURL, err)
			return false, err
		}
		return true, nil
	default:
		conflicts, err := gitMergeClean(ctx, w.Dir, remoteRef)
		if errors.Is(err, ErrConflict) {
			s.setStatus(WorkspaceStatus{
				WorkspaceID: w.ID,
				State:       StateConflict,
				RepoURL:     repoURL,
				Error:       "Conflicting edits on another device. Choose which version to keep.",
				Conflicts:   conflicts,
			})
			return false, ErrConflict
		}
		if err != nil {
			s.failStatus(w.ID, repoURL, err)
			return false, err
		}
		if err := gitPush(ctx, w.Dir, branch, remoteRef, token); err != nil {
			s.failStatus(w.ID, repoURL, err)
			return true, err
		}
		return true, nil
	}
}

func (s *Service) requireAuth(ctx context.Context) (tokenRecord, error) {
	rec, err := s.tokens.load()
	if err != nil {
		return tokenRecord{}, err
	}
	if rec.Token == "" {
		return tokenRecord{}, ErrNotSignedIn
	}
	if rec.User == "" {
		if user, err := s.api.currentUser(ctx, rec.Token); err == nil {
			rec.User = user
			_ = s.tokens.save(rec)
		}
	}
	return rec, nil
}

func (s *Service) workspaceLock(wsID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.wsLocks[wsID]; l != nil {
		return l
	}
	l := &sync.Mutex{}
	s.wsLocks[wsID] = l
	return l
}

func (s *Service) setStatus(st WorkspaceStatus) {
	st = normalizeStatus(st)
	s.mu.Lock()
	s.statuses[st.WorkspaceID] = st
	s.mu.Unlock()
	events.Emit(events.SyncChanged, events.Sync{Workspace: st.WorkspaceID})
}

func (s *Service) failStatus(wsID, repoURL string, err error) WorkspaceStatus {
	st := WorkspaceStatus{
		WorkspaceID: wsID,
		State:       StateError,
		RepoURL:     repoURL,
		Error:       err.Error(),
		Conflicts:   []string{},
	}
	s.setStatus(st)
	return st
}

func normalizeStatus(st WorkspaceStatus) WorkspaceStatus {
	if st.Conflicts == nil {
		st.Conflicts = []string{}
	}
	return st
}
