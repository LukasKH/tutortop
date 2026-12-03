package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// ErrBusy is returned when a manual sync is attempted while a tutor or writer
// thread is active in the workspace.
var ErrBusy = errors.New("wait for the tutor or writer to finish before syncing")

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

// syncTrigger says who started a sync, which decides what happens when an
// agent thread becomes busy before git touches the working tree.
type syncTrigger int

const (
	backgroundSync syncTrigger = iota // defer until the workspace is idle
	manualSync                        // the learner asked; report ErrBusy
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
	api      *apiClient
	auth     *authSession
	sched    *scheduler
	deleted  *deletedStore
	busy     BusyChecker

	mu       sync.Mutex
	statuses map[string]WorkspaceStatus
}

// NewService builds the GitHub sync service. configDir holds github.json and
// github-deleted.json.
func NewService(store *workspace.Store, settingsStore *settings.Store, configDir string, browser Browser, busy BusyChecker) *Service {
	api := newAPIClient()
	auth := newAuthSession(configDir, api, browser)
	api.onAuthExpired = auth.markExpired
	return &Service{
		store:    store,
		settings: settingsStore,
		api:      api,
		auth:     auth,
		sched:    newScheduler(),
		deleted:  newDeletedStore(configDir),
		busy:     busy,
		statuses: map[string]WorkspaceStatus{},
	}
}

// Account returns the cached GitHub sync configuration without making live
// network calls, so Home and Settings stay responsive offline.
func (s *Service) Account() (Account, error) {
	acct := Account{
		Configured:   s.auth.configured(),
		GitInstalled: workspace.GitAvailable(),
		Mode:         s.settings.Load().SyncMode,
	}
	user, expired, err := s.auth.cachedUser()
	if err != nil {
		return acct, err
	}
	acct.User = user
	if expired {
		acct.Problem = ErrAuthExpired.Error()
	}
	return acct, nil
}

// SignIn starts GitHub's OAuth Device Flow and returns the one-time user code.
func (s *Service) SignIn(ctx context.Context) (DeviceCode, error) {
	return s.auth.startSignIn(ctx)
}

// FinishSignIn opens GitHub's verification page and polls until the learner
// approves the device code or it expires.
func (s *Service) FinishSignIn(ctx context.Context) (Account, error) {
	var mode settings.SyncMode
	user, err := s.auth.finishSignIn(ctx, func() {
		prefs := s.settings.Load()
		if prefs.SyncMode == settings.SyncOff {
			prefs.SyncMode = settings.SyncSelected
			_ = s.settings.Save(prefs) // best effort; sign-in still succeeded
		}
		mode = prefs.SyncMode
	})
	if err != nil {
		return Account{}, err
	}
	events.Emit(events.SyncChanged, events.Sync{})
	return Account{
		Configured:   true,
		GitInstalled: workspace.GitAvailable(),
		User:         user,
		Mode:         mode,
	}, nil
}

// SignOut clears the stored GitHub token, cancels in-flight sign-ins and timers,
// clears cached statuses, and switches sync mode to Local only.
func (s *Service) SignOut() error {
	s.sched.reset()
	s.mu.Lock()
	clear(s.statuses)
	s.mu.Unlock()

	if err := s.auth.signOut(); err != nil {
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
	if st, ok := s.cachedStatus(wsID); ok {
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
	w, rec, err := s.prepareWorkspace(ctx, wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	return s.linkAndSync(ctx, w, rec, manualSync)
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
	return s.setStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateLocal}), nil
}

// SyncWorkspace syncs one workspace. In SyncAll mode it links unlinked
// workspaces automatically.
func (s *Service) SyncWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	w, rec, err := s.prepareWorkspace(ctx, wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	return s.syncWorkspace(ctx, w, rec, s.settings.Load().SyncMode, manualSync)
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
	rec, err := s.auth.require(ctx)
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
			s.sched.markPendingBusy(sum.ID)
			continue
		}
		id := sum.ID
		wg.Go(func() {
			w, err := s.store.Open(id)
			if err != nil {
				return
			}
			if _, err := s.syncWorkspace(ctx, w, rec, mode, backgroundSync); err != nil {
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

// ResolveConflict resolves a sync conflict by keeping local changes or taking
// GitHub's version, then pushes the resulting merge commit.
func (s *Service) ResolveConflict(ctx context.Context, wsID string, choice workspace.ConflictChoice) (WorkspaceStatus, error) {
	if !choice.Valid() {
		return WorkspaceStatus{}, fmt.Errorf("unknown conflict choice %q", choice)
	}
	w, rec, err := s.prepareWorkspace(ctx, wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	repo, err := s.verifyOrigin(ctx, w, rec)
	if err != nil {
		return s.failStatus(wsID, repoHTMLURL(w.OriginURL(ctx)), err), err
	}
	repoURL := repo.HTMLURL
	prev, hadPrev := s.cachedStatus(wsID)
	s.setStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateSyncing, RepoURL: repoURL})
	res, err := w.ResolveConflict(ctx, rec.Token, choice, s.idleCheck(wsID))
	if res.Pulled {
		// Refresh the UI for the merge on disk even if the push then failed.
		events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: wsID})
	}
	if res.Skipped {
		return s.deferBusy(wsID, prev, hadPrev, repoURL, manualSync)
	}
	if err != nil {
		return s.failStatus(wsID, repoURL, err), err
	}
	return s.setStatus(WorkspaceStatus{
		WorkspaceID:  wsID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
	}), nil
}

// NotifyOpen triggers a background pull when the learner opens a workspace.
func (s *Service) NotifyOpen(wsID string) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.sched.goRun(func() {
		ctx, cancel := context.WithTimeout(s.sched.runCtx, 30*time.Second)
		defer cancel()
		s.syncIfIdle(ctx, wsID)
	})
}

func (s *Service) prepareWorkspace(ctx context.Context, wsID string) (*workspace.Workspace, tokenRecord, error) {
	if !workspace.GitAvailable() {
		return nil, tokenRecord{}, workspace.ErrMissingGit
	}
	if s.isBusy(wsID) {
		return nil, tokenRecord{}, ErrBusy
	}
	rec, err := s.auth.require(ctx)
	if err != nil {
		return nil, tokenRecord{}, err
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return nil, tokenRecord{}, err
	}
	return w, rec, nil
}

func (s *Service) syncWorkspace(ctx context.Context, w *workspace.Workspace, rec tokenRecord, mode settings.SyncMode, trigger syncTrigger) (WorkspaceStatus, error) {
	origin := w.OriginURL(ctx)
	if origin == "" {
		if mode == settings.SyncAll {
			return s.linkAndSync(ctx, w, rec, trigger)
		}
		return normalizeStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateLocal}), nil
	}
	repo, err := s.verifyOrigin(ctx, w, rec)
	if err != nil {
		return s.failStatus(w.ID, repoHTMLURL(origin), err), err
	}
	return s.syncLinked(ctx, w, rec.Token, repo.HTMLURL, trigger)
}

// verifyOrigin checks, before anything is pushed, that w's origin is a private
// repository tagged workspaceTopic in the signed-in account. A workspace can
// carry an origin Tutortop never linked, and a linked repository can be made
// public later; neither may receive workspace history or hidden tests.
func (s *Service) verifyOrigin(ctx context.Context, w *workspace.Workspace, rec tokenRecord) (ghRepo, error) {
	owner, name, err := originRepo(w.OriginURL(ctx), w.OriginPushURLs(ctx))
	if err != nil {
		return ghRepo{}, err
	}
	if !strings.EqualFold(owner, rec.User) {
		return ghRepo{}, fmt.Errorf("origin %s/%s isn't in your GitHub account %s; Tutortop only syncs to your own repositories", owner, name, rec.User)
	}
	repo, err := s.api.getRepo(ctx, rec.Token, owner, name)
	if err != nil {
		return ghRepo{}, fmt.Errorf("checking GitHub repository %s/%s: %w", owner, name, err)
	}
	if err := repo.checkEligible("syncs to"); err != nil {
		return ghRepo{}, err
	}
	return repo, nil
}

func (s *Service) linkAndSync(ctx context.Context, w *workspace.Workspace, rec tokenRecord, trigger syncTrigger) (WorkspaceStatus, error) {
	s.setStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateSyncing})
	repo, err := s.api.ensureRepo(ctx, rec.Token, rec.User, w.ID, w.Meta.Title)
	if err != nil {
		return s.failStatus(w.ID, "", err), err
	}
	_ = s.deleted.remove(repo.FullName) // explicit link clears any earlier local deletion record
	if err := w.SetOrigin(ctx, repo.CloneURL); err != nil {
		return s.failStatus(w.ID, repo.HTMLURL, err), err
	}
	return s.syncLinked(ctx, w, rec.Token, repo.HTMLURL, trigger)
}

func (s *Service) syncLinked(ctx context.Context, w *workspace.Workspace, token, repoURL string, trigger syncTrigger) (WorkspaceStatus, error) {
	prev, hadPrev := s.cachedStatus(w.ID)
	repoURL = cmp.Or(repoURL, prev.RepoURL)
	s.setStatus(WorkspaceStatus{WorkspaceID: w.ID, State: StateSyncing, RepoURL: repoURL})

	res, err := w.SyncRemote(ctx, token, s.idleCheck(w.ID))
	if res.Pulled {
		// Always refresh the UI when remote commits landed on disk, even if a
		// follow-up push failed.
		events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	}
	if res.Skipped {
		return s.deferBusy(w.ID, prev, hadPrev, repoURL, trigger)
	}
	if errors.Is(err, workspace.ErrConflict) {
		st := s.setStatus(WorkspaceStatus{
			WorkspaceID: w.ID,
			State:       StateConflict,
			RepoURL:     repoURL,
			Error:       "Conflicting edits on another device. Choose which version to keep.",
			Conflicts:   res.Conflicts,
		})
		return st, workspace.ErrConflict
	}
	if err != nil {
		return s.failStatus(w.ID, repoURL, err), err
	}
	return s.setStatus(WorkspaceStatus{
		WorkspaceID:  w.ID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
	}), nil
}

// deferBusy handles a sync that stopped before merging because a tutor or
// writer thread started while it fetched. It restores the status shown before
// the sync and retries once the workspace is idle; a manual sync also reports
// ErrBusy so the learner knows nothing was merged.
func (s *Service) deferBusy(wsID string, prev WorkspaceStatus, hadPrev bool, repoURL string, trigger syncTrigger) (WorkspaceStatus, error) {
	s.sched.markPendingBusy(wsID)
	restored := prev
	if !hadPrev || prev.State == StateSyncing {
		restored = WorkspaceStatus{WorkspaceID: wsID, State: StateSynced, RepoURL: repoURL}
	}
	st := s.setStatus(restored)
	if trigger == manualSync {
		return st, ErrBusy
	}
	return st, nil
}

// idleCheck reports, right before git rewrites files, whether wsID still has
// no active tutor or writer thread.
func (s *Service) idleCheck(wsID string) func() bool {
	return func() bool { return !s.isBusy(wsID) }
}

func (s *Service) cachedStatus(wsID string) (WorkspaceStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.statuses[wsID]
	return st, ok
}

func (s *Service) setStatus(st WorkspaceStatus) WorkspaceStatus {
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
	return st
}

func (s *Service) failStatus(wsID, repoURL string, err error) WorkspaceStatus {
	return s.setStatus(WorkspaceStatus{
		WorkspaceID: wsID,
		State:       StateError,
		RepoURL:     repoURL,
		Error:       err.Error(),
	})
}

func (s *Service) isBusy(wsID string) bool {
	return s.busy != nil && s.busy.IsBusy(wsID)
}

// originRepo returns the GitHub repository a workspace's origin fetches from,
// requiring every push URL to name the same repository.
func originRepo(fetchURL string, pushURLs []string) (owner, name string, err error) {
	owner, name, ok := parseGitHubRemote(fetchURL)
	if !ok {
		return "", "", fmt.Errorf("origin %q isn't a GitHub repository; Tutortop only syncs to private repositories in your GitHub account", fetchURL)
	}
	for _, u := range pushURLs {
		pushOwner, pushName, ok := parseGitHubRemote(u)
		if !ok || !strings.EqualFold(pushOwner, owner) || !strings.EqualFold(pushName, name) {
			return "", "", fmt.Errorf("origin pushes to %q, not %s/%s", u, owner, name)
		}
	}
	return owner, name, nil
}

func normalizeStatus(st WorkspaceStatus) WorkspaceStatus {
	if st.Conflicts == nil {
		st.Conflicts = []string{}
	}
	return st
}
