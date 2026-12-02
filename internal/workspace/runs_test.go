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

// A task's last run outlasts a restart, stays under .tutortop/private/, and is
// gitignored so check output isn't committed to git history.
func TestLastRunPersistsAndIsGitignored(t *testing.T) {
	w := newWorkspace(t)
	res := sandbox.Result{Status: sandbox.StatusFailed, Tests: []sandbox.TestResult{
		{Name: "TestVisible", Passed: true},
		{Name: "TestHiddenEdge", Hidden: true, Message: "secret expectation"},
	}}
	if err := w.SaveLastRun("0001-wrap", res); err != nil {
		t.Fatal(err)
	}

	s := &workspace.Store{Root: filepath.Dir(w.Dir)}
	reopened, err := s.Open(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reopened.LastRun("0001-wrap"); !ok || !reflect.DeepEqual(got, res) {
		t.Fatalf("after reopening: %+v, %v", got, ok)
	}

	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	w.Commit("Save work")
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = w.Dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "last_run.json") {
		t.Errorf("last_run.json was committed to git:\n%s", out)
	}
}
