package workspace_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// MigratePrivate moves legacy private files into .tutortop/private/, commits
// them (except gitignored last_run.json), leaves unmatched folders alone, and
// removes LegacyPrivateRoot once empty.
func TestMigratePrivate(t *testing.T) {
	s := &workspace.Store{Root: t.TempDir(), LegacyPrivateRoot: t.TempDir()}
	w, lesson, task, lastRun := newLegacyWorkspace(t, s)

	// A folder belonging to another workspaces root must be left alone.
	otherLegacy := filepath.Join(s.LegacyPrivateRoot, "other-root-topic")
	if err := os.MkdirAll(otherLegacy, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := s.MigratePrivate(); err != nil {
		t.Fatalf("MigratePrivate() error = %v", err)
	}
	assertMigratedWorkspace(t, s, w, lesson.ID, task.ID, lastRun)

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

// newLegacyWorkspace creates a workspace with a lesson, task, and last run,
// then moves .tutortop/private out to s.LegacyPrivateRoot to simulate a
// pre-consolidation layout.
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
	w.Commit("Simulate pre-consolidation workspace")
	return w, lesson, task, lastRun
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
	if job, err := reopened.Job(taskID, true); err != nil || len(job.Tests) == 0 || len(job.HiddenTests) == 0 {
		t.Fatalf("Job after migration = %+v, %v", job, err)
	}
	if got, ok := reopened.LastRun(taskID); !ok || !reflect.DeepEqual(got, lastRun) {
		t.Fatalf("LastRun after migration = %+v, %v; want %+v", got, ok, lastRun)
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = w.Dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	tracked := string(out)
	if !strings.Contains(tracked, ".tutortop/private/lessons/"+lessonID+"/lesson.yaml") {
		t.Errorf("migrated lesson wasn't committed:\n%s", tracked)
	}
	if !strings.Contains(tracked, ".tutortop/private/tasks/"+taskID+"/hidden/") {
		t.Errorf("migrated hidden tests weren't committed:\n%s", tracked)
	}
	if strings.Contains(tracked, "last_run.json") {
		t.Errorf("migrated last_run.json was committed:\n%s", tracked)
	}
}
