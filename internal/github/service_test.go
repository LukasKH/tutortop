package github

import (
	"context"
	"encoding/json"
	"errors"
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
}

func (b *fakeBusy) IsBusy(wsID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.busy[wsID]
}

// fakeGitHub serves GitHub's OAuth Device Flow and REST repo API backed by real
// bare git repositories on disk so push/pull/merge/clone run against real git.
type fakeGitHub struct {
	t          *testing.T
	srv        *httptest.Server
	remotesDir string
	user       string
	validToken string

	mu    sync.Mutex
	polls int
	repos map[string]ghRepo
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
	}
	fg.srv = httptest.NewServer(http.HandlerFunc(fg.handle))
	t.Cleanup(fg.srv.Close)
	return fg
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
	writeJSON(w, http.StatusOK, map[string]any{"access_token": f.validToken})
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
	bareDir := filepath.Join(f.remotesDir, body.Name+".git")
	cmd := exec.Command("git", "init", "--bare", "-q", bareDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": string(out)})
		return
	}
	repo := ghRepo{
		Name:        body.Name,
		FullName:    f.user + "/" + body.Name,
		Description: body.Description,
		Private:     body.Private,
		CloneURL:    bareDir,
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
	busy := &fakeBusy{busy: map[string]bool{}}
	svc := NewService(wsStore, setStore, cfgDir, browser, busy)
	svc.api.webBase = fg.srv.URL
	svc.api.apiBase = fg.srv.URL
	svc.api.clientIDValue = "test-client-id"
	svc.api.pollInterval = 10 * time.Millisecond
	svc.milestoneDelay = 20 * time.Millisecond
	svc.inactivityDelay = 50 * time.Millisecond
	svc.idlePullEvery = time.Hour
	svc.shutdownTimeout = 10 * time.Second
	return svc, wsStore, setStore, browser, busy
}

func newSignedInDevice(t *testing.T, fg *fakeGitHub, mode settings.SyncMode) (*Service, *workspace.Store, *settings.Store, *fakeBrowser, *fakeBusy) {
	t.Helper()
	svc, wsStore, setStore, browser, busy := newTestDevice(t, fg, mode)
	if err := svc.tokens.save(tokenRecord{Token: fg.validToken, User: fg.user}); err != nil {
		t.Fatal(err)
	}
	return svc, wsStore, setStore, browser, busy
}

func TestDeviceFlowSignInAndOut(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, _, setStore, browser, _ := newTestDevice(t, fg, settings.SyncOff)
	ctx := context.Background()

	acct, err := svc.Account(ctx)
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
		info, err := os.Stat(svc.tokens.path)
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
	acct, err = svc.Account(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != "" || acct.Mode != settings.SyncOff {
		t.Errorf("Account after SignOut = %+v, want signed out + SyncOff", acct)
	}
}

func TestMultiDeviceSyncAndUnionMerge(t *testing.T) {
	fg := newFakeGitHub(t)
	svcA, storeA, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	svcB, storeB, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	ctx := context.Background()

	// PC #1 creates a workspace and links it to GitHub.
	wA, err := storeA.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	st, err := svcA.LinkWorkspace(ctx, wA.ID)
	if err != nil {
		t.Fatalf("LinkWorkspace: %v", err)
	}
	if st.State != StateSynced {
		t.Fatalf("State after LinkWorkspace = %q, want synced", st.State)
	}

	// PC #2 sees it under RemoteWorkspaces and downloads it.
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

	// Both PC #1 and PC #2 record different attempts offline (diverged commits
	// touching the end of .tutortop/attempts.jsonl).
	if err := wA.RecordAttempt(workspace.Attempt{TaskID: "0001-a", Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	wA.Commit("PC A attempt")

	if err := wB.RecordAttempt(workspace.Attempt{TaskID: "0002-b", Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	wB.Commit("PC B attempt")

	// PC #1 pushes first, then PC #2 syncs (must union-merge cleanly without conflict),
	// then PC #1 pulls PC #2's merged commit.
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatalf("PC A sync: %v", err)
	}
	if stB, err := svcB.SyncWorkspace(ctx, wB.ID); err != nil || stB.State != StateSynced {
		t.Fatalf("PC B union merge sync = %+v, %v; want clean synced", stB, err)
	}
	if stA, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil || stA.State != StateSynced {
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
	svcB, storeB, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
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

	// Edit the same file differently on both PCs.
	if _, err := wA.SaveNotes("notes from A"); err != nil {
		t.Fatal(err)
	}
	wA.Commit("A notes")
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := wB.SaveNotes("notes from B"); err != nil {
		t.Fatal(err)
	}
	wB.Commit("B notes")

	st, err := svcB.SyncWorkspace(ctx, wB.ID)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("SyncWorkspace err = %v, want ErrConflict", err)
	}
	if st.State != StateConflict {
		t.Fatalf("State = %q, want conflict", st.State)
	}
	if len(st.Conflicts) == 0 || st.Conflicts[0] != "NOTES.md" {
		t.Errorf("Conflicts = %v, want [NOTES.md]", st.Conflicts)
	}
	// Working tree must remain clean (no conflict markers left behind).
	if got := wB.ReadDoc("NOTES.md"); strings.Contains(got, "<<<<<<<") {
		t.Errorf("NOTES.md contains conflict markers: %q", got)
	}

	// Resolve by keeping local (PC B), then verify PC A pulls PC B's notes.
	st, err = svcB.ResolveConflict(ctx, wB.ID, ConflictKeepLocal)
	if err != nil || st.State != StateSynced {
		t.Fatalf("ResolveConflict(keep local) = %+v, %v", st, err)
	}
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	if got := wA.ReadDoc("NOTES.md"); strings.TrimSpace(got) != "notes from B" {
		t.Errorf("PC A NOTES.md = %q, want notes from B", got)
	}

	// Diverge again and resolve by using remote (PC A).
	if _, err := wA.SaveNotes("newer A notes"); err != nil {
		t.Fatal(err)
	}
	wA.Commit("A newer notes")
	if _, err := svcA.SyncWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := wB.SaveNotes("newer B notes"); err != nil {
		t.Fatal(err)
	}
	wB.Commit("B newer notes")
	if _, err := svcB.SyncWorkspace(ctx, wB.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("second conflict err = %v, want ErrConflict", err)
	}
	if _, err := svcB.ResolveConflict(ctx, wB.ID, ConflictUseRemote); err != nil {
		t.Fatalf("ResolveConflict(use remote): %v", err)
	}
	if got := wB.ReadDoc("NOTES.md"); strings.TrimSpace(got) != "newer A notes" {
		t.Errorf("PC B NOTES.md = %q, want newer A notes", got)
	}
}

func TestSyncAllAutoLinksAndAutoClones(t *testing.T) {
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
	if st := svcA.WorkspaceStatus(wA.ID); st.State != StateSynced {
		t.Fatalf("PC A status after SyncAll = %+v, want synced", st)
	}

	// PC #2 in SyncAll mode automatically clones PC #1's workspace.
	if err := svcB.SyncAll(ctx); err != nil {
		t.Fatalf("PC B SyncAll: %v", err)
	}
	listB, err := storeB.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(listB) != 1 || listB[0].ID != wA.ID {
		t.Fatalf("PC B workspaces = %+v, want auto-cloned [%s]", listB, wA.ID)
	}
}

func TestBusyWorkspaceSkippedByBackgroundSync(t *testing.T) {
	fg := newFakeGitHub(t)
	svc, store, _, _, busy := newSignedInDevice(t, fg, settings.SyncAll)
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
	if st := svc.WorkspaceStatus(w.ID); st.State != StateLocal {
		t.Errorf("busy workspace state = %q, want local (skipped)", st.State)
	}
}

func TestServiceShutdownFlushesDirtyWork(t *testing.T) {
	fg := newFakeGitHub(t)
	svcA, storeA, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	svcB, storeB, _, _, _ := newSignedInDevice(t, fg, settings.SyncSelected)
	ctx := context.Background()

	wA, err := storeA.Create("Learn C", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcA.LinkWorkspace(ctx, wA.ID); err != nil {
		t.Fatal(err)
	}
	// Make an uncommitted edit and shut down PC #1 without calling SyncWorkspace.
	if _, err := wA.SaveNotes("flushed on shutdown"); err != nil {
		t.Fatal(err)
	}
	if err := svcA.ServiceShutdown(); err != nil {
		t.Fatalf("ServiceShutdown: %v", err)
	}

	// PC #2 clones from GitHub and must see the flushed edit.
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
	if got := wB.ReadDoc("NOTES.md"); strings.TrimSpace(got) != "flushed on shutdown" {
		t.Errorf("PC B NOTES.md = %q, want flushed on shutdown", got)
	}
}
