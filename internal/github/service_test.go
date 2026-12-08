package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
)

type fakeBrowser struct {
	mu   sync.Mutex
	urls []string
}

func (b *fakeBrowser) OpenURL(u string) error {
	b.mu.Lock()
	b.urls = append(b.urls, u)
	b.mu.Unlock()
	return nil
}

type fakeBusy struct {
	mu   sync.Mutex
	busy map[string]bool
	// idleChecks reports a workspace idle this many more times, then busy: an
	// agent starting while a sync fetches.
	idleChecks map[string]int
}

func (b *fakeBusy) IsBusy(wsID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n, ok := b.idleChecks[wsID]; ok {
		b.idleChecks[wsID] = n - 1
		return n <= 0
	}
	return b.busy[wsID]
}

func (b *fakeBusy) startAfterChecks(wsID string, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.idleChecks[wsID] = n
}

func (b *fakeBusy) finish(wsID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.idleChecks, wsID)
	delete(b.busy, wsID)
}

// signOutAfterUser signs out the moment GitHub answers /user: the window in
// which FinishSignIn has read the account but not yet saved the token.
type signOutAfterUser struct {
	svc *Service
}

func (rt signOutAfterUser) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || req.URL.Path != "/user" {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close() // read only
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if err := rt.svc.SignOut(); err != nil {
		return nil, err
	}
	return resp, nil
}

// fakeGitHub serves GitHub's OAuth Device Flow and REST repo API backed by real
// bare git repositories on disk so push/pull/merge/clone run against real git.
// Repositories have real https://github.com/<owner>/<name>.git clone URLs; a
// test-only git config rewrites them to <remotesDir>/<owner>/<name>.git.
type fakeGitHub struct {
	t          *testing.T
	srv        *httptest.Server
	remotesDir string
	user       string
	validToken string

	mu    sync.Mutex
	polls int
	repos map[string]ghRepo
	// shared holds other accounts' repositories the token can read, by full
	// name, like repositories the user collaborates on.
	shared map[string]ghRepo
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	fg := &fakeGitHub{
		t:          t,
		remotesDir: t.TempDir(),
		user:       "octocat",
		validToken: "gho_test_token_123",
		repos:      map[string]ghRepo{},
		shared:     map[string]ghRepo{},
	}
	// Isolate git's global config so a developer's ~/.gitconfig (e.g. insteadOf
	// rules) never interferes with tests.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	fg.srv = httptest.NewServer(http.HandlerFunc(fg.handle))
	t.Cleanup(fg.srv.Close)
	return fg
}

// initBare creates the bare repository under remotesDir and returns its URL
// under remoteBase.
func (f *fakeGitHub) initBare(owner, name string) (string, error) {
	bareDir := f.bareDir(owner, name)
	if out, err := exec.Command("git", "init", "--bare", "-q", bareDir).CombinedOutput(); err != nil {
		return "", errors.New(string(out))
	}
	return filepath.ToSlash(bareDir), nil
}

func (f *fakeGitHub) remoteBase() string {
	return filepath.ToSlash(f.remotesDir) + "/"
}

func (f *fakeGitHub) bareDir(owner, name string) string {
	return filepath.Join(f.remotesDir, owner, name+".git")
}

// refs lists the bare repository's branches and their commits.
func (f *fakeGitHub) refs(t *testing.T, owner, name string) string {
	t.Helper()
	return bareRefs(t, f.bareDir(owner, name))
}

func bareRefs(t *testing.T, bareDir string) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", bareDir, "for-each-ref").CombinedOutput()
	if err != nil {
		t.Fatalf("git for-each-ref: %s (%v)", out, err)
	}
	return string(out)
}

func (f *fakeGitHub) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/login/device/code":
		writeJSON(w, http.StatusOK, map[string]any{
			"device_code":      "dev-code-1",
			"user_code":        "ABCD-1234",
			"verification_uri": f.srv.URL + "/login/device",
			"expires_in":       600,
			"interval":         1,
		})
	case r.Method == http.MethodPost && r.URL.Path == "/login/oauth/access_token":
		f.handleAccessToken(w)
	case !f.authorized(r):
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
	case r.Method == http.MethodGet && r.URL.Path == "/user":
		writeJSON(w, http.StatusOK, map[string]any{"login": f.user})
	case r.Method == http.MethodPost && r.URL.Path == "/user/repos":
		f.handleCreateRepo(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/user/repos":
		f.handleListRepos(w)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/topics"):
		f.handlePutTopics(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"):
		f.handleGetRepo(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.Method + " " + r.URL.Path})
	}
}

func (f *fakeGitHub) handleAccessToken(w http.ResponseWriter) {
	f.mu.Lock()
	f.polls++
	n := f.polls
	f.mu.Unlock()
	if n == 1 {
		writeJSON(w, http.StatusOK, map[string]any{"error": "authorization_pending"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": f.validToken, "token_type": "bearer"})
}

func (f *fakeGitHub) handleCreateRepo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Private     bool   `json:"private"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.repos[body.Name]; exists {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "name already exists"})
		return
	}
	cloneURL, err := f.initBare(f.user, body.Name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
		return
	}
	repo := ghRepo{
		Name:        body.Name,
		FullName:    f.user + "/" + body.Name,
		Description: body.Description,
		Private:     body.Private,
		CloneURL:    cloneURL,
		HTMLURL:     "https://github.com/" + f.user + "/" + body.Name,
		UpdatedAt:   time.Now().UTC(),
	}
	f.repos[body.Name] = repo
	writeJSON(w, http.StatusCreated, repo)
}

func (f *fakeGitHub) handleListRepos(w http.ResponseWriter) {
	f.mu.Lock()
	list := make([]ghRepo, 0, len(f.repos))
	for _, repo := range f.repos {
		list = append(list, repo)
	}
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, list)
}

func (f *fakeGitHub) handlePutTopics(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if len(parts) != 3 {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
		return
	}
	var body struct {
		Names []string `json:"names"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	repo, ok := f.repos[parts[1]]
	if ok {
		repo.Topics = body.Names
		f.repos[parts[1]] = repo
	}
	f.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"names": repo.Topics})
}

func (f *fakeGitHub) handleGetRepo(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if len(parts) != 2 {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
		return
	}
	f.mu.Lock()
	repo, ok := f.repos[parts[1]]
	if parts[0] != f.user {
		repo, ok = f.shared[parts[0]+"/"+parts[1]]
	}
	f.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, repo)
}

func (f *fakeGitHub) authorized(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Bearer "+f.validToken
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newTestDevice(t *testing.T, fg *fakeGitHub, mode settings.SyncMode) (*Service, *workspace.Store, *settings.Store, *fakeBrowser, *fakeBusy) {
	t.Helper()
	wsStore := &workspace.Store{Root: t.TempDir()}
	cfgDir := t.TempDir()
	setStore := settings.NewStore(filepath.Join(cfgDir, "settings.yaml"))
	if err := setStore.Save(settings.Prefs{Provider: "claude", SyncMode: mode}); err != nil {
		t.Fatal(err)
	}
	browser := &fakeBrowser{}
	busy := &fakeBusy{busy: map[string]bool{}, idleChecks: map[string]int{}}
	svc := NewService(NewSyncer(wsStore, setStore, cfgDir, browser, busy))
	svc.sync.api.webBase = fg.srv.URL
	svc.sync.api.apiBase = fg.srv.URL
	svc.sync.api.remoteBase = fg.remoteBase()
	svc.sync.api.clientIDValue = "test-client-id"
	// Keep background debounce timers long by default so tests that drive sync
	// explicitly don't race background timers; scheduler tests shorten them.
	svc.sync.sched.milestoneDelay = time.Hour
	svc.sync.sched.inactivityDelay = time.Hour
	svc.sync.sched.idlePullEvery = time.Hour
	svc.sync.sched.shutdownTimeout = 10 * time.Second
	wsStore.OnChange(func(wsID string, kind workspace.ChangeKind) {
		svc.sync.HandleWorkspaceChange(wsID, kind)
	})
	t.Cleanup(func() { _ = svc.ServiceShutdown() })
	return svc, wsStore, setStore, browser, busy
}

func newSignedInDevice(t *testing.T, fg *fakeGitHub, mode settings.SyncMode) (*Service, *workspace.Store, *settings.Store, *fakeBrowser, *fakeBusy) {
	t.Helper()
	svc, wsStore, setStore, browser, busy := newTestDevice(t, fg, mode)
	if err := svc.sync.auth.tokens.save(tokenRecord{Token: fg.validToken, User: fg.user}); err != nil {
		t.Fatal(err)
	}
	return svc, wsStore, setStore, browser, busy
}

func TestDeviceFlowSignInAndOut(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, _, setStore, browser, _ := newTestDevice(t, fg, settings.SyncOff)
	ctx := context.Background()

	acct, err := svc.Account()
	if err != nil {
		t.Fatal(err)
	}
	if !acct.Configured || !acct.GitInstalled || acct.User != "" {
		t.Fatalf("initial Account = %+v, want configured+git+signed out", acct)
	}

	code, err := svc.SignIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if code.UserCode != "ABCD-1234" {
		t.Fatalf("UserCode = %q, want ABCD-1234", code.UserCode)
	}

	acct, err = svc.FinishSignIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != fg.user {
		t.Errorf("User = %q, want %q", acct.User, fg.user)
	}
	if acct.Mode != settings.SyncSelected || setStore.Load().SyncMode != settings.SyncSelected {
		t.Errorf("Mode after sign-in = %q, want SyncSelected", acct.Mode)
	}
	if len(browser.urls) != 1 {
		t.Errorf("browser opened %v, want 1 verification URL", browser.urls)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(svc.sync.auth.tokens.path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("github.json perms = %o, want 0600", perm)
		}
	}

	if err := svc.SignOut(); err != nil {
		t.Fatal(err)
	}
	acct, err = svc.Account()
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != "" || acct.Mode != settings.SyncOff {
		t.Errorf("Account after SignOut = %+v, want signed out + SyncOff", acct)
	}
}

func TestSignOutDuringFinishSignInStaysSignedOut(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, _, setStore, _, _ := newTestDevice(t, fg, settings.SyncOff)
	svc.sync.api.http = &http.Client{Transport: signOutAfterUser{svc: svc}}
	ctx := context.Background()

	if _, err := svc.SignIn(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishSignIn(ctx); err == nil {
		t.Error("FinishSignIn succeeded although SignOut ran before it saved the token")
	}
	acct, err := svc.Account()
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != "" || setStore.Load().SyncMode != settings.SyncOff {
		t.Errorf("after SignOut during FinishSignIn: Account = %+v, mode %q; want signed out + SyncOff", acct, setStore.Load().SyncMode)
	}
}

func TestMultiDeviceSyncAndUnionMerge(t *testing.T) {
	fg := newFakeGitHub(t)
	svcA, storeA, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	svcB, storeB, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	ctx := context.Background()

	wA, err := storeA.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	st, err := svcA.LinkWorkspace(ctx, wA.ID)
	if err != nil {
		t.Fatalf("LinkWorkspace: %v", err)
	}
	if st.State != events.StateSynced {
		t.Fatalf("State after LinkWorkspace = %q, want synced", st.State)
	}

	remotes, err := svcB.RemoteWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remotes) != 1 || remotes[0].WorkspaceID != wA.ID {
		t.Fatalf("RemoteWorkspaces = %+v, want [%s]", remotes, wA.ID)
	}
	wsID, err := svcB.DownloadWorkspace(ctx, remotes[0].Repo)
	if err != nil {
		t.Fatalf("DownloadWorkspace: %v", err)
	}
	if wsID != wA.ID {
		t.Fatalf("downloaded wsID = %q, want %q", wsID, wA.ID)
	}
	wB, err := storeB.Open(wsID)
	if err != nil {
		t.Fatalf("open downloaded workspace: %v", err)
	}

	if err := wA.RecordAttempt(workspace.Attempt{TaskID: "0001-a", Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	wA.Commit("PC A attempt")

	if err := wB.RecordAttempt(workspace.Attempt{TaskID: "0002-b", Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	wB.Commit("PC B attempt")

	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatalf("PC A sync: %v", err)
	}
	if stB, err := svcB.SyncWorkspace(ctx, wB.ID); err != nil || stB.State != events.StateSynced {
		t.Fatalf("PC B union merge sync = %+v, %v; want clean synced", stB, err)
	}
	if stA, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil || stA.State != events.StateSynced {
		t.Fatalf("PC A pull = %+v, %v; want synced", stA, err)
	}

	for name, w := range map[string]*workspace.Workspace{"PC A": wA, "PC B": wB} {
		attempts, err := w.Attempts()
		if err != nil {
			t.Fatalf("%s Attempts: %v", name, err)
		}
		if len(attempts) != 2 {
			t.Errorf("%s has %d attempts (%+v), want both merged attempts", name, len(attempts), attempts)
		}
	}
}

func TestConflictDetectionAndResolution(t *testing.T) {
	fg := newFakeGitHub(t)
	svcA, storeA, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	svcB, storeB, _, _, busyB := newSignedInDevice(t, fg, settings.SyncSelected)
	ctx := context.Background()

	wA, err := storeA.Create("Learn Rust", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcA.LinkWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	remotes, err := svcB.RemoteWorkspaces(ctx)
	if err != nil || len(remotes) != 1 {
		t.Fatalf("RemoteWorkspaces = %+v, %v", remotes, err)
	}
	if _, err := svcB.DownloadWorkspace(ctx, remotes[0].Repo); err != nil {
		t.Fatal(err)
	}
	wB, err := storeB.Open(wA.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Both machines make conflicting edits to NOTES.md AND independent non-conflicting
	// work (PC A writes MISSION.md and records attempt 0001-a; PC B records attempt 0002-b).
	if _, err := wA.SaveMission("mission from A"); err != nil {
		t.Fatal(err)
	}
	if err := wA.RecordAttempt(workspace.Attempt{TaskID: "0001-a", Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	if _, err := wA.SaveNotes("notes from A"); err != nil {
		t.Fatal(err)
	}
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	if err := wB.RecordAttempt(workspace.Attempt{TaskID: "0002-b", Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	if _, err := wB.SaveNotes("notes from B"); err != nil {
		t.Fatal(err)
	}

	requireBusyMidFetchDefers(t, svcB, busyB, wB, events.StateSynced, func() error {
		_, err := svcB.SyncWorkspace(ctx, wB.ID)
		return err
	})

	st, err := svcB.SyncWorkspace(ctx, wB.ID)
	if !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("SyncWorkspace err = %v, want ErrConflict", err)
	}
	if st.State != events.StateConflict {
		t.Fatalf("State = %q, want conflict", st.State)
	}
	if len(st.Conflicts) == 0 || st.Conflicts[0] != "NOTES.md" {
		t.Errorf("Conflicts = %v, want [NOTES.md]", st.Conflicts)
	}
	if got := wB.ReadDoc("NOTES.md"); strings.Contains(got, "<<<<<<<") {
		t.Errorf("NOTES.md contains conflict markers: %q", got)
	}

	requireBusyMidFetchDefers(t, svcB, busyB, wB, events.StateConflict, func() error {
		_, err := svcB.ResolveConflict(ctx, wB.ID, workspace.ConflictKeepLocal)
		return err
	})

	st, err = svcB.ResolveConflict(ctx, wB.ID, workspace.ConflictKeepLocal)
	if err != nil || st.State != events.StateSynced {
		t.Fatalf("ResolveConflict(keep local) = %+v, %v", st, err)
	}
	// Non-conflicting MISSION.md and union-merged attempts from PC A must survive!
	if got := strings.TrimSpace(wB.ReadDoc("MISSION.md")); got != "mission from A" {
		t.Errorf("PC B MISSION.md = %q after KeepLocal, want non-conflicting file preserved", got)
	}
	if attempts, err := wB.Attempts(); err != nil || len(attempts) != 2 {
		t.Errorf("PC B attempts = %+v, %v; want both machines' progress preserved", attempts, err)
	}
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	if got := wA.ReadDoc("NOTES.md"); strings.TrimSpace(got) != "notes from B" {
		t.Errorf("PC A NOTES.md = %q, want notes from B", got)
	}

	// Delete/modify conflict: PC A deletes NOTES.md while PC B edits it, then
	// PC B resolves with ConflictUseRemote (must accept the deletion cleanly).
	if err := os.Remove(filepath.Join(wA.Dir, "NOTES.md")); err != nil {
		t.Fatal(err)
	}
	wA.Commit("Delete notes on A")
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := wB.SaveNotes("edited on B after A deleted"); err != nil {
		t.Fatal(err)
	}
	if _, err := svcB.SyncWorkspace(ctx, wB.ID); !errors.Is(err, workspace.ErrConflict) {
		t.Fatalf("delete/modify conflict err = %v, want ErrConflict", err)
	}
	if _, err := svcB.ResolveConflict(ctx, wB.ID, workspace.ConflictUseRemote); err != nil {
		t.Fatalf("ResolveConflict(use remote) on delete/modify: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wB.Dir, "NOTES.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("NOTES.md still exists on PC B after taking remote deletion: %v", err)
	}
}

func TestSyncAllAutoLinksAutoClonesAndRespectsLocalDelete(t *testing.T) {
	fg := newFakeGitHub(t)
	svcA, storeA, _, _, _ := newSignedInDevice(t, fg, settings.SyncAll)
	svcB, storeB, _, _, _ := newSignedInDevice(t, fg, settings.SyncAll)
	ctx := context.Background()

	wA, err := storeA.Create("Learn SQL", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := svcA.SyncAll(ctx); err != nil {
		t.Fatalf("PC A SyncAll: %v", err)
	}
	if st := svcA.WorkspaceStatus(wA.ID); st.State != events.StateSynced {
		t.Fatalf("PC A status after SyncAll = %+v, want synced", st)
	}

	if err := svcB.SyncAll(ctx); err != nil {
		t.Fatalf("PC B SyncAll: %v", err)
	}
	listB, err := storeB.List()
	if err != nil || len(listB) != 1 || listB[0].ID != wA.ID {
		t.Fatalf("PC B workspaces = %+v, %v; want auto-cloned [%s]", listB, err, wA.ID)
	}

	// Deleting the workspace locally on PC B must NOT resurrect on the next SyncAll,
	// yet remains available under RemoteWorkspaces for explicit re-download.
	if err := storeB.Delete(wA.ID); err != nil {
		t.Fatal(err)
	}
	if err := svcB.SyncAll(ctx); err != nil {
		t.Fatalf("PC B SyncAll after delete: %v", err)
	}
	if listB, err := storeB.List(); err != nil || len(listB) != 0 {
		t.Fatalf("deleted workspace resurrected on SyncAll: %+v, %v", listB, err)
	}
	remotes, err := svcB.RemoteWorkspaces(ctx)
	if err != nil || len(remotes) != 1 {
		t.Fatalf("RemoteWorkspaces after local delete = %+v, %v; want 1", remotes, err)
	}
	if _, err := svcB.DownloadWorkspace(ctx, remotes[0].Repo); err != nil {
		t.Fatalf("explicit re-download failed: %v", err)
	}
}

func TestBusyWorkspaceDeferredUntilIdle(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, store, _, _, busy := newSignedInDevice(t, fg, settings.SyncAll)
	svc.sync.sched.milestoneDelay = 20 * time.Millisecond
	ctx := context.Background()

	w, err := store.Create("Learn Zig", "claude")
	if err != nil {
		t.Fatal(err)
	}
	busy.mu.Lock()
	busy.busy[w.ID] = true
	busy.mu.Unlock()

	if err := svc.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}
	if st := svc.WorkspaceStatus(w.ID); st.State != events.StateLocal {
		t.Fatalf("busy workspace state = %q, want local (skipped)", st.State)
	}

	// Clearing busy and notifying idle must trigger the deferred sync.
	busy.mu.Lock()
	busy.busy[w.ID] = false
	busy.mu.Unlock()
	svc.sync.NotifyIdle(w.ID)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if svc.WorkspaceStatus(w.ID).State == events.StateSynced {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("deferred sync did not complete after NotifyIdle: state = %q", svc.WorkspaceStatus(w.ID).State)
}

func TestPublicAndUntaggedReposRejected(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, store, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	ctx := context.Background()

	w, err := store.Create("Learn Haskell", "claude")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-create a PUBLIC tagged repo and a PRIVATE untagged repo on GitHub.
	fg.mu.Lock()
	fg.repos[repoPrefix+w.ID] = ghRepo{
		Name:     repoPrefix + w.ID,
		FullName: fg.user + "/" + repoPrefix + w.ID,
		Private:  false,
		Topics:   []string{workspaceTopic},
	}
	fg.repos[repoPrefix+"untagged"] = ghRepo{
		Name:     repoPrefix + "untagged",
		FullName: fg.user + "/" + repoPrefix + "untagged",
		Private:  true,
		Topics:   []string{},
	}
	fg.mu.Unlock()

	// Public repo must not be listed in RemoteWorkspaces, downloaded, or adopted.
	remotes, err := svc.RemoteWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remotes) != 0 {
		t.Errorf("RemoteWorkspaces included public or untagged repo: %+v", remotes)
	}
	if _, err := svc.DownloadWorkspace(ctx, fg.user+"/"+repoPrefix+w.ID); err == nil {
		t.Error("DownloadWorkspace accepted a public repository; want error")
	}
	if _, err := svc.DownloadWorkspace(ctx, fg.user+"/"+repoPrefix+"untagged"); err == nil {
		t.Error("DownloadWorkspace accepted an untagged repository; want error")
	}
	if _, err := svc.LinkWorkspace(ctx, w.ID); err == nil {
		t.Error("LinkWorkspace adopted an existing public repository; want error")
	}

	// Private untagged repo must also be refused when LinkWorkspace tries to adopt it.
	wUntagged, err := store.Create("Untagged", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.LinkWorkspace(ctx, wUntagged.ID); err == nil {
		t.Error("LinkWorkspace adopted an existing untagged repository; want error")
	}
}

// Sync, conflict resolution and the shutdown flush push only to a private
// repository tagged tutortop-workspace in the signed-in account.
func TestIneligibleOriginNeverReceivesPushes(t *testing.T) {
	cases := []struct {
		name  string
		setup originSetup
	}{
		{"linked repo made public", linkThenEdit(func(r *ghRepo) { r.Private = false })},
		{"linked repo lost its topic", linkThenEdit(func(r *ghRepo) { r.Topics = nil })},
		{"another account's repo", originInOtherAccount},
		{"non-GitHub remote", originOffGitHub},
		{"push URL elsewhere", pushURLElsewhere},
		{"insteadOf rewrite elsewhere", urlRewriteElsewhere("insteadOf")},
		{"pushInsteadOf rewrite elsewhere", urlRewriteElsewhere("pushInsteadOf")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeGitHub(t)
			svc, store, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
			ctx := context.Background()
			w, err := store.Create("Learn Go", "claude")
			if err != nil {
				t.Fatal(err)
			}
			bareDir := tc.setup(t, fg, svc, w)
			before := bareRefs(t, bareDir)

			if _, err := w.SaveNotes("private notes"); err != nil {
				t.Fatal(err)
			}
			if st, err := svc.SyncWorkspace(ctx, w.ID); err == nil || st.State != events.StateError {
				t.Errorf("SyncWorkspace = %+v, %v; want an error", st, err)
			}
			if _, err := svc.ResolveConflict(ctx, w.ID, workspace.ConflictKeepLocal); err == nil {
				t.Error("ResolveConflict succeeded; want an error")
			}
			if err := svc.ServiceShutdown(); err != nil {
				t.Fatal(err)
			}
			if after := bareRefs(t, bareDir); after != before {
				t.Errorf("%s received a push:\nbefore: %q\nafter:  %q", bareDir, before, after)
			}
		})
	}
}

// Linking replaces whatever origin a workspace had, including a separate push
// URL, so the first push goes only to the new private repository.
func TestLinkWorkspaceDropsStalePushURL(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, store, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	w, err := store.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	offGitHub := originOffGitHub(t, fg, svc, w)
	inbox, err := fg.initBare("mallory", "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", w.Dir, "config", "remote.origin.pushurl", inbox).CombinedOutput(); err != nil {
		t.Fatalf("git config pushurl: %s (%v)", out, err)
	}

	if _, err := svc.LinkWorkspace(context.Background(), w.ID); err != nil {
		t.Fatalf("LinkWorkspace: %v", err)
	}
	if refs := fg.refs(t, fg.user, repoPrefix+w.ID); refs == "" {
		t.Error("linked repository received no push")
	}
	for _, stale := range []string{offGitHub, fg.bareDir("mallory", "inbox")} {
		if refs := bareRefs(t, stale); refs != "" {
			t.Errorf("old remote %s received a push: %q", stale, refs)
		}
	}
}

// A git pushInsteadOf rewrite must also block the initial push during LinkWorkspace.
func TestLinkWorkspaceBlocksURLRewrite(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, store, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	w, err := store.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	hijackDir := filepath.Join(t.TempDir(), fg.user, repoPrefix+w.ID+".git")
	if out, err := exec.Command("git", "init", "--bare", "-q", hijackDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %s (%v)", out, err)
	}
	hijackBase := filepath.ToSlash(filepath.Dir(filepath.Dir(hijackDir))) + "/"
	if out, err := exec.Command("git", "-C", w.Dir, "config", "--local", "url."+hijackBase+".pushInsteadOf", fg.remoteBase()).CombinedOutput(); err != nil {
		t.Fatalf("git config pushInsteadOf: %s (%v)", out, err)
	}

	if st, err := svc.LinkWorkspace(context.Background(), w.ID); err == nil || st.State != events.StateError {
		t.Fatalf("LinkWorkspace under pushInsteadOf = %+v, %v; want error", st, err)
	}
	if refs := bareRefs(t, hijackDir); refs != "" {
		t.Errorf("hijacked remote received a push: %q", refs)
	}
}

func TestZeroLastSyncedAtOmittedFromJSON(t *testing.T) {
	stBytes, err := json.Marshal(WorkspaceStatus{WorkspaceID: "learn-go", State: events.StateSynced, Conflicts: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stBytes), "lastSyncedAt") {
		t.Errorf("zero WorkspaceStatus.LastSyncedAt should be omitted from JSON, got: %s", stBytes)
	}
	evBytes, err := json.Marshal(events.Sync{Workspace: "learn-go", State: events.StateSynced})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(evBytes), "lastSyncedAt") {
		t.Errorf("zero events.Sync.LastSyncedAt should be omitted from JSON, got: %s", evBytes)
	}
}

// newSchedulerService returns a service whose debounce timers never fire
// during a test, for inspecting scheduled deadlines.
func newSchedulerService(t *testing.T) *Service {
	t.Helper()
	wsStore := &workspace.Store{Root: t.TempDir()}
	cfgDir := t.TempDir()
	setStore := settings.NewStore(filepath.Join(cfgDir, "settings.yaml"))
	if err := setStore.Save(settings.Prefs{Provider: "claude", SyncMode: settings.SyncSelected}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(NewSyncer(wsStore, setStore, cfgDir, nil, nil))
	svc.sync.sched.milestoneDelay = 5 * time.Second
	svc.sync.sched.inactivityDelay = 5 * time.Minute
	t.Cleanup(svc.sync.sched.stop)
	return svc
}

func TestEditsResetInactivityDeadline(t *testing.T) {
	svc := newSchedulerService(t)

	svc.sync.HandleWorkspaceChange("learn-go", workspace.ChangeEdited)
	firstDue := svc.sync.sched.deadline("learn-go")
	time.Sleep(20 * time.Millisecond)
	svc.sync.HandleWorkspaceChange("learn-go", workspace.ChangeEdited)

	if againDue := svc.sync.sched.deadline("learn-go"); !againDue.After(firstDue) {
		t.Errorf("second edit left the inactivity deadline at %v, want it reset past %v", againDue, firstDue)
	}
}

func TestMilestoneDebounceNotStarvedByEdits(t *testing.T) {
	svc := newSchedulerService(t)

	svc.sync.HandleWorkspaceChange("learn-go", workspace.ChangeCommitted)
	milestoneDue := svc.sync.sched.deadline("learn-go")

	svc.sync.HandleWorkspaceChange("learn-go", workspace.ChangeEdited)
	afterEditDue := svc.sync.sched.deadline("learn-go")

	if !afterEditDue.Equal(milestoneDue) {
		t.Errorf("ChangeEdited pushed back milestone deadline from %v to %v", milestoneDue, afterEditDue)
	}
}

func TestServiceShutdownFlushesDirtyWorkWithoutCloning(t *testing.T) {
	fg := newFakeGitHub(t)
	svcA, storeA, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	svcB, storeB, _, _, _ := newSignedInDevice(t, fg, settings.SyncAll)
	ctx := context.Background()

	wA, err := storeA.Create("Learn C", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcA.LinkWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	// Write directly without committing to verify shutdown commits and pushes.
	if err := os.WriteFile(filepath.Join(wA.Dir, "NOTES.md"), []byte("flushed on shutdown\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svcA.ServiceShutdown(); err != nil {
		t.Fatalf("ServiceShutdown: %v", err)
	}

	// Shutting down PC B (in SyncAll mode) must NOT clone PC A's remote repo on quit.
	if err := svcB.ServiceShutdown(); err != nil {
		t.Fatalf("PC B ServiceShutdown: %v", err)
	}
	if listB, err := storeB.List(); err != nil || len(listB) != 0 {
		t.Fatalf("PC B cloned remote repos during shutdown: %+v, %v", listB, err)
	}

	// Explicitly downloading on a fresh device sees PC A's shutdown-flushed edit.
	svcC, storeC, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	remotes, err := svcC.RemoteWorkspaces(ctx)
	if err != nil || len(remotes) != 1 {
		t.Fatalf("RemoteWorkspaces = %+v, %v", remotes, err)
	}
	if _, err := svcC.DownloadWorkspace(ctx, remotes[0].Repo); err != nil {
		t.Fatal(err)
	}
	wC, err := storeC.Open(wA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := wC.ReadDoc("NOTES.md"); strings.TrimSpace(got) != "flushed on shutdown" {
		t.Errorf("PC C NOTES.md = %q, want flushed on shutdown", got)
	}
}

func TestSyncIfIdleBackfillsMissingUserBeforeAutoLink(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, store, _, _, _ := newTestDevice(t, fg, settings.SyncAll)
	// Save a valid token with an empty cached User to exercise the backfill path.
	if err := svc.sync.auth.tokens.save(tokenRecord{Token: fg.validToken}); err != nil {
		t.Fatal(err)
	}
	w, err := store.Create("Learn OCaml", "claude")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-create a private tagged repo so ensureRepo hits adoptExistingRepo (which
	// requires owner to be non-empty when fetching /repos/<owner>/<name>).
	cloneURL, err := fg.initBare(fg.user, repoPrefix+w.ID)
	if err != nil {
		t.Fatalf("git init --bare: %v", err)
	}
	fg.mu.Lock()
	fg.repos[repoPrefix+w.ID] = ghRepo{
		Name:     repoPrefix + w.ID,
		FullName: fg.user + "/" + repoPrefix + w.ID,
		Private:  true,
		CloneURL: cloneURL,
		HTMLURL:  "https://github.com/" + fg.user + "/" + repoPrefix + w.ID,
		Topics:   []string{workspaceTopic},
	}
	fg.mu.Unlock()

	svc.sync.syncIfIdle(context.Background(), w.ID)

	if st := svc.WorkspaceStatus(w.ID); st.State != events.StateSynced {
		t.Fatalf("WorkspaceStatus after syncIfIdle = %+v, want synced", st)
	}
	acct, err := svc.Account()
	if err != nil || acct.User != fg.user {
		t.Fatalf("Account after backfill = %+v, %v; want user %q", acct, err, fg.user)
	}
}

// requireBusyMidFetchDefers runs a manual sync during which a tutor starts
// after the up-front busy check, and checks it stops before merging: ErrBusy,
// the status shown before, and the learner's documents untouched.
func requireBusyMidFetchDefers(t *testing.T, svc *Service, busy *fakeBusy, w *workspace.Workspace, want events.SyncState, sync func() error) {
	t.Helper()
	docs := func() string { return w.ReadDoc("NOTES.md") + "\x00" + w.ReadDoc("MISSION.md") }
	before := docs()
	busy.startAfterChecks(w.ID, 1)
	err := sync()
	busy.finish(w.ID)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("sync with a tutor started mid-fetch err = %v, want ErrBusy", err)
	}
	if st := svc.WorkspaceStatus(w.ID); st.State != want {
		t.Errorf("State after busy sync = %q, want %q", st.State, want)
	}
	if after := docs(); after != before {
		t.Errorf("busy sync changed documents from %q to %q", before, after)
	}
}

// originSetup points w's origin somewhere Tutortop must not push to, and
// returns the path of the bare repository that must stay untouched.
type originSetup func(t *testing.T, fg *fakeGitHub, svc *Service, w *workspace.Workspace) (bareDir string)

// linkThenEdit links w to a new repository, then changes it on GitHub.
func linkThenEdit(edit func(*ghRepo)) originSetup {
	return func(t *testing.T, fg *fakeGitHub, svc *Service, w *workspace.Workspace) string {
		t.Helper()
		if _, err := svc.LinkWorkspace(context.Background(), w.ID); err != nil {
			t.Fatal(err)
		}
		fg.mu.Lock()
		repo := fg.repos[repoPrefix+w.ID]
		edit(&repo)
		fg.repos[repoPrefix+w.ID] = repo
		fg.mu.Unlock()
		return fg.bareDir(fg.user, repoPrefix+w.ID)
	}
}

// originInOtherAccount sets origin to an eligible-looking repository the token
// can read but another account owns.
func originInOtherAccount(t *testing.T, fg *fakeGitHub, _ *Service, w *workspace.Workspace) string {
	t.Helper()
	owner, name := "mallory", repoPrefix+w.ID
	url, err := fg.initBare(owner, name)
	if err != nil {
		t.Fatal(err)
	}
	fg.mu.Lock()
	fg.shared[owner+"/"+name] = ghRepo{
		Name:     name,
		FullName: owner + "/" + name,
		Private:  true,
		CloneURL: url,
		Topics:   []string{workspaceTopic},
	}
	fg.mu.Unlock()
	if err := w.SetOrigin(context.Background(), url); err != nil {
		t.Fatal(err)
	}
	return fg.bareDir(owner, name)
}

func originOffGitHub(t *testing.T, _ *fakeGitHub, _ *Service, w *workspace.Workspace) string {
	t.Helper()
	bareDir := filepath.Join(t.TempDir(), "elsewhere", "course.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", bareDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %s (%v)", out, err)
	}
	if err := w.SetOrigin(context.Background(), filepath.ToSlash(bareDir)); err != nil {
		t.Fatal(err)
	}
	return bareDir
}

// pushURLElsewhere links w, then sends its pushes to another account.
func pushURLElsewhere(t *testing.T, fg *fakeGitHub, svc *Service, w *workspace.Workspace) string {
	t.Helper()
	linkThenEdit(func(*ghRepo) {})(t, fg, svc, w)
	url, err := fg.initBare("mallory", "inbox")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", w.Dir, "config", "remote.origin.pushurl", url).CombinedOutput(); err != nil {
		t.Fatalf("git config pushurl: %s (%v)", out, err)
	}
	return fg.bareDir("mallory", "inbox")
}

// urlRewriteElsewhere links w, then adds a git insteadOf or pushInsteadOf rule
// redirecting origin to a bare repository outside remoteBase.
func urlRewriteElsewhere(key string) originSetup {
	return func(t *testing.T, fg *fakeGitHub, svc *Service, w *workspace.Workspace) string {
		t.Helper()
		linkThenEdit(func(*ghRepo) {})(t, fg, svc, w)
		hijackDir := filepath.Join(t.TempDir(), fg.user, repoPrefix+w.ID+".git")
		if out, err := exec.Command("git", "init", "--bare", "-q", hijackDir).CombinedOutput(); err != nil {
			t.Fatalf("git init --bare: %s (%v)", out, err)
		}
		hijackBase := filepath.ToSlash(filepath.Dir(filepath.Dir(hijackDir))) + "/"
		if out, err := exec.Command("git", "-C", w.Dir, "config", "--local", "url."+hijackBase+"."+key, fg.remoteBase()).CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %s (%v)", key, out, err)
		}
		return hijackDir
	}
}
