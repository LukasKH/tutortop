package workspace_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// MigratePrivate moves legacy private files into .tutortop/private/, drops
// obsolete reference/ and duplicate tests/ folders, commits the rest (except
// gitignored last_run.json), leaves unmatched folders alone, and removes
// LegacyPrivateRoot once empty. Until migration succeeds, Open refuses the
// affected workspace so it cannot be opened with missing lessons or tests.
func TestMigratePrivate(t *testing.T) {
	s := &workspace.Store{Root: t.TempDir(), LegacyPrivateRoot: t.TempDir()}
	w, lesson, task, lastRun := newLegacyWorkspace(t, s)

	// Before migration completes, the workspace stays unavailable.
	if _, err := s.Open(w.ID); !errors.Is(err, workspace.ErrNeedsMigration) {
		t.Fatalf("Open before migration = %v, want ErrNeedsMigration", err)
	}
	// Home still lists it, saying why it can't be opened; a folder that isn't a
	// workspace isn't listed.
	if err := os.Mkdir(filepath.Join(s.Root, "not-a-workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if list, err := s.List(); err != nil || len(list) != 1 || list[0].ID != w.ID || !strings.Contains(list[0].Problem, "could not be migrated") {
		t.Fatalf("List() before migration = %+v, %v; want %s with its problem", list, err, w.ID)
	}

	// A folder belonging to another workspaces root must be left alone.
	otherLegacy := filepath.Join(s.LegacyPrivateRoot, "other-root-topic")
	if err := os.MkdirAll(otherLegacy, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := s.MigratePrivate(); err != nil {
		t.Fatalf("MigratePrivate() error = %v", err)
	}
	assertMigratedWorkspace(t, s, w, lesson.ID, task.ID, lastRun)
	if list, _ := s.List(); len(list) != 1 || list[0].Problem != "" {
		t.Fatalf("List() after migration = %+v, want it openable", list)
	}

	if _, err := os.Stat(filepath.Join(s.LegacyPrivateRoot, w.ID)); !os.IsNotExist(err) {
		t.Errorf("legacy folder still exists after migration: %v", err)
	}
	if _, err := os.Stat(otherLegacy); err != nil {
		t.Errorf("other root's legacy folder was removed: %v", err)
	}

	// Once the last legacy folder is gone, MigratePrivate removes LegacyPrivateRoot.
	if err := os.RemoveAll(otherLegacy); err != nil {
		t.Fatal(err)
	}
	if err := s.MigratePrivate(); err != nil {
		t.Fatalf("cleanup MigratePrivate() error = %v", err)
	}
	if _, err := os.Stat(s.LegacyPrivateRoot); !os.IsNotExist(err) {
		t.Errorf("empty LegacyPrivateRoot wasn't removed: %v", err)
	}
}

// Re-running migration never overwrites an already-migrated workspace, and
// Delete cleans up any leftover legacy folder for that workspace.
func TestMigratePrivateSkipsExistingAndDeleteCleansLegacy(t *testing.T) {
	s := &workspace.Store{Root: t.TempDir(), LegacyPrivateRoot: t.TempDir()}
	w, err := s.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	approve(t, w, "a")
	lesson := addLesson(t, w, "a")

	stale := filepath.Join(s.LegacyPrivateRoot, w.ID)
	if err := os.MkdirAll(filepath.Join(stale, "lessons", lesson.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "lessons", lesson.ID, "lesson.yaml"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := s.MigratePrivate(); err != nil {
		t.Fatalf("MigratePrivate() error = %v", err)
	}
	if d, err := w.Lesson(lesson.ID); err != nil || len(d.Quiz) != 3 {
		t.Fatalf("already-migrated lesson was overwritten: %+v, %v", d, err)
	}

	if err := s.Delete(w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("Delete left legacy folder behind: %v", err)
	}
}

// If LegacyPrivateRoot is unreadable, Open refuses an unmigrated workspace
// instead of treating the permission error as "no legacy files".
func TestOpenRefusesWhenLegacyRootUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0000 does not block stat for root or on Windows")
	}
	s := &workspace.Store{Root: t.TempDir(), LegacyPrivateRoot: t.TempDir()}
	w, _, _, _ := newLegacyWorkspace(t, s)

	if err := os.Chmod(s.LegacyPrivateRoot, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.LegacyPrivateRoot, 0o755) })

	if _, err := s.Open(w.ID); !errors.Is(err, workspace.ErrNeedsMigration) {
		t.Fatalf("Open with unreadable LegacyPrivateRoot = %v, want ErrNeedsMigration", err)
	}
}

// newLegacyWorkspace creates a workspace with a lesson, task, and last run,
// moves .tutortop/private out to s.LegacyPrivateRoot, and populates the
// pre-consolidation reference/ and duplicate tests/ folders.
func newLegacyWorkspace(t *testing.T, s *workspace.Store) (*workspace.Workspace, workspace.LessonInfo, workspace.TaskInfo, sandbox.Result) {
	t.Helper()
	w, err := s.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	approve(t, w, "a")
	lesson := addLesson(t, w, "a")
	task := addTask(t, w, "a")
	lastRun := sandbox.Result{Status: sandbox.StatusFailed, Tests: []sandbox.TestResult{
		{Name: "TestSumHidden", Hidden: true, Message: "wrong total"},
	}}
	if err := w.SaveLastRun(task.ID, lastRun); err != nil {
		t.Fatal(err)
	}
	privDst := filepath.Join(w.Dir, ".tutortop", "private")
	privLegacy := filepath.Join(s.LegacyPrivateRoot, w.ID)
	if err := os.Rename(privDst, privLegacy); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(privLegacy, ".gitignore"))
	writeLegacyFile(t, filepath.Join(privLegacy, "tasks", task.ID, "reference", "sum.go"), "package task\nfunc Sum(a, b int) int { return a + b }\n")
	writeLegacyFile(t, filepath.Join(privLegacy, "tasks", task.ID, "tests", "sum_test.go"), "package task\n")
	w.Commit("Simulate pre-consolidation workspace")
	return w, lesson, task, lastRun
}

func writeLegacyFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertMigratedWorkspace(t *testing.T, s *workspace.Store, w *workspace.Workspace, lessonID, taskID string, lastRun sandbox.Result) {
	t.Helper()
	reopened, err := s.Open(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := reopened.Lesson(lessonID); err != nil || len(d.Quiz) != 3 {
		t.Fatalf("Lesson after migration = %+v, %v", d, err)
	}
	if job, err := reopened.Job(taskID, workspace.CheckSubmit); err != nil || len(job.Tests) == 0 || len(job.HiddenTests) == 0 {
		t.Fatalf("Job after migration = %+v, %v", job, err)
	}
	if got, ok := reopened.LastRun(taskID); !ok || !reflect.DeepEqual(got, lastRun) {
		t.Fatalf("LastRun after migration = %+v, %v; want %+v", got, ok, lastRun)
	}
	for _, obsolete := range []string{
		filepath.Join(w.Dir, ".tutortop", "private", "tasks", taskID, "reference"),
		filepath.Join(w.Dir, ".tutortop", "private", "tasks", taskID, "tests"),
	} {
		if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
			t.Errorf("obsolete legacy path wasn't removed: %s", obsolete)
		}
	}
	assertMigratedGitTracking(t, w.Dir, lessonID, taskID)
}

func assertMigratedGitTracking(t *testing.T, dir, lessonID, taskID string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	tracked := string(out)
	for _, want := range []string{
		".tutortop/private/lessons/" + lessonID + "/lesson.yaml",
		".tutortop/private/tasks/" + taskID + "/hidden/",
	} {
		if !strings.Contains(tracked, want) {
			t.Errorf("migrated file %q wasn't committed:\n%s", want, tracked)
		}
	}
	for _, unwanted := range []string{"last_run.json", "/reference/", ".tutortop/private/tasks/" + taskID + "/tests/"} {
		if strings.Contains(tracked, unwanted) {
			t.Errorf("unwanted path %q was committed:\n%s", unwanted, tracked)
		}
	}
}
