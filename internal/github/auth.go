// Package github syncs Tutortop workspaces with private GitHub repositories
// using GitHub's OAuth Device Flow and the workspace package's git operations.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/LukasKH/tutortop/internal/atomicfile"
	"github.com/LukasKH/tutortop/internal/decode"
	"github.com/LukasKH/tutortop/internal/events"
	"golang.org/x/oauth2"
)

// Sentinel errors callers and tests branch on.
var (
	ErrNoClientID  = errors.New("GitHub sync is not configured: set TUTORTOP_GITHUB_CLIENT_ID to your GitHub OAuth App client ID")
	ErrNotSignedIn = errors.New("not signed in to GitHub")
	ErrAuthExpired = errors.New("GitHub sign-in expired; sign in again under Settings")
)

// DeviceCode is what the learner enters on GitHub's verification page.
type DeviceCode struct {
	UserCode        string `json:"userCode"`
	VerificationURI string `json:"verificationUri"`
}

// authSession owns the OAuth Device Flow state, token persistence, and auth
// expiry tracking under its own lock.
type authSession struct {
	tokens  *tokenStore
	api     *apiClient
	browser Browser

	mu      sync.Mutex
	pending *oauth2.DeviceAuthResponse
	cancel  context.CancelFunc
	gen     uint64
	expired bool
}

func newAuthSession(configDir string, api *apiClient, browser Browser) *authSession {
	return &authSession{
		tokens:  newTokenStore(configDir),
		api:     api,
		browser: browser,
	}
}

func (a *authSession) configured() bool {
	return a.api.clientID() != ""
}

func (a *authSession) cachedUser() (user string, expired bool, err error) {
	rec, _, err := a.tokens.load()
	if err != nil || rec.Token == "" {
		return "", false, err
	}
	a.mu.Lock()
	expired = a.expired
	a.mu.Unlock()
	return rec.User, expired, nil
}

func (a *authSession) startSignIn(ctx context.Context) (DeviceCode, error) {
	da, err := a.api.startDeviceFlow(ctx)
	if err != nil {
		return DeviceCode{}, err
	}
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	a.pending = da
	a.mu.Unlock()
	return DeviceCode{UserCode: da.UserCode, VerificationURI: da.VerificationURI}, nil
}

// finishSignIn polls until the learner approves the device code, then saves
// the token and calls onSignedIn, both only if no later sign-in or sign-out
// superseded this flow.
func (a *authSession) finishSignIn(ctx context.Context, onSignedIn func()) (string, error) {
	pollCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	da := a.pending
	var myGen uint64
	if da != nil {
		if a.cancel != nil {
			a.cancel()
		}
		a.gen++
		myGen = a.gen
		a.cancel = cancel
	}
	a.mu.Unlock()
	defer func() {
		cancel()
		a.mu.Lock()
		if a.gen == myGen {
			a.cancel = nil
		}
		a.mu.Unlock()
	}()
	if da == nil {
		return "", errors.New("start signing in first")
	}
	if a.browser != nil {
		_ = a.browser.OpenURL(da.VerificationURI) // best effort; URL is also shown in Settings
	}
	rec, err := a.api.pollDeviceFlow(pollCtx, da)
	if err != nil {
		return "", err
	}
	user, err := a.api.currentUser(pollCtx, rec.Token)
	if err != nil {
		return "", fmt.Errorf("reading GitHub account: %w", err)
	}
	rec.User = user
	if err := a.commitSignIn(pollCtx, myGen, rec, onSignedIn); err != nil {
		return "", err
	}
	return user, nil
}

// commitSignIn saves a finished flow's token. Checking the flow is still
// current under mu, which signOut and later flows take to supersede it, keeps
// a sign-out from landing between the check and the save and being undone.
func (a *authSession) commitSignIn(pollCtx context.Context, gen uint64, rec tokenRecord, onSignedIn func()) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gen != gen || pollCtx.Err() != nil {
		return errors.New("GitHub sign-in was cancelled")
	}
	if err := a.tokens.save(rec); err != nil {
		return err
	}
	a.pending = nil
	a.expired = false
	onSignedIn()
	return nil
}

func (a *authSession) signOut() error {
	// Clearing under mu, like commitSignIn saves, keeps sign-out atomic
	// against a sign-in flow finishing.
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending = nil
	a.expired = false
	a.gen++ // supersede any sign-in still between polling and saving
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	return a.tokens.clear()
}

func (a *authSession) cancelSignIn() {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	a.mu.Unlock()
}

func (a *authSession) require(ctx context.Context) (tokenRecord, error) {
	rec, gen, err := a.tokens.load()
	if err != nil {
		return tokenRecord{}, err
	}
	if rec.Token == "" {
		return tokenRecord{}, ErrNotSignedIn
	}
	if rec.User == "" {
		user, err := a.api.currentUser(ctx, rec.Token)
		if err != nil {
			return tokenRecord{}, err
		}
		rec.User = user
		_ = a.tokens.saveIfGen(gen, rec) // best effort; skip if SignOut raced us
	}
	return rec, nil
}

func (a *authSession) token() (tokenRecord, bool) {
	rec, _, err := a.tokens.load()
	if err != nil || rec.Token == "" {
		return tokenRecord{}, false
	}
	return rec, true
}

func (a *authSession) validate(ctx context.Context) {
	rec, gen, err := a.tokens.load()
	if err != nil || rec.Token == "" {
		return
	}
	user, err := a.api.currentUser(ctx, rec.Token)
	if err != nil {
		return
	}
	a.mu.Lock()
	wasExpired := a.expired
	a.expired = false
	a.mu.Unlock()
	if user != rec.User {
		rec.User = user
		_ = a.tokens.saveIfGen(gen, rec) // best effort; skip if SignOut raced us
	}
	if wasExpired {
		events.Emit(events.SyncChanged, events.Sync{})
	}
}

func (a *authSession) markExpired() {
	a.mu.Lock()
	changed := !a.expired
	a.expired = true
	a.mu.Unlock()
	if changed {
		events.Emit(events.SyncChanged, events.Sync{})
	}
}

// tokenRecord is stored at <configDir>/github.json with 0600 permissions.
type tokenRecord struct {
	Token string `json:"token"`
	User  string `json:"user"`
}

type tokenStore struct {
	path string
	mu   sync.Mutex
	gen  uint64 // incremented on clear() so stale background saves never resurrect signed-out tokens
}

func newTokenStore(configDir string) *tokenStore {
	return &tokenStore{path: filepath.Join(configDir, "github.json")}
}

func (t *tokenStore) load() (tokenRecord, uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return tokenRecord{}, t.gen, nil
	}
	if err != nil {
		return tokenRecord{}, t.gen, err
	}
	rec, err := decode.JSON[tokenRecord](b)
	return rec, t.gen, err
}

func (t *tokenStore) save(rec tokenRecord) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.saveLocked(rec)
}

func (t *tokenStore) saveIfGen(gen uint64, rec tokenRecord) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != gen {
		return nil // SignOut happened after the load; do not resurrect the token
	}
	return t.saveLocked(rec)
}

func (t *tokenStore) clear() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gen++
	if err := os.Remove(t.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (t *tokenStore) saveLocked(rec tokenRecord) error {
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteMode(t.path, b, 0o600)
}
