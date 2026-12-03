package workspace

import (
	"bytes"
	"cmp"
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

// Valid reports whether c is a recognized conflict resolution choice.
func (c ConflictChoice) Valid() bool {
	switch c {
	case ConflictKeepLocal, ConflictUseRemote:
		return true
	}
	return false
}

// Sentinel errors returned by git remote operations.
var (
	ErrMissingGit    = errors.New("git is not installed")
	ErrConflict      = errors.New("sync conflict")
	ErrGitInProgress = errors.New("a manual git merge, rebase, or cherry-pick is in progress in this workspace")
	ErrDetachedHead  = errors.New("workspace is on a detached HEAD; check out a branch before syncing")
)

// SyncResult describes what SyncRemote did on a linked workspace.
type SyncResult struct {
	Pulled    bool     // true when remote commits were merged into the working tree
	Skipped   bool     // true when canMutate returned false right before mutating files
	Conflicts []string // conflicting paths when ErrConflict is returned
}

// GitAvailable reports whether git is installed on PATH.
func GitAvailable() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// Clone clones remoteURL into <Root>/<wsID> under the workspace mutex so
// concurrent clones of the same workspace never race or wipe each other.
func (s *Store) Clone(ctx context.Context, remoteURL, wsID, token string) (*Workspace, error) {
	if !ValidName(wsID) {
		return nil, fmt.Errorf("invalid workspace id %q", wsID)
	}
	if !GitAvailable() {
		return nil, ErrMissingGit
	}
	if err := os.MkdirAll(s.Root, 0o755); err != nil {
		return nil, err
	}
	w := s.workspace(wsID)
	w.mu.Lock()
	defer w.mu.Unlock()

	if _, err := os.Stat(w.Dir); err == nil {
		return nil, fmt.Errorf("workspace %q already exists locally", wsID)
	}
	if _, err := runGit(ctx, s.Root, token, "clone", remoteURL, w.Dir); err != nil {
		_ = os.RemoveAll(w.Dir) // clean up partial clone on failure
		return nil, err
	}
	meta, err := readJSON[Meta](w.path(".tutortop", "workspace.json"))
	if err != nil {
		_ = os.RemoveAll(w.Dir) // remove non-Tutortop repo
		return nil, fmt.Errorf("cloned repository isn't a valid Tutortop workspace: %w", err)
	}
	w.Meta = meta
	_ = w.ensureSyncFilesLocked() // best effort; cloned workspace is already usable
	return w, nil
}

// OriginURL returns the workspace's git origin URL, or "" if not linked.
func (w *Workspace) OriginURL(ctx context.Context) string {
	out, err := runGit(ctx, w.Dir, "", "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// SetOrigin initializes git if needed, ensures sync files, and sets origin to
// remoteURL under w.mu.
func (w *Workspace) SetOrigin(ctx context.Context, remoteURL string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := os.Stat(filepath.Join(w.Dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if _, err := runGit(ctx, w.Dir, "", "init", "-q"); err != nil {
			return err
		}
	}
	if err := w.ensureSyncFilesLocked(); err != nil {
		return err
	}
	if w.OriginURL(ctx) != "" {
		_, err := runGit(ctx, w.Dir, "", "remote", "set-url", "origin", remoteURL)
		return err
	}
	_, err := runGit(ctx, w.Dir, "", "remote", "add", "origin", remoteURL)
	return err
}

// RemoveOrigin removes the local git origin remote under w.mu.
func (w *Workspace) RemoveOrigin(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.OriginURL(ctx) == "" {
		return nil
	}
	_, err := runGit(ctx, w.Dir, "", "remote", "remove", "origin")
	return err
}

// SyncRemote commits dirty files, fetches origin, reconciles branches, and
// pushes under w.mu. When canMutate is non-nil and returns false right before
// mutating files, SyncRemote returns Skipped=true without touching the tree.
func (w *Workspace) SyncRemote(ctx context.Context, token string, canMutate func() bool) (SyncResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	branch, remoteRef, err := w.prepareRemoteLocked(ctx, token)
	if err != nil {
		return SyncResult{}, err
	}
	if remoteRef == "" {
		return SyncResult{}, gitPush(ctx, w.Dir, branch, "", token)
	}
	if !gitHasCommonAncestor(ctx, w.Dir, remoteRef) {
		return SyncResult{Conflicts: gitDiffFiles(ctx, w.Dir, remoteRef)}, ErrConflict
	}
	ahead, behind, err := gitAheadBehind(ctx, w.Dir, remoteRef)
	if err != nil {
		return SyncResult{}, err
	}
	return w.reconcileLocked(ctx, branch, remoteRef, token, ahead, behind, canMutate)
}

// PushOnly commits dirty work and pushes to origin if the local branch is ahead
// (or the remote is empty). Used during app shutdown so quit never merges or
// downloads new data.
func (w *Workspace) PushOnly(ctx context.Context, token string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	branch, remoteRef, err := w.prepareRemoteLocked(ctx, token)
	if err != nil {
		return err
	}
	if remoteRef == "" {
		return gitPush(ctx, w.Dir, branch, "", token)
	}
	if !gitHasCommonAncestor(ctx, w.Dir, remoteRef) {
		return nil
	}
	ahead, behind, err := gitAheadBehind(ctx, w.Dir, remoteRef)
	if err != nil || ahead == 0 || behind > 0 {
		return err
	}
	return gitPush(ctx, w.Dir, branch, remoteRef, token)
}

// ResolveConflict resolves a diverged workspace (including delete/modify,
// binary, and unrelated-history conflicts) using choice, then pushes.
func (w *Workspace) ResolveConflict(ctx context.Context, token string, choice ConflictChoice) error {
	if !choice.Valid() {
		return fmt.Errorf("unknown conflict choice %q", choice)
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	branch, remoteRef, err := w.prepareRemoteLocked(ctx, token)
	if err != nil {
		return err
	}
	if remoteRef != "" {
		if err := gitResolveMerge(ctx, w.Dir, remoteRef, choice); err != nil {
			return err
		}
	}
	return gitPush(ctx, w.Dir, branch, remoteRef, token)
}

func (w *Workspace) prepareRemoteLocked(ctx context.Context, token string) (branch, remoteRef string, err error) {
	if err := checkGitState(w.Dir); err != nil {
		return "", "", err
	}
	if err := w.ensureSyncFilesLocked(); err != nil {
		return "", "", err
	}
	dirty, err := gitIsDirty(ctx, w.Dir)
	if err != nil {
		return "", "", err
	}
	if dirty {
		w.commitSilent("Sync workspace progress")
	}
	branch, err = gitCurrentBranch(ctx, w.Dir)
	if err != nil {
		return "", "", err
	}
	if _, err := runGit(ctx, w.Dir, token, "fetch", "origin", "--prune"); err != nil {
		return "", "", err
	}
	return branch, gitRemoteBranch(ctx, w.Dir, branch), nil
}

func (w *Workspace) reconcileLocked(ctx context.Context, branch, remoteRef, token string, ahead, behind int, canMutate func() bool) (SyncResult, error) {
	switch {
	case ahead == 0 && behind == 0:
		return SyncResult{}, nil
	case behind == 0:
		return SyncResult{}, gitPush(ctx, w.Dir, branch, remoteRef, token)
	case ahead == 0:
		if canMutate != nil && !canMutate() {
			return SyncResult{Skipped: true}, nil
		}
		if _, err := runGit(ctx, w.Dir, "", "merge", "--ff-only", remoteRef); err != nil {
			return SyncResult{}, err
		}
		return SyncResult{Pulled: true}, nil
	default:
		if canMutate != nil && !canMutate() {
			return SyncResult{Skipped: true}, nil
		}
		conflicts, err := gitMergeClean(ctx, w.Dir, remoteRef)
		if errors.Is(err, ErrConflict) {
			return SyncResult{Conflicts: conflicts}, ErrConflict
		}
		if err != nil {
			return SyncResult{}, err
		}
		// Keep Pulled=true even if the subsequent push fails so callers refresh
		// the UI for the merged commits on disk.
		return SyncResult{Pulled: true}, gitPush(ctx, w.Dir, branch, remoteRef, token)
	}
}

func (w *Workspace) git(args ...string) {
	_, _ = runGit(context.Background(), w.Dir, "", args...) // git is a convenience; the app works without it
}

func checkGitState(dir string) error {
	gitDir := filepath.Join(dir, ".git")
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD"} {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return ErrGitInProgress
		}
	}
	return nil
}

func gitCurrentBranch(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, "", "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", ErrDetachedHead
	}
	branch := strings.TrimSpace(out)
	if branch == "" {
		return "", ErrDetachedHead
	}
	return branch, nil
}

func gitIsDirty(ctx context.Context, dir string) (bool, error) {
	out, err := runGit(ctx, dir, "", "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func gitRemoteBranch(ctx context.Context, dir, localBranch string) string {
	candidate := "refs/remotes/origin/" + localBranch
	if _, err := runGit(ctx, dir, "", "show-ref", "--verify", "--quiet", candidate); err == nil {
		return "origin/" + localBranch
	}
	if out, err := runGit(ctx, dir, "", "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if ref := strings.TrimSpace(out); ref != "" {
			return ref
		}
	}
	for _, fallback := range []string{"main", "master"} {
		ref := "refs/remotes/origin/" + fallback
		if _, err := runGit(ctx, dir, "", "show-ref", "--verify", "--quiet", ref); err == nil {
			return "origin/" + fallback
		}
	}
	return ""
}

func gitHasCommonAncestor(ctx context.Context, dir, remoteRef string) bool {
	_, err := runGit(ctx, dir, "", "merge-base", "HEAD", remoteRef)
	return err == nil
}

func gitDiffFiles(ctx context.Context, dir, remoteRef string) []string {
	out, err := runGit(ctx, dir, "", "diff", "--name-only", "HEAD", remoteRef)
	if err != nil {
		return nil
	}
	var files []string
	for line := range strings.Lines(out) {
		if f := strings.TrimSpace(line); f != "" {
			files = append(files, f)
		}
	}
	return files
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

func gitMergeClean(ctx context.Context, dir, remoteRef string) ([]string, error) {
	_, err := runGit(ctx, dir, "",
		"-c", "user.name=Tutortop",
		"-c", "user.email=tutortop@localhost",
		"-c", "commit.gpgsign=false",
		"merge", "--no-edit", remoteRef,
	)
	if err == nil {
		return nil, nil
	}
	filesOut, diffErr := runGit(ctx, dir, "", "diff", "--name-only", "--diff-filter=U")
	var conflicts []string
	if diffErr == nil {
		for line := range strings.Lines(filesOut) {
			if f := strings.TrimSpace(line); f != "" {
				conflicts = append(conflicts, f)
			}
		}
	}
	_, _ = runGit(ctx, dir, "", "merge", "--abort") // always leave a clean working tree
	if len(conflicts) > 0 {
		return conflicts, ErrConflict
	}
	return nil, err
}

func gitResolveMerge(ctx context.Context, dir, remoteRef string, choice ConflictChoice) error {
	switch choice {
	case ConflictKeepLocal:
		_, err := runGit(ctx, dir, "",
			"-c", "user.name=Tutortop",
			"-c", "user.email=tutortop@localhost",
			"-c", "commit.gpgsign=false",
			"merge", "-s", "ours", "--no-edit", "--allow-unrelated-histories", remoteRef,
		)
		if err != nil {
			_, _ = runGit(ctx, dir, "", "merge", "--abort") // restore clean tree on failure
		}
		return err
	case ConflictUseRemote:
		// Start a merge without committing (tolerating conflicts), reset tree
		// and index to remoteRef's exact snapshot (handling delete/modify and
		// binary conflicts), then finalize the merge commit.
		_, _ = runGit(ctx, dir, "",
			"-c", "user.name=Tutortop",
			"-c", "user.email=tutortop@localhost",
			"-c", "commit.gpgsign=false",
			"merge", "--no-commit", "--no-ff", "--allow-unrelated-histories", remoteRef,
		) // non-zero exit is expected when conflicts exist
		if _, err := runGit(ctx, dir, "", "read-tree", "--reset", "-u", remoteRef); err != nil {
			_, _ = runGit(ctx, dir, "", "merge", "--abort") // restore clean tree on failure
			return err
		}
		_, err := runGit(ctx, dir, "",
			"-c", "user.name=Tutortop",
			"-c", "user.email=tutortop@localhost",
			"-c", "commit.gpgsign=false",
			"commit", "-m", "Resolve sync conflict (use GitHub version)", "--allow-empty",
		)
		if err != nil {
			_, _ = runGit(ctx, dir, "", "merge", "--abort") // restore clean tree on failure
		}
		return err
	}
	return fmt.Errorf("unknown conflict choice %q", choice)
}

func gitPush(ctx context.Context, dir, localBranch, remoteRef, token string) error {
	refspec := localBranch
	if remoteBranch, ok := strings.CutPrefix(remoteRef, "origin/"); ok && remoteBranch != "" {
		refspec = localBranch + ":" + remoteBranch
	}
	_, err := runGit(ctx, dir, token, "push", "-u", "origin", refspec)
	return err
}

// runGit runs git isolated from global/system ~/.gitconfig (preventing SSH
// insteadOf rewrites, GPG signing prompts, global hooks, and credential helper
// leakage) and passes GitHub auth via GIT_CONFIG_* env vars when token is set.
func runGit(ctx context.Context, dir, token string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	subproc.HideWindow(cmd)
	cmd.Dir = dir
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "GCM_")
	})
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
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
		msg := cmp.Or(strings.TrimSpace(stderr.String()), err.Error())
		return stdout.String(), fmt.Errorf("git %s: %s (%w)", strings.Join(args, " "), msg, err)
	}
	return stdout.String(), nil
}
