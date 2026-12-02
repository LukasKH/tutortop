package workspace

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/LukasKH/tutortop/internal/sandbox"
)

// A task's latest test run is kept so its tutor knows how the learner's
// last check went, even after a restart. It lives under .tutortop/private/
// and is gitignored by .tutortop/private/.gitignore so per-run output stays
// out of git history. It goes when the workspace is deleted.

// SaveLastRun keeps a task's latest test run, replacing the one before.
func (w *Workspace) SaveLastRun(taskID string, res sandbox.Result) error {
	if !validName(taskID) {
		return fmt.Errorf("invalid task id %q", taskID)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.lastRunPath(taskID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := w.ensurePrivateGitignore(); err != nil {
		return err
	}
	return writeJSON(p, res)
}

// LastRun returns a task's latest test run, if it was run.
func (w *Workspace) LastRun(taskID string) (sandbox.Result, bool) {
	if !validName(taskID) {
		return sandbox.Result{}, false
	}
	res, err := readJSON[sandbox.Result](w.lastRunPath(taskID))
	return res, err == nil
}

func (w *Workspace) lastRunPath(taskID string) string {
	return w.private("tasks", taskID, "last_run.json")
}
