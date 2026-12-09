package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// A pass the attempt log can't record isn't announced: the learner would be
// told they passed while their progress doesn't show it.
func TestUnrecordedPassIsNotAnnounced(t *testing.T) {
	a, w, tutor := startPlanned(t)
	needSandbox(t, a)
	t.Cleanup(func() { _ = a.runner.RemoveCache(context.Background(), w.ID) })
	taskID, _ := addObjective(t, w)
	log := filepath.Join(w.Dir, ".tutortop", "attempts.jsonl")
	if err := os.RemoveAll(log); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0o755); err != nil {
		t.Fatal(err)
	}

	reference := sandbox.Files{"sum.go": "package task\n\nfunc Sum(a, b int) int { return a + b }\n"}
	res, err := a.Tasks.RunTests(w.ID, taskID, reference, true)
	if err == nil {
		t.Fatal("RunTests succeeded without recording the attempt")
	}
	if res.Status != sandbox.StatusPassed {
		t.Fatalf("the reference %s, want passed:\n%s", res.Status, res.Output)
	}
	if chat, _ := w.Chat(workspace.TaskThread(taskID)); len(chat) != 0 {
		t.Fatalf("task chat %+v, want no pass notice", chat)
	}
	tutor.noMoreTurns(t)
}
