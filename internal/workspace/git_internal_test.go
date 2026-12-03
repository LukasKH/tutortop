package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A sync cancelled mid-merge (by shutdown or a timeout) must still abort the
// merge, or MERGE_HEAD and conflict markers block every later sync.
func TestGitAbortMergeRunsAfterCancel(t *testing.T) {
	if !GitAvailable() {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	ctx := context.Background()
	notes := filepath.Join(dir, "NOTES.md")
	git := func(args ...string) {
		t.Helper()
		if _, err := runGit(ctx, dir, "", args...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(notes, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	git("checkout", "-qb", "other")
	write("other\n")
	git("commit", "-qam", "other")
	git("checkout", "-q", "-")
	write("local\n")
	git("commit", "-qam", "local")
	if _, err := runGit(ctx, dir, "", "merge", "other"); err == nil {
		t.Fatal("merge succeeded; want a conflict")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := gitAbortMerge(cancelled, dir); err != nil {
		t.Fatalf("gitAbortMerge after cancel: %v", err)
	}
	if mergeInProgress(dir) {
		t.Error("MERGE_HEAD left behind")
	}
	if got, _ := os.ReadFile(notes); string(got) != "local\n" {
		t.Errorf("NOTES.md = %q after abort, want the local version", got)
	}
	if err := gitAbortMerge(cancelled, dir); err != nil {
		t.Errorf("gitAbortMerge without a merge in progress: %v", err)
	}
}
