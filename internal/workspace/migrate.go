package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// MigratePrivate moves any legacy private workspace folders from
// LegacyPrivateRoot into each matching workspace's .tutortop/private/ folder
// and commits them. Folders without a matching workspace in Root are left
// untouched so they can migrate if the user switches back to that folder.
func (s *Store) MigratePrivate() error {
	if s.LegacyPrivateRoot == "" {
		return nil
	}
	entries, err := os.ReadDir(s.LegacyPrivateRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		w, err := s.open(e.Name())
		if err != nil {
			continue // belongs to another workspaces folder, or not a workspace
		}
		if err := s.migrateWorkspace(w); err != nil {
			errs = append(errs, fmt.Errorf("migrating %s: %w", w.ID, err))
		}
	}
	_ = os.Remove(s.LegacyPrivateRoot) // removes the folder only once empty
	return errors.Join(errs...)
}

func (s *Store) migrateWorkspace(w *Workspace) error {
	src := filepath.Join(s.LegacyPrivateRoot, w.ID)
	dst := w.private()
	if _, err := os.Stat(dst); err == nil {
		return nil // already migrated
	}
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := moveDir(src, dst, w.path(".tutortop", "chat")); err != nil {
		return err
	}
	cleanLegacyPrivate(w)
	w.Commit("Move private files into workspace")
	return nil
}

// cleanLegacyPrivate drops files from the pre-consolidation layout that are no
// longer stored under .tutortop/private/: reference solutions and duplicate
// visible test copies.
func cleanLegacyPrivate(w *Workspace) {
	entries, err := os.ReadDir(w.private("tasks"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		_ = os.RemoveAll(w.private("tasks", e.Name(), "reference")) // a leftover copy only takes disk space
		if _, err := os.Stat(w.path("tasks", e.Name(), "tests")); err == nil {
			_ = os.RemoveAll(w.private("tasks", e.Name(), "tests")) // a leftover copy only takes disk space
		}
	}
}

// moveDir moves src to dst atomically on the same filesystem, falling back to
// copying via a gitignored staging directory on dst's filesystem when rename
// fails (for example across drives).
func moveDir(src, dst, stageParent string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	return copyAndSwapDir(src, dst, stageParent)
}

func copyAndSwapDir(src, dst, stageParent string) error {
	if err := os.MkdirAll(stageParent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(stageParent, ".private-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }() // cleaned up on error; already renamed on success
	if err := os.CopyFS(tmp, os.DirFS(src)); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}
