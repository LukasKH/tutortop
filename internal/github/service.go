package github

import (
	"context"
	"errors"
	"fmt"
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

// SyncState is where a workspace's GitHub sync is.
type SyncState string

const (
	StateLocal    SyncState = "local"    // not linked to a GitHub repository
	StateSynced   SyncState = "synced"   // linked and up to date
	StateSyncing  SyncState = "syncing"  // sync currently in progress
	StateConflict SyncState = "conflict" // diverged with conflicting edits; needs user choice
	StateError    SyncState = "error"    // last sync failed (e.g. offline)
)

// SyncChanged notifies the frontend of a GitHub sync account or workspace change.
const SyncChanged events.Name[SyncEvent] = "sync:changed"

// SyncEvent is the payload of SyncChanged. Status is set for a single workspace
// update, Deleted names a removed workspace, and both empty signals an account
// or sync mode change.
type SyncEvent struct {
	Status  *WorkspaceStatus `json:"status,omitempty"`
	Deleted string           `json:"deleted,omitempty"`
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

// Service serves GitHub sync to the frontend: signing in, linking and syncing
// workspaces, and resolving conflicts. The work is the Syncer's.
type Service struct {
	sync *Syncer
}

// NewService serves sync to the frontend.
func NewService(sync *Syncer) *Service {
	return &Service{sync: sync}
}

// ServiceShutdown is called by Wails after agents stop on quit. It waits for
// background sync goroutines to exit cleanly, then performs a strictly bounded
// push-only flush of linked workspaces without cloning new repos.
func (s *Service) ServiceShutdown() error {
	s.sync.shutdown()
	return nil
}

// Account returns the cached GitHub sync configuration without making live
// network calls, so Home and Settings stay responsive offline.
func (s *Service) Account() (Account, error) {
	acct := Account{
		Configured:   s.sync.auth.configured(),
		GitInstalled: workspace.GitAvailable(),
		Mode:         s.sync.settings.Load().SyncMode,
	}
	user, expired, err := s.sync.auth.cachedUser()
	if err != nil {
		return acct, err
	}
	acct.User = user
	if expired {
		acct.Problem = authExpired
	}
	return acct, nil
}

// SignIn starts GitHub's OAuth Device Flow and returns the one-time user code.
func (s *Service) SignIn(ctx context.Context) (DeviceCode, error) {
	return s.sync.auth.startSignIn(ctx)
}

// FinishSignIn opens GitHub's verification page and polls until the learner
// approves the device code or it expires.
func (s *Service) FinishSignIn(ctx context.Context) (Account, error) {
	var mode settings.SyncMode
	user, err := s.sync.auth.finishSignIn(ctx, func() {
		prefs := s.sync.settings.Load()
		if prefs.SyncMode == settings.SyncOff {
			prefs.SyncMode = settings.SyncSelected
			_ = s.sync.settings.Save(prefs) // best effort; sign-in still succeeded
		}
		mode = prefs.SyncMode
	})
	if err != nil {
		return Account{}, err
	}
	events.Emit(SyncChanged, SyncEvent{})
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
	s.sync.sched.reset()
	s.sync.mu.Lock()
	clear(s.sync.statuses)
	s.sync.mu.Unlock()

	if err := s.sync.auth.signOut(); err != nil {
		return err
	}
	prefs := s.sync.settings.Load()
	if prefs.SyncMode != settings.SyncOff {
		prefs.SyncMode = settings.SyncOff
		_ = s.sync.settings.Save(prefs) // best effort; token is already removed
	}
	events.Emit(SyncChanged, SyncEvent{})
	return nil
}

// WorkspaceStatus returns the current sync status of wsID.
func (s *Service) WorkspaceStatus(wsID string) WorkspaceStatus {
	if st, ok := s.sync.cachedStatus(wsID); ok {
		return normalizeStatus(st)
	}
	w, err := s.sync.store.Open(wsID)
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
		RepoURL:     s.sync.api.repoHTMLURL(origin),
	})
}

// Statuses returns the sync status of every local workspace.
func (s *Service) Statuses() map[string]WorkspaceStatus {
	out := map[string]WorkspaceStatus{}
	list, err := s.sync.store.List()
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
	w, rec, err := s.sync.prepareWorkspace(ctx, wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	return s.sync.linkAndSync(ctx, w, rec, manualSync)
}

// UnlinkWorkspace removes the local origin remote without deleting the GitHub
// repository.
func (s *Service) UnlinkWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	w, err := s.sync.store.Open(wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	if err := w.RemoveOrigin(ctx); err != nil {
		return WorkspaceStatus{}, err
	}
	return s.sync.setStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateLocal}), nil
}

// SyncWorkspace syncs one workspace. In SyncAll mode it links unlinked
// workspaces automatically.
func (s *Service) SyncWorkspace(ctx context.Context, wsID string) (WorkspaceStatus, error) {
	w, rec, err := s.sync.prepareWorkspace(ctx, wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	return s.sync.syncWorkspace(ctx, w, rec, s.sync.settings.Load().SyncMode, manualSync)
}

// SyncAll syncs every linked workspace. In SyncAll mode it also links unlinked
// local workspaces and clones remote workspaces that are not yet on this PC
// (skipping ones the learner explicitly deleted locally).
func (s *Service) SyncAll(ctx context.Context) error {
	return s.sync.syncAll(ctx)
}

// ResolveConflict resolves a sync conflict by keeping local changes or taking
// GitHub's version, then pushes the resulting merge commit.
func (s *Service) ResolveConflict(ctx context.Context, wsID string, choice workspace.ConflictChoice) (WorkspaceStatus, error) {
	if !choice.Valid() {
		return WorkspaceStatus{}, fmt.Errorf("unknown conflict choice %q", choice)
	}
	w, rec, err := s.sync.prepareWorkspace(ctx, wsID)
	if err != nil {
		return WorkspaceStatus{}, err
	}
	repo, err := s.sync.verifyOrigin(ctx, w, rec)
	if err != nil {
		return s.sync.failStatus(wsID, s.sync.api.repoHTMLURL(w.OriginURL(ctx)), err), err
	}
	repoURL := repo.HTMLURL
	prev, hadPrev := s.sync.cachedStatus(wsID)
	s.sync.setStatus(WorkspaceStatus{WorkspaceID: wsID, State: StateSyncing, RepoURL: repoURL})
	res, err := w.ResolveConflict(ctx, s.sync.gitCredentials(rec.Token), choice, s.sync.idleCheck(wsID))
	if res.Pulled {
		// Refresh the UI for the merge on disk even if the push then failed.
		events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: wsID})
	}
	if res.Skipped {
		return s.sync.deferBusy(wsID, prev, hadPrev, repoURL, manualSync)
	}
	if err != nil {
		return s.sync.failStatus(wsID, repoURL, err), err
	}
	return s.sync.setStatus(WorkspaceStatus{
		WorkspaceID:  wsID,
		State:        StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
	}), nil
}

// NotifyOpen triggers a background pull when the learner opens a workspace.
func (s *Service) NotifyOpen(wsID string) {
	if s.sync.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.sync.sched.goRun(func() {
		ctx, cancel := context.WithTimeout(s.sync.sched.runCtx, 30*time.Second)
		defer cancel()
		s.sync.syncIfIdle(ctx, wsID)
	})
}

func normalizeStatus(st WorkspaceStatus) WorkspaceStatus {
	if st.Conflicts == nil {
		st.Conflicts = []string{}
	}
	return st
}
