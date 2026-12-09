package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
		if _, err := runGit(ctx, dir, args...); err != nil {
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
	if _, err := runGit(ctx, dir, "merge", "other"); err == nil {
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

// git sends the token only to the host it's for, which tests point at a fake
// GitHub, and to no host without one.
func TestRunGitSendsTokenOnlyToItsHost(t *testing.T) {
	if !GitAvailable() {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	headers := func(creds Credentials, host string) string {
		t.Helper()
		out, _ := runGitAs(ctx, dir, creds, "config", "--get-all", "http."+host+".extraheader") // exits 1 when unset
		return strings.TrimSpace(out)
	}
	creds := Credentials{Host: "https://git.example.test/", Token: "secret"}
	if got := headers(creds, creds.Host); !strings.Contains(got, "AUTHORIZATION: basic") {
		t.Errorf("headers for %s = %q, want the token", creds.Host, got)
	}
	if got := headers(creds, "https://github.com/"); got != "" {
		t.Errorf("headers for github.com = %q, want none", got)
	}
	if got := headers(Credentials{Token: "secret"}, "https://github.com/"); got != "" {
		t.Errorf("headers without a host = %q, want none", got)
	}
}
