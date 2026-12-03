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

// Clone clones remoteURL into a hidden temporary directory under Root, validates
// that it is a Tutortop workspace, and atomically renames it into <Root>/<wsID>
// under the workspace mutex so partial clones never appear in List() or race
// Store.Create.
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
	tmpDir, err := os.MkdirTemp(s.Root, ".clone-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }() // no-op after successful rename

	if _, err := runGit(ctx, s.Root, token, "clone", remoteURL, tmpDir); err != nil {
		return nil, err
	}
	meta, err := readJSON[Meta](filepath.Join(tmpDir, ".tutortop", "workspace.json"))
	if err != nil {
		return nil, fmt.Errorf("cloned repository isn't a valid Tutortop workspace: %w", err)
	}

	w := s.workspace(wsID)
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := os.Stat(w.Dir); err == nil {
		return nil, fmt.Errorf("workspace %q already exists locally", wsID)
	}
	if err := os.Rename(tmpDir, w.Dir); err != nil {
		return nil, err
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
// pushes. syncMu serializes concurrent syncs on the same workspace while w.mu
// is held only for local commits and merges—never during network fetch or
// push—so autosave and test runs stay responsive on slow networks.
func (w *Workspace) SyncRemote(ctx context.Context, token string, canMutate func() bool) (SyncResult, error) {
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()

	branch, err := w.prepareLocal(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	if _, err := runGit(ctx, w.Dir, token, "fetch", "origin", "--prune"); err != nil {
		return SyncResult{}, err
	}
	res, remoteRef, needPush, err := w.reconcileAfterFetch(ctx, branch, canMutate)
	if err != nil || !needPush {
		return res, err
	}
	// Keep res.Pulled=true even if the subsequent push fails so callers refresh
	// the UI for the merged commits already on disk.
	return res, gitPush(ctx, w.Dir, branch, remoteRef, token)
}

// PushOnly commits dirty work and pushes to origin if the local branch is ahead
// (or the remote is empty). Used during app shutdown so quit never merges or
// downloads new data.
func (w *Workspace) PushOnly(ctx context.Context, token string) error {
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()

	branch, err := w.prepareLocal(ctx)
	if err != nil {
		return err
	}
	if _, err := runGit(ctx, w.Dir, token, "fetch", "origin", "--prune"); err != nil {
		return err
	}
	remoteRef := gitRemoteBranch(ctx, w.Dir, branch)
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

// ResolveConflict resolves a diverged workspace while preserving non-conflicting
// changes and merge=union progress from both machines, then pushes.
func (w *Workspace) ResolveConflict(ctx context.Context, token string, choice ConflictChoice) error {
	if !choice.Valid() {
		return fmt.Errorf("unknown conflict choice %q", choice)
	}
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()

	branch, err := w.prepareLocal(ctx)
	if err != nil {
		return err
	}
	if _, err := runGit(ctx, w.Dir, token, "fetch", "origin", "--prune"); err != nil {
		return err
	}
	w.mu.Lock()
	remoteRef, mergeErr := w.resolveMergeLocked(ctx, branch, choice)
	w.mu.Unlock()
	if mergeErr != nil {
		return mergeErr
	}
	return gitPush(ctx, w.Dir, branch, remoteRef, token)
}

func (w *Workspace) prepareLocal(ctx context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prepareLocalLocked(ctx)
}

func (w *Workspace) prepareLocalLocked(ctx context.Context) (string, error) {
	if err := checkGitState(w.Dir); err != nil {
		return "", err
	}
	if err := w.ensureSyncFilesLocked(); err != nil {
		return "", err
	}
	if err := w.commitIfDirtyLocked(ctx); err != nil {
		return "", err
	}
	return gitCurrentBranch(ctx, w.Dir)
}

func (w *Workspace) commitIfDirtyLocked(ctx context.Context) error {
	dirty, err := gitIsDirty(ctx, w.Dir)
	if err != nil || !dirty {
		return err
	}
	w.commitSilent("Sync workspace progress")
	stillDirty, err := gitIsDirty(ctx, w.Dir)
	if err != nil {
		return err
	}
	if stillDirty {
		return errors.New("could not commit local workspace changes before syncing")
	}
	return nil
}

func (w *Workspace) reconcileAfterFetch(ctx context.Context, branch string, canMutate func() bool) (res SyncResult, remoteRef string, needPush bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := checkGitState(w.Dir); err != nil {
		return SyncResult{}, "", false, err
	}
	if err := w.commitIfDirtyLocked(ctx); err != nil {
		return SyncResult{}, "", false, err
	}
	remoteRef = gitRemoteBranch(ctx, w.Dir, branch)
	if remoteRef == "" {
		return SyncResult{}, "", true, nil
	}
	if !gitHasCommonAncestor(ctx, w.Dir, remoteRef) {
		return SyncResult{Conflicts: gitDiffFiles(ctx, w.Dir, remoteRef)}, remoteRef, false, ErrConflict
	}
	ahead, behind, err := gitAheadBehind(ctx, w.Dir, remoteRef)
	if err != nil {
		return SyncResult{}, remoteRef, false, err
	}
	switch {
	case ahead == 0 && behind == 0:
		return SyncResult{}, remoteRef, false, nil
	case behind == 0:
		return SyncResult{}, remoteRef, true, nil
	case ahead == 0:
		if canMutate != nil && !canMutate() {
			return SyncResult{Skipped: true}, remoteRef, false, nil
		}
		if _, err := runGit(ctx, w.Dir, "", "merge", "--ff-only", remoteRef); err != nil {
			return SyncResult{}, remoteRef, false, err
		}
		return SyncResult{Pulled: true}, remoteRef, false, nil
	default:
		if canMutate != nil && !canMutate() {
			return SyncResult{Skipped: true}, remoteRef, false, nil
		}
		conflicts, err := gitMergeClean(ctx, w.Dir, remoteRef)
		if errors.Is(err, ErrConflict) {
			return SyncResult{Conflicts: conflicts}, remoteRef, false, ErrConflict
		}
		if err != nil {
			return SyncResult{}, remoteRef, false, err
		}
		return SyncResult{Pulled: true}, remoteRef, true, nil
	}
}

func (w *Workspace) resolveMergeLocked(ctx context.Context, branch string, choice ConflictChoice) (string, error) {
	if err := checkGitState(w.Dir); err != nil {
		return "", err
	}
	if err := w.commitIfDirtyLocked(ctx); err != nil {
		return "", err
	}
	remoteRef := gitRemoteBranch(ctx, w.Dir, branch)
	if remoteRef == "" {
		return "", nil
	}
	if err := gitResolveMerge(ctx, w.Dir, remoteRef, choice); err != nil {
		return remoteRef, err
	}
	return remoteRef, nil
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
	if err == nil {
		if branch := strings.TrimSpace(out); branch != "" {
			return branch, nil
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if _, headErr := runGit(ctx, dir, "", "rev-parse", "--verify", "--quiet", "HEAD"); headErr == nil {
		return "", ErrDetachedHead
	}
	if err != nil {
		return "", err
	}
	return "", ErrDetachedHead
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

// gitResolveMerge merges remoteRef with -X ours|theirs so non-conflicting files
// and merge=union progress logs from both sides are preserved, then resolves
// any remaining tree/delete/binary conflicts according to choice.
func gitResolveMerge(ctx context.Context, dir, remoteRef string, choice ConflictChoice) error {
	var strategy string
	switch choice {
	case ConflictKeepLocal:
		strategy = "ours"
	case ConflictUseRemote:
		strategy = "theirs"
	}
	_, mergeErr := runGit(ctx, dir, "",
		"-c", "user.name=Tutortop",
		"-c", "user.email=tutortop@localhost",
		"merge", "--no-commit", "--no-ff", "--allow-unrelated-histories", "-X", strategy, remoteRef,
	)
	if err := resolveUnmergedPaths(ctx, dir, choice); err != nil {
		_, _ = runGit(ctx, dir, "", "merge", "--abort") // restore clean tree on failure
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD")); errors.Is(err, os.ErrNotExist) {
		return mergeErr // nothing to commit (already up to date, or merge failed before starting)
	}
	_, err := runGit(ctx, dir, "",
		"-c", "user.name=Tutortop",
		"-c", "user.email=tutortop@localhost",
		"commit", "--no-edit", "--allow-empty",
	)
	if err != nil {
		_, _ = runGit(ctx, dir, "", "merge", "--abort") // restore clean tree on failure
	}
	return err
}

func resolveUnmergedPaths(ctx context.Context, dir string, choice ConflictChoice) error {
	out, err := runGit(ctx, dir, "", "status", "--porcelain", "-z")
	if err != nil {
		return err
	}
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		xy := entry[:2]
		path := entry[3:]
		// Renames/copies in porcelain -z carry a second NUL-terminated source path.
		if xy[0] == 'R' || xy[0] == 'C' {
			i++
		}
		if !isUnmergedStatus(xy) {
			continue
		}
		if err := resolveOneConflict(ctx, dir, xy, path, choice); err != nil {
			return err
		}
	}
	return nil
}

func isUnmergedStatus(xy string) bool {
	switch xy {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	}
	return false
}

func resolveOneConflict(ctx context.Context, dir, xy, path string, choice ConflictChoice) error {
	switch choice {
	case ConflictKeepLocal:
		if xy == "DU" || xy == "DD" || xy == "UA" {
			_, err := runGit(ctx, dir, "", "rm", "-f", "--", path)
			return err
		}
		if _, err := runGit(ctx, dir, "", "checkout", "--ours", "--", path); err != nil {
			return err
		}
		_, err := runGit(ctx, dir, "", "add", "--", path)
		return err
	case ConflictUseRemote:
		if xy == "UD" || xy == "DD" || xy == "AU" {
			_, err := runGit(ctx, dir, "", "rm", "-f", "--", path)
			return err
		}
		if _, err := runGit(ctx, dir, "", "checkout", "--theirs", "--", path); err != nil {
			return err
		}
		_, err := runGit(ctx, dir, "", "add", "--", path)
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

// runGit runs git while preserving system/global TLS and proxy config (needed
// for Git for Windows schannel/CA bundles and corporate proxies), overriding
// only hazardous settings via GIT_CONFIG_COUNT.
func runGit(ctx context.Context, dir, token string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	subproc.HideWindow(cmd)
	cmd.Dir = dir
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "GCM_")
	})
	cfg := [][2]string{
		{"commit.gpgsign", "false"},
		{"core.hooksPath", ""},
	}
	if token != "" {
		creds := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		cfg = append(cfg,
			[2]string{"credential.helper", ""},
			[2]string{"http.https://github.com/.extraheader", ""},
			[2]string{"http.https://github.com/.extraheader", "AUTHORIZATION: basic " + creds},
		)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(cfg)),
	)
	for i, kv := range cfg {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]),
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
