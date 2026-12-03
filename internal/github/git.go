package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/LukasKH/tutortop/internal/subproc"
)

// ConflictChoice decides how ResolveConflict resolves a diverged workspace.
type ConflictChoice string

const (
	ConflictKeepLocal ConflictChoice = "local"
	ConflictUseRemote ConflictChoice = "remote"
)

func (c ConflictChoice) valid() bool {
	switch c {
	case ConflictKeepLocal, ConflictUseRemote:
		return true
	}
	return false
}

func gitAvailable() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func gitInit(ctx context.Context, dir string) error {
	_, err := runGit(ctx, dir, "", "init", "-q")
	return err
}

func gitOriginURL(ctx context.Context, dir string) string {
	out, err := runGit(ctx, dir, "", "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func gitSetOrigin(ctx context.Context, dir, remoteURL string) error {
	if gitOriginURL(ctx, dir) != "" {
		_, err := runGit(ctx, dir, "", "remote", "set-url", "origin", remoteURL)
		return err
	}
	_, err := runGit(ctx, dir, "", "remote", "add", "origin", remoteURL)
	return err
}

func gitRemoveOrigin(ctx context.Context, dir string) error {
	if gitOriginURL(ctx, dir) == "" {
		return nil
	}
	_, err := runGit(ctx, dir, "", "remote", "remove", "origin")
	return err
}

func gitCurrentBranch(ctx context.Context, dir string) string {
	out, err := runGit(ctx, dir, "", "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "main"
	}
	return firstNonEmpty(strings.TrimSpace(out), "main")
}

func gitIsDirty(ctx context.Context, dir string) (bool, error) {
	out, err := runGit(ctx, dir, "", "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func gitFetch(ctx context.Context, dir, token string) error {
	_, err := runGit(ctx, dir, token, "fetch", "origin", "--prune")
	return err
}

// gitRemoteBranch finds the remote tracking ref for localBranch on origin,
// falling back to origin/HEAD when branch names differ (e.g. main vs master).
func gitRemoteBranch(ctx context.Context, dir, localBranch string) (remoteRef string, exists bool) {
	candidate := "refs/remotes/origin/" + localBranch
	if _, err := runGit(ctx, dir, "", "show-ref", "--verify", "--quiet", candidate); err == nil {
		return "origin/" + localBranch, true
	}
	out, err := runGit(ctx, dir, "", "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err == nil {
		if ref := strings.TrimSpace(out); ref != "" {
			return ref, true
		}
	}
	for _, fallback := range []string{"main", "master"} {
		ref := "refs/remotes/origin/" + fallback
		if _, err := runGit(ctx, dir, "", "show-ref", "--verify", "--quiet", ref); err == nil {
			return "origin/" + fallback, true
		}
	}
	return "", false
}

func gitAheadBehind(ctx context.Context, dir, remoteRef string) (ahead, behind int, err error) {
	out, err := runGit(ctx, dir, "", "rev-list", "--left-right", "--count", "HEAD..."+remoteRef)
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list output %q", out)
	}
	ahead, err = strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, err
	}
	behind, err = strconv.Atoi(fields[1])
	return ahead, behind, err
}

func gitMergeFF(ctx context.Context, dir, remoteRef string) error {
	_, err := runGit(ctx, dir, "", "merge", "--ff-only", remoteRef)
	return err
}

// gitMergeClean merges remoteRef without prompting. On conflict it aborts the
// merge so the workspace never holds conflict markers, returning the list of
// conflicting paths and ErrConflict.
func gitMergeClean(ctx context.Context, dir, remoteRef string) ([]string, error) {
	_, err := runGit(ctx, dir, "", "-c", "user.name=Tutortop", "-c", "user.email=tutortop@localhost", "merge", "--no-edit", remoteRef)
	if err == nil {
		return nil, nil
	}
	filesOut, _ := runGit(ctx, dir, "", "diff", "--name-only", "--diff-filter=U")
	var conflicts []string
	for line := range strings.Lines(filesOut) {
		if f := strings.TrimSpace(line); f != "" {
			conflicts = append(conflicts, f)
		}
	}
	_, _ = runGit(ctx, dir, "", "merge", "--abort") // always restore clean tree
	if len(conflicts) > 0 {
		return conflicts, ErrConflict
	}
	return nil, err
}

func gitResolveMerge(ctx context.Context, dir, remoteRef string, choice ConflictChoice) error {
	strategy := "ours"
	switch choice {
	case ConflictKeepLocal:
		strategy = "ours"
	case ConflictUseRemote:
		strategy = "theirs"
	}
	_, err := runGit(ctx, dir, "", "-c", "user.name=Tutortop", "-c", "user.email=tutortop@localhost", "merge", "-X", strategy, "--no-edit", remoteRef)
	if err != nil {
		_, _ = runGit(ctx, dir, "", "merge", "--abort")
	}
	return err
}

func gitPush(ctx context.Context, dir, localBranch, remoteRef, token string) error {
	refspec := localBranch
	if remoteBranch, ok := strings.CutPrefix(remoteRef, "origin/"); ok && remoteBranch != "" {
		refspec = localBranch + ":" + remoteBranch
	}
	_, err := runGit(ctx, dir, token, "push", "-u", "origin", refspec)
	return err
}

func gitClone(ctx context.Context, remoteURL, dstDir, token string) error {
	_, err := runGit(ctx, filepath.Dir(dstDir), token, "clone", remoteURL, dstDir)
	return err
}

// repoHTMLURL turns a GitHub HTTPS clone URL into a browser URL, or "" for
// non-GitHub remotes.
func repoHTMLURL(remoteURL string) string {
	u := strings.TrimSpace(remoteURL)
	if !strings.HasPrefix(u, "https://github.com/") {
		return ""
	}
	return strings.TrimSuffix(u, ".git")
}

// runGit runs git in dir, stripping inherited GIT_* vars and passing the GitHub
// OAuth token via GIT_CONFIG_* env vars (so the token never touches .git/config,
// temp files, or argv).
func runGit(ctx context.Context, dir, token string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	subproc.HideWindow(cmd)
	cmd.Dir = dir
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	if token != "" {
		creds := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+creds,
		)
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return stdout.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return stdout.String(), fmt.Errorf("git %s: %s (%w)", strings.Join(args, " "), msg, err)
	}
	return stdout.String(), nil
}

// errMissingGit is returned when git isn't installed on the machine.
var errMissingGit = errors.New("git is not installed")
