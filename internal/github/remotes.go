package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/atomicfile"
	"github.com/LukasKH/tutortop/internal/decode"
	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// RemoteWorkspaces lists GitHub repositories tagged tutortop-workspace that do
// not yet exist in the local workspaces folder (matched by folder ID or origin
// repository URL).
func (s *Service) RemoteWorkspaces(ctx context.Context) ([]RemoteWorkspace, error) {
	if s.sync.settings.Load().SyncMode == settings.SyncOff {
		return []RemoteWorkspace{}, nil
	}
	rec, err := s.sync.auth.require(ctx)
	if err != nil {
		return []RemoteWorkspace{}, err
	}
	missing, err := s.sync.missingRemotes(ctx, rec.Token)
	if err != nil {
		return []RemoteWorkspace{}, err
	}
	return missing, nil
}

// DownloadWorkspace clones a synced GitHub repository into the local
// workspaces folder and returns its workspace id.
func (s *Service) DownloadWorkspace(ctx context.Context, repoFullName string) (string, error) {
	if err := workspace.CheckGit(); err != nil {
		return "", err
	}
	owner, name, wsID, err := parseRepoFullName(repoFullName)
	if err != nil {
		return "", err
	}
	rec, err := s.sync.auth.require(ctx)
	if err != nil {
		return "", err
	}
	repo, err := s.sync.api.getRepo(ctx, rec.Token, owner, name)
	if err != nil {
		return "", fmt.Errorf("reading %s from GitHub: %w", repoFullName, err)
	}
	if err := repo.checkEligible("downloads"); err != nil {
		return "", err
	}
	_ = s.sync.deleted.remove(repo.FullName) // explicit download re-enables SyncAll
	return s.sync.cloneRemote(ctx, repo.toRemote(wsID), rec.Token)
}

func (s *Syncer) cloneMissingRemotes(ctx context.Context, token string) error {
	missing, err := s.missingRemotes(ctx, token)
	if err != nil {
		return err
	}
	deleted := s.deleted.load()
	var errs []error
	for _, r := range missing {
		if deleted[r.Repo] {
			continue
		}
		if _, err := s.cloneRemote(ctx, r, token); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Syncer) missingRemotes(ctx context.Context, token string) ([]RemoteWorkspace, error) {
	repos, err := s.api.listWorkspaceRepos(ctx, token)
	if err != nil {
		return nil, err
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

func (s *Syncer) cloneRemote(ctx context.Context, r RemoteWorkspace, token string) (string, error) {
	w, err := s.store.Clone(ctx, r.cloneURL, r.WorkspaceID, s.gitCredentials(token))
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", r.Title, err)
	}
	s.setStatus(WorkspaceStatus{
		WorkspaceID:  w.ID,
		State:        events.StateSynced,
		RepoURL:      r.htmlURL,
		LastSyncedAt: time.Now(),
	})
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	return w.ID, nil
}

func (s *Syncer) localInventory(ctx context.Context) (ids, repos map[string]bool) {
	ids = map[string]bool{}
	repos = map[string]bool{}
	list, err := s.store.List()
	if err != nil {
		return ids, repos
	}
	for _, sum := range list {
		ids[normalizeID(sum.ID)] = true
		if w, err := s.store.Open(sum.ID); err == nil {
			if repo := s.api.repoFullName(w.OriginURL(ctx)); repo != "" {
				repos[strings.ToLower(repo)] = true
			}
		}
	}
	return ids, repos
}

// deletedStore remembers GitHub repositories the learner deleted locally so
// SyncAll mode does not immediately clone them back. Downloading a repo again
// removes it from this list.
type deletedStore struct {
	path string
	mu   sync.Mutex
}

func newDeletedStore(configDir string) *deletedStore {
	return &deletedStore{path: filepath.Join(configDir, "github-deleted.json")}
}

func (d *deletedStore) load() map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.loadLocked()
}

func (d *deletedStore) add(repo string) error {
	if repo == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	set := d.loadLocked()
	if set[repo] {
		return nil
	}
	set[repo] = true
	return d.saveLocked(set)
}

func (d *deletedStore) remove(repo string) error {
	if repo == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	set := d.loadLocked()
	if !set[repo] {
		return nil
	}
	delete(set, repo)
	return d.saveLocked(set)
}

func (d *deletedStore) loadLocked() map[string]bool {
	out := map[string]bool{}
	b, err := os.ReadFile(d.path)
	if err != nil {
		return out
	}
	repos, err := decode.JSON[[]string](b)
	if err != nil {
		return out
	}
	for _, r := range repos {
		out[r] = true
	}
	return out
}

func (d *deletedStore) saveLocked(set map[string]bool) error {
	if err := os.MkdirAll(filepath.Dir(d.path), 0o755); err != nil {
		return err
	}
	list := make([]string, 0, len(set))
	for r := range set {
		list = append(list, r)
	}
	slices.Sort(list)
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(d.path, b)
}

func normalizeID(id string) string {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(id)
	}
	return id
}
