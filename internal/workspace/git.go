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
	"time"

	"github.com/LukasKH/tutortop/internal/subproc"
)

// mergeAbortTimeout bounds merge cleanup, which runs even after the sync's
// own context is cancelled.
const mergeAbortTimeout = 5 * time.Second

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

// ErrConflict means both computers changed the same files; the learner
// chooses which version to keep (ResolveConflict).
var ErrConflict = errors.New("sync conflict")

// SyncResult describes what SyncRemote did on a linked workspace.
type SyncResult struct {
	Pulled    bool     // true when remote commits were merged into the working tree
	Skipped   bool     // true when canMutate returned false right before mutating files
	Conflicts []string // conflicting paths when ErrConflict is returned
}

// Credentials sign git in to the host a workspace syncs with: git sends Token
// only to URLs under Host, such as "https://github.com/", and without a Host
// it sends none.
type Credentials struct {
	Host  string
	Token string
}

// GitAvailable reports whether git is installed on PATH.
func GitAvailable() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// CheckGit returns an error saying git isn't installed, or nil if it is.
func CheckGit() error {
	if !GitAvailable() {
		return errors.New("git is not installed")
	}
	return nil
}

// Clone clones remoteURL into a hidden temporary directory under Root, validates
// that it is a Tutortop workspace, and atomically renames it into <Root>/<wsID>
// under the workspace mutex so partial clones never appear in List() or race
// Store.Create.
func (s *Store) Clone(ctx context.Context, remoteURL, wsID string, creds Credentials) (*Workspace, error) {
	if !ValidName(wsID) {
		return nil, fmt.Errorf("invalid workspace id %q", wsID)
	}
	if err := CheckGit(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.Root, 0o755); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp(s.Root, ".clone-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }() // no-op after successful rename

	if _, err := runGitAs(ctx, s.Root, creds, "clone", remoteURL, tmpDir); err != nil {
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

// OriginURL returns the workspace's resolved git origin fetch URL (after
// insteadOf rewrites), or "" if not linked.
func (w *Workspace) OriginURL(ctx context.Context) string {
	urls := w.OriginFetchURLs(ctx)
	if len(urls) == 0 {
		return ""
	}
	return urls[0]
}

// OriginFetchURLs returns every resolved URL a fetch from origin reads from,
// including insteadOf rewrites.
func (w *Workspace) OriginFetchURLs(ctx context.Context) []string {
	return w.gitRemoteURLs(ctx, "remote", "get-url", "--all", "origin")
}

// OriginPushURLs returns every resolved URL a push to origin sends to,
// including pushurl, insteadOf, and pushInsteadOf rewrites.
func (w *Workspace) OriginPushURLs(ctx context.Context) []string {
	return w.gitRemoteURLs(ctx, "remote", "get-url", "--push", "--all", "origin")
}

// SetOrigin initializes git if needed, ensures sync files, and sets origin to
// remoteURL under w.mu. An existing origin loses any separate push URL and
// extra URLs, so origin fetches from and pushes to remoteURL alone.
func (w *Workspace) SetOrigin(ctx context.Context, remoteURL string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := os.Stat(filepath.Join(w.Dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if _, err := runGit(ctx, w.Dir, "init", "-q"); err != nil {
			return err
		}
	}
	if err := w.ensureSyncFilesLocked(); err != nil {
		return err
	}
	if len(w.gitConfigAll(ctx, "remote.origin.url")) == 0 {
		_, err := runGit(ctx, w.Dir, "remote", "add", "origin", remoteURL)
		return err
	}
	if len(w.gitConfigAll(ctx, "remote.origin.pushurl")) > 0 {
		if _, err := runGit(ctx, w.Dir, "config", "--local", "--unset-all", "remote.origin.pushurl"); err != nil {
			return err
		}
	}
	_, err := runGit(ctx, w.Dir, "config", "--local", "--replace-all", "remote.origin.url", remoteURL)
	return err
}

// RemoveOrigin removes the local git origin remote under w.mu.
func (w *Workspace) RemoveOrigin(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.gitConfigAll(ctx, "remote.origin.url")) == 0 {
		return nil
	}
	_, err := runGit(ctx, w.Dir, "remote", "remove", "origin")
	return err
}

// SyncRemote commits dirty files, fetches origin, reconciles branches, and
// pushes. syncMu serializes concurrent syncs on the same workspace while w.mu
// is held only for local commits and merges—never during network fetch or
// push—so autosave and test runs stay responsive on slow networks.
func (w *Workspace) SyncRemote(ctx context.Context, creds Credentials, canMutate func() bool) (SyncResult, error) {
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()

	branch, err := w.prepareAndFetch(ctx, creds)
	if err != nil {
		return SyncResult{}, err
	}
	res, remoteRef, needPush, err := w.reconcileAfterFetch(ctx, branch, canMutate)
	if err != nil || !needPush {
		return res, err
	}
	// Keep res.Pulled=true even if the subsequent push fails so callers refresh
	// the UI for the merged commits already on disk.
	return res, gitPush(ctx, w.Dir, branch, remoteRef, creds)
}

// PushOnly commits dirty work and pushes it to origin without fetching. Used
// during app shutdown so quit never merges or downloads new data: if origin
// moved on since the last sync, git rejects the push and the work waits for
// the next sync.
func (w *Workspace) PushOnly(ctx context.Context, creds Credentials) error {
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()

	branch, err := w.prepareLocal(ctx)
	if err != nil {
		return err
	}
	remoteRef := gitRemoteBranch(ctx, w.Dir, branch)
	if remoteRef != "" {
		ahead, _, err := gitAheadBehind(ctx, w.Dir, remoteRef)
		if err != nil || ahead == 0 {
			return err
		}
	}
	return gitPush(ctx, w.Dir, branch, remoteRef, creds)
}

// ResolveConflict resolves a diverged workspace while preserving non-conflicting
// changes and merge=union progress from both machines, then pushes. Like
// SyncRemote, it skips the merge when canMutate returns false after fetching.
func (w *Workspace) ResolveConflict(ctx context.Context, creds Credentials, choice ConflictChoice, canMutate func() bool) (SyncResult, error) {
	if !choice.Valid() {
		return SyncResult{}, fmt.Errorf("unknown conflict choice %q", choice)
	}
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()

	branch, err := w.prepareAndFetch(ctx, creds)
	if err != nil {
		return SyncResult{}, err
	}
	w.mu.Lock()
	res, remoteRef, mergeErr := w.resolveMergeLocked(ctx, branch, choice, canMutate)
	w.mu.Unlock()
	if mergeErr != nil || res.Skipped {
		return res, mergeErr
	}
	return res, gitPush(ctx, w.Dir, branch, remoteRef, creds)
}

func (w *Workspace) prepareAndFetch(ctx context.Context, creds Credentials) (string, error) {
	branch, err := w.prepareLocal(ctx)
	if err != nil {
		return "", err
	}
	if _, err := runGitAs(ctx, w.Dir, creds, "fetch", "origin", "--prune"); err != nil {
		return "", err
	}
	return branch, nil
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
	if err := w.commitSilent(ctx, "Sync workspace progress"); err != nil {
		return fmt.Errorf("committing local workspace changes before syncing: %w", err)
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
		if _, err := runGit(ctx, w.Dir, "merge", "--ff-only", remoteRef); err != nil {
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

func (w *Workspace) resolveMergeLocked(ctx context.Context, branch string, choice ConflictChoice, canMutate func() bool) (SyncResult, string, error) {
	if err := checkGitState(w.Dir); err != nil {
		return SyncResult{}, "", err
	}
	if err := w.commitIfDirtyLocked(ctx); err != nil {
		return SyncResult{}, "", err
	}
	remoteRef := gitRemoteBranch(ctx, w.Dir, branch)
	if remoteRef == "" {
		return SyncResult{}, "", nil
	}
	if canMutate != nil && !canMutate() {
		return SyncResult{Skipped: true}, remoteRef, nil
	}
	if err := gitResolveMerge(ctx, w.Dir, remoteRef, choice); err != nil {
		return SyncResult{}, remoteRef, err
	}
	return SyncResult{Pulled: true}, remoteRef, nil
}

func (w *Workspace) git(args ...string) {
	_, _ = runGit(context.Background(), w.Dir, args...) // git is a convenience; the app works without it
}

// gitRemoteURLs runs a git command returning one URL per line in the
// workspace's own repository. Without a .git folder it returns nil rather than
// letting git find a parent repository.
func (w *Workspace) gitRemoteURLs(ctx context.Context, args ...string) []string {
	if _, err := os.Stat(filepath.Join(w.Dir, ".git")); err != nil {
		return nil
	}
	out, err := runGit(ctx, w.Dir, args...)
	if err != nil {
		return nil
	}
	var values []string
	for line := range strings.Lines(out) {
		if v := strings.TrimSpace(line); v != "" {
			values = append(values, v)
		}
	}
	return values
}

// gitConfigAll reads every value of key from the workspace's own repository.
func (w *Workspace) gitConfigAll(ctx context.Context, key string) []string {
	return w.gitRemoteURLs(ctx, "config", "--local", "--get-all", key)
}

func checkGitState(dir string) error {
	gitDir := filepath.Join(dir, ".git")
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD"} {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return errors.New("a manual git merge, rebase, or cherry-pick is in progress in this workspace")
		}
	}
	return nil
}

func gitCurrentBranch(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, "symbolic-ref", "--short", "HEAD")
	if err == nil {
		if branch := strings.TrimSpace(out); branch != "" {
			return branch, nil
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	detached := errors.New("workspace is on a detached HEAD; check out a branch before syncing")
	if _, headErr := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); headErr == nil {
		return "", detached
	}
	if err != nil {
		return "", err
	}
	return "", detached
}

func gitIsDirty(ctx context.Context, dir string) (bool, error) {
	out, err := runGit(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func gitRemoteBranch(ctx context.Context, dir, localBranch string) string {
	candidate := "refs/remotes/origin/" + localBranch
	if _, err := runGit(ctx, dir, "show-ref", "--verify", "--quiet", candidate); err == nil {
		return "origin/" + localBranch
	}
	if out, err := runGit(ctx, dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if ref := strings.TrimSpace(out); ref != "" {
			return ref
		}
	}
	for _, fallback := range []string{"main", "master"} {
		ref := "refs/remotes/origin/" + fallback
		if _, err := runGit(ctx, dir, "show-ref", "--verify", "--quiet", ref); err == nil {
			return "origin/" + fallback
		}
	}
	return ""
}

func gitHasCommonAncestor(ctx context.Context, dir, remoteRef string) bool {
	_, err := runGit(ctx, dir, "merge-base", "HEAD", remoteRef)
	return err == nil
}

func gitDiffFiles(ctx context.Context, dir, remoteRef string) []string {
	out, err := runGit(ctx, dir, "diff", "--name-only", "HEAD", remoteRef)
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
	out, err := runGit(ctx, dir, "rev-list", "--left-right", "--count", "HEAD..."+remoteRef)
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
	_, err := runGit(ctx, dir, "merge", "--no-edit", remoteRef)
	if err == nil {
		return nil, nil
	}
	filesOut, diffErr := runGit(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	var conflicts []string
	if diffErr == nil {
		for line := range strings.Lines(filesOut) {
			if f := strings.TrimSpace(line); f != "" {
				conflicts = append(conflicts, f)
			}
		}
	}
	if abortErr := gitAbortMerge(ctx, dir); abortErr != nil {
		return nil, errors.Join(err, abortErr)
	}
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
	_, mergeErr := runGit(ctx, dir, "merge", "--no-commit", "--no-ff", "--allow-unrelated-histories", "-X", strategy, remoteRef)
	if err := resolveUnmergedPaths(ctx, dir, choice); err != nil {
		return errors.Join(err, gitAbortMerge(ctx, dir))
	}
	if !mergeInProgress(dir) {
		return mergeErr // nothing to commit (already up to date, or merge failed before starting)
	}
	if _, err := runGit(ctx, dir, "commit", "--no-edit", "--allow-empty"); err != nil {
		return errors.Join(err, gitAbortMerge(ctx, dir))
	}
	return nil
}

// gitAbortMerge restores a clean working tree after a failed merge. It runs on
// its own short timeout because a cancelled sync (shutdown or timeout) must
// still remove conflict markers and MERGE_HEAD, or every later sync fails
// because a merge is in progress (checkGitState).
func gitAbortMerge(ctx context.Context, dir string) error {
	if !mergeInProgress(dir) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeAbortTimeout)
	defer cancel()
	_, err := runGit(ctx, dir, "merge", "--abort")
	return err
}

func mergeInProgress(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD"))
	return err == nil
}

func resolveUnmergedPaths(ctx context.Context, dir string, choice ConflictChoice) error {
	out, err := runGit(ctx, dir, "status", "--porcelain", "-z")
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
	var deleteOn []string
	var checkoutFlag string
	switch choice {
	case ConflictKeepLocal:
		deleteOn = []string{"DU", "DD", "UA"}
		checkoutFlag = "--ours"
	case ConflictUseRemote:
		deleteOn = []string{"UD", "DD", "AU"}
		checkoutFlag = "--theirs"
	}
	if checkoutFlag == "" {
		return fmt.Errorf("unknown conflict choice %q", choice)
	}
	if slices.Contains(deleteOn, xy) {
		_, err := runGit(ctx, dir, "rm", "-f", "--", path)
		return err
	}
	if _, err := runGit(ctx, dir, "checkout", checkoutFlag, "--", path); err != nil {
		return err
	}
	_, err := runGit(ctx, dir, "add", "--", path)
	return err
}

func gitPush(ctx context.Context, dir, localBranch, remoteRef string, creds Credentials) error {
	refspec := localBranch
	if remoteBranch, ok := strings.CutPrefix(remoteRef, "origin/"); ok && remoteBranch != "" {
		refspec = localBranch + ":" + remoteBranch
	}
	_, err := runGitAs(ctx, dir, creds, "push", "-u", "origin", refspec)
	return err
}

// runGit runs git without signing in anywhere.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitAs(ctx, dir, Credentials{}, args...)
}

// runGitAs runs git signed in with creds, while preserving system/global TLS
// and proxy config (needed for Git for Windows schannel/CA bundles and
// corporate proxies), overriding only hazardous settings via
// GIT_CONFIG_COUNT.
func runGitAs(ctx context.Context, dir string, creds Credentials, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	subproc.HideWindow(cmd)
	cmd.Dir = dir
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "GCM_")
	})
	cfg := [][2]string{
		{"user.name", "Tutortop"},
		{"user.email", "tutortop@localhost"},
		{"commit.gpgsign", "false"},
		{"core.hooksPath", ""},
	}
	if creds.Host != "" && creds.Token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + creds.Token))
		header := "http." + creds.Host + ".extraheader"
		cfg = append(cfg,
			[2]string{"credential.helper", ""},
			[2]string{header, ""},
			[2]string{header, "AUTHORIZATION: basic " + basic},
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
