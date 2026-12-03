// Package github syncs Tutortop workspaces with private GitHub repositories
// using GitHub's OAuth Device Flow and the workspace package's git operations.
package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/LukasKH/tutortop/internal/atomicfile"
	"github.com/LukasKH/tutortop/internal/decode"
	"golang.org/x/oauth2"
)

// defaultClientID is Tutortop's GitHub OAuth App client ID (public, no secret
// needed for Device Flow). Override at build time with -ldflags or at runtime
// with TUTORTOP_GITHUB_CLIENT_ID.
var defaultClientID = ""

const (
	defaultWebBase = "https://github.com"
	defaultAPIBase = "https://api.github.com"
	oauthScope     = "repo"
)

// Sentinel errors callers and tests branch on.
var (
	ErrNoClientID  = errors.New("GitHub sync is not configured: set TUTORTOP_GITHUB_CLIENT_ID to your GitHub OAuth App client ID")
	ErrNotSignedIn = errors.New("not signed in to GitHub")
	ErrAuthExpired = errors.New("GitHub sign-in expired; sign in again under Settings")
	ErrBusy        = errors.New("wait for the tutor or writer to finish before syncing")
)

// DeviceCode is what the learner enters on GitHub's verification page.
type DeviceCode struct {
	UserCode        string `json:"userCode"`
	VerificationURI string `json:"verificationUri"`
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

// deletedStore remembers GitHub repositories the learner deleted locally so
// SyncAll mode does not immediately clone them back. Downloading a repo again
// removes it from this list.
type deletedStore struct {
	path string
	mu   sync.Mutex
}

func newDeletedStore(configDir string) *deletedStore {
	return &deletedStore{path: filepath.Join(configDir, "github-deleted.json")}
}

func (d *deletedStore) load() map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.loadLocked()
}

func (d *deletedStore) add(repo string) error {
	if repo == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	set := d.loadLocked()
	if set[repo] {
		return nil
	}
	set[repo] = true
	return d.saveLocked(set)
}

func (d *deletedStore) remove(repo string) error {
	if repo == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	set := d.loadLocked()
	if !set[repo] {
		return nil
	}
	delete(set, repo)
	return d.saveLocked(set)
}

func (d *deletedStore) loadLocked() map[string]bool {
	out := map[string]bool{}
	b, err := os.ReadFile(d.path)
	if err != nil {
		return out
	}
	repos, err := decode.JSON[[]string](b)
	if err != nil {
		return out
	}
	for _, r := range repos {
		out[r] = true
	}
	return out
}

func (d *deletedStore) saveLocked(set map[string]bool) error {
	if err := os.MkdirAll(filepath.Dir(d.path), 0o755); err != nil {
		return err
	}
	list := make([]string, 0, len(set))
	for r := range set {
		list = append(list, r)
	}
	slices.Sort(list)
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(d.path, b)
}

func (c *apiClient) oauthConfig() (*oauth2.Config, error) {
	cid := c.clientID()
	if cid == "" {
		return nil, ErrNoClientID
	}
	return &oauth2.Config{
		ClientID: cid,
		Scopes:   []string{oauthScope},
		Endpoint: oauth2.Endpoint{
			DeviceAuthURL: c.webBase + "/login/device/code",
			TokenURL:      c.webBase + "/login/oauth/access_token",
		},
	}, nil
}

func (c *apiClient) startDeviceFlow(ctx context.Context) (*oauth2.DeviceAuthResponse, error) {
	cfg, err := c.oauthConfig()
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, c.http)
	da, err := cfg.DeviceAuth(ctx)
	if err != nil {
		return nil, fmt.Errorf("starting GitHub sign-in: %w", err)
	}
	da.VerificationURI = cmp.Or(da.VerificationURI, "https://github.com/login/device")
	// Add a 1s margin on GitHub's standard >=5s poll interval to absorb VM/WSL
	// monotonic clock drift and avoid spurious slow_down responses.
	if da.Interval >= 5 {
		da.Interval++
	}
	return da, nil
}

func (c *apiClient) pollDeviceFlow(ctx context.Context, da *oauth2.DeviceAuthResponse) (tokenRecord, error) {
	cfg, err := c.oauthConfig()
	if err != nil {
		return tokenRecord{}, err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, c.http)
	tok, err := cfg.DeviceAccessToken(ctx, da)
	if err != nil {
		if retErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
			switch retErr.ErrorCode {
			case "expired_token":
				return tokenRecord{}, errors.New("GitHub sign-in code expired; try again")
			case "access_denied":
				return tokenRecord{}, errors.New("GitHub sign-in was cancelled")
			default:
				return tokenRecord{}, fmt.Errorf("GitHub sign-in failed: %s", cmp.Or(retErr.ErrorDescription, retErr.ErrorCode))
			}
		}
		return tokenRecord{}, fmt.Errorf("checking GitHub sign-in: %w", err)
	}
	if tok.AccessToken == "" {
		return tokenRecord{}, errors.New("GitHub did not return an access token")
	}
	return tokenRecord{Token: tok.AccessToken}, nil
}
