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

// Syncer keeps Tutortop's workspaces in sync with GitHub: the sign-in, each
// workspace's sync status, and the background syncs after commits and edits,
// on opening, and every few minutes. app wires its hooks (Start,
// HandleWorkspaceChange, NotifyIdle, NotifySettingsChanged); Service serves it
// to the frontend.
type Syncer struct {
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

// NewSyncer syncs the workspaces in store, as the sync mode in settingsStore
// says. configDir holds github.json and github-deleted.json.
func NewSyncer(store *workspace.Store, settingsStore *settings.Store, configDir string, browser Browser, busy BusyChecker) *Syncer {
	api := newAPIClient()
	auth := newAuthSession(configDir, api, browser)
	api.onAuthExpired = auth.markExpired
	return &Syncer{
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

// syncAll syncs every linked workspace. In SyncAll mode it also links unlinked
// local workspaces and clones remote workspaces that are not yet on this PC
// (skipping ones the learner explicitly deleted locally).
func (s *Syncer) syncAll(ctx context.Context) error {
	mode := s.settings.Load().SyncMode
	if mode == settings.SyncOff {
		return nil
	}
	if err := workspace.CheckGit(); err != nil {
		return err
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
		if sum.Problem != "" {
			continue // can't be opened; Home shows why
		}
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

func (s *Syncer) prepareWorkspace(ctx context.Context, wsID string) (*workspace.Workspace, tokenRecord, error) {
	if err := workspace.CheckGit(); err != nil {
		return nil, tokenRecord{}, err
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

func (s *Syncer) syncWorkspace(ctx context.Context, w *workspace.Workspace, rec tokenRecord, mode settings.SyncMode, trigger syncTrigger) (WorkspaceStatus, error) {
	origin := w.OriginURL(ctx)
	if origin == "" {
		if mode == settings.SyncAll {
			return s.linkAndSync(ctx, w, rec, trigger)
		}
		return normalizeStatus(WorkspaceStatus{WorkspaceID: w.ID, State: events.StateLocal}), nil
	}
	repo, err := s.verifyOrigin(ctx, w, rec)
	if err != nil {
		return s.failStatus(w.ID, s.api.repoHTMLURL(origin), err), err
	}
	return s.syncLinked(ctx, w, rec.Token, repo.HTMLURL, trigger)
}

// verifyOrigin checks, before anything is pushed, that w's origin is a private
// repository tagged workspaceTopic in the signed-in account. A workspace can
// carry an origin Tutortop never linked, and a linked repository can be made
// public later; neither may receive workspace history or hidden tests.
func (s *Syncer) verifyOrigin(ctx context.Context, w *workspace.Workspace, rec tokenRecord) (ghRepo, error) {
	owner, name, err := s.api.originRepo(w.OriginFetchURLs(ctx), w.OriginPushURLs(ctx))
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

func (s *Syncer) linkAndSync(ctx context.Context, w *workspace.Workspace, rec tokenRecord, trigger syncTrigger) (WorkspaceStatus, error) {
	s.setStatus(WorkspaceStatus{WorkspaceID: w.ID, State: events.StateSyncing})
	repo, err := s.api.ensureRepo(ctx, rec.Token, rec.User, w.ID, w.Meta.Title)
	if err != nil {
		return s.failStatus(w.ID, "", err), err
	}
	_ = s.deleted.remove(repo.FullName) // explicit link clears any earlier local deletion record
	if err := w.SetOrigin(ctx, repo.CloneURL); err != nil {
		return s.failStatus(w.ID, repo.HTMLURL, err), err
	}
	// Verify git's resolved URLs (including insteadOf/pushInsteadOf rewrites)
	// still point at the repository we just linked before pushing anything.
	owner, name, err := s.api.originRepo(w.OriginFetchURLs(ctx), w.OriginPushURLs(ctx))
	if err != nil {
		return s.failStatus(w.ID, repo.HTMLURL, err), err
	}
	if !strings.EqualFold(owner+"/"+name, repo.FullName) {
		err := fmt.Errorf("git URL rewrite redirects origin to %s/%s instead of %s", owner, name, repo.FullName)
		return s.failStatus(w.ID, repo.HTMLURL, err), err
	}
	return s.syncLinked(ctx, w, rec.Token, repo.HTMLURL, trigger)
}

func (s *Syncer) syncLinked(ctx context.Context, w *workspace.Workspace, token, repoURL string, trigger syncTrigger) (WorkspaceStatus, error) {
	prev, hadPrev := s.cachedStatus(w.ID)
	repoURL = cmp.Or(repoURL, prev.RepoURL)
	s.setStatus(WorkspaceStatus{WorkspaceID: w.ID, State: events.StateSyncing, RepoURL: repoURL})

	res, err := w.SyncRemote(ctx, s.gitCredentials(token), s.idleCheck(w.ID))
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
			State:       events.StateConflict,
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
		State:        events.StateSynced,
		RepoURL:      repoURL,
		LastSyncedAt: time.Now(),
	}), nil
}

// deferBusy handles a sync that stopped before merging because a tutor or
// writer thread started while it fetched. It restores the status shown before
// the sync and retries once the workspace is idle; a manual sync also reports
// ErrBusy so the learner knows nothing was merged.
func (s *Syncer) deferBusy(wsID string, prev WorkspaceStatus, hadPrev bool, repoURL string, trigger syncTrigger) (WorkspaceStatus, error) {
	s.sched.markPendingBusy(wsID)
	restored := prev
	if !hadPrev || prev.State == events.StateSyncing {
		restored = WorkspaceStatus{WorkspaceID: wsID, State: events.StateSynced, RepoURL: repoURL}
	}
	st := s.setStatus(restored)
	if trigger == manualSync {
		return st, ErrBusy
	}
	return st, nil
}

// idleCheck reports, right before git rewrites files, whether wsID still has
// no active tutor or writer thread.
func (s *Syncer) idleCheck(wsID string) func() bool {
	return func() bool { return !s.isBusy(wsID) }
}

func (s *Syncer) cachedStatus(wsID string) (WorkspaceStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.statuses[wsID]
	return st, ok
}

func (s *Syncer) setStatus(st WorkspaceStatus) WorkspaceStatus {
	st = normalizeStatus(st)
	s.mu.Lock()
	s.statuses[st.WorkspaceID] = st
	s.mu.Unlock()
	events.Emit(events.SyncChanged, events.Sync{
		Workspace:    st.WorkspaceID,
		State:        st.State,
		RepoURL:      st.RepoURL,
		LastSyncedAt: st.LastSyncedAt,
		Error:        st.Error,
		Conflicts:    st.Conflicts,
	})
	return st
}

func (s *Syncer) failStatus(wsID, repoURL string, err error) WorkspaceStatus {
	return s.setStatus(WorkspaceStatus{
		WorkspaceID: wsID,
		State:       events.StateError,
		RepoURL:     repoURL,
		Error:       err.Error(),
	})
}

// gitCredentials sign git in to GitHub, and only there, with token.
func (s *Syncer) gitCredentials(token string) workspace.Credentials {
	return workspace.Credentials{Host: s.api.remoteBase, Token: token}
}

func (s *Syncer) isBusy(wsID string) bool {
	return s.busy != nil && s.busy.IsBusy(wsID)
}
