package workspace_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// twoComputers returns one workspace on two computers that sync through the
// same bare repository, as GitHub sync links them.
func twoComputers(t *testing.T) (a, b *workspace.Workspace) {
	t.Helper()
	if !workspace.GitAvailable() {
		t.Skip("git not installed")
	}
	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %s (%v)", out, err)
	}
	ctx := context.Background()
	a, err := (&workspace.Store{Root: t.TempDir()}).Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetOrigin(ctx, bare); err != nil {
		t.Fatal(err)
	}
	synced(t, a)
	b, err = (&workspace.Store{Root: t.TempDir()}).Clone(ctx, bare, a.ID, workspace.Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

// synced syncs w with its origin and fails the test on any error.
func synced(t *testing.T, w *workspace.Workspace) workspace.SyncResult {
	t.Helper()
	res, err := w.SyncRemote(context.Background(), workspace.Credentials{}, nil)
	if err != nil {
		t.Fatalf("SyncRemote: %v", err)
	}
	return res
}

func submitted(t *testing.T, w *workspace.Workspace, taskID string) {
	t.Helper()
	if err := w.RecordAttempt(workspace.Attempt{TaskID: taskID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
}

// Both computers' attempts survive a sync: the attempt log merges line by
// line (merge=union), so progress made on each is never a conflict.
func TestSyncMergesBothComputersAttempts(t *testing.T) {
	a, b := twoComputers(t)
	submitted(t, a, "0001-a")
	a.Commit("Attempt on A")
	submitted(t, b, "0002-b")
	b.Commit("Attempt on B")

	synced(t, a)
	if res := synced(t, b); !res.Pulled {
		t.Errorf("B's sync = %+v, want A's attempt pulled", res)
	}
	synced(t, a)
	for name, w := range map[string]*workspace.Workspace{"A": a, "B": b} {
		if attempts, err := w.Attempts(); err != nil || len(attempts) != 2 {
			t.Errorf("%s has attempts %+v, %v; want both computers'", name, attempts, err)
		}
	}
}

// Edits to the same file on both computers are a conflict: the sync leaves no
// conflict markers behind and names the file. Keeping this computer's version
// still takes the other's changes to other files, and both computers'
// attempts.
func TestConflictKeepLocalKeepsTheRest(t *testing.T) {
	a, b := twoComputers(t)
	ctx := context.Background()
	if _, err := a.SaveMission("mission from A"); err != nil {
		t.Fatal(err)
	}
	submitted(t, a, "0001-a")
	if _, err := a.SaveNotes("notes from A"); err != nil {
		t.Fatal(err)
	}
	synced(t, a)
	submitted(t, b, "0002-b")
	if _, err := b.SaveNotes("notes from B"); err != nil {
		t.Fatal(err)
	}

	res, err := b.SyncRemote(ctx, workspace.Credentials{}, nil)
	if !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("SyncRemote = %v, want ErrConflict", err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0] != "NOTES.md" {
		t.Errorf("conflicts = %v, want [NOTES.md]", res.Conflicts)
	}
	if got := b.ReadDoc("NOTES.md"); strings.Contains(got, "<<<<<<<") {
		t.Errorf("NOTES.md has conflict markers: %q", got)
	}

	if _, err := b.ResolveConflict(ctx, workspace.Credentials{}, workspace.ConflictKeepLocal, nil); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	if got := strings.TrimSpace(b.ReadDoc("NOTES.md")); got != "notes from B" {
		t.Errorf("B's NOTES.md = %q, want its own", got)
	}
	if got := strings.TrimSpace(b.ReadDoc("MISSION.md")); got != "mission from A" {
		t.Errorf("B's MISSION.md = %q, want A's, which didn't conflict", got)
	}
	if attempts, err := b.Attempts(); err != nil || len(attempts) != 2 {
		t.Errorf("B's attempts = %+v, %v; want both computers'", attempts, err)
	}
	synced(t, a)
	if got := strings.TrimSpace(a.ReadDoc("NOTES.md")); got != "notes from B" {
		t.Errorf("A's NOTES.md = %q, want B's choice", got)
	}
}

// Taking the other computer's version accepts its deletion of a file this one
// edited.
func TestConflictUseRemoteTakesDeletion(t *testing.T) {
	a, b := twoComputers(t)
	ctx := context.Background()
	if _, err := a.SaveNotes("notes"); err != nil {
		t.Fatal(err)
	}
	synced(t, a)
	synced(t, b)

	if err := os.Remove(filepath.Join(a.Dir, "NOTES.md")); err != nil {
		t.Fatal(err)
	}
	a.Commit("Delete notes on A")
	synced(t, a)
	if _, err := b.SaveNotes("edited on B after A deleted"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SyncRemote(ctx, workspace.Credentials{}, nil); !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("SyncRemote = %v, want ErrConflict", err)
	}
	if _, err := b.ResolveConflict(ctx, workspace.Credentials{}, workspace.ConflictUseRemote, nil); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.Dir, "NOTES.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("NOTES.md is still on B after taking A's deletion: %v", err)
	}
}
