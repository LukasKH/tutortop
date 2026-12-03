// Package github syncs Tutortop workspaces with private GitHub repositories
// using GitHub's OAuth Device Flow and local git commands.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/LukasKH/tutortop/internal/decode"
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
	ErrConflict    = errors.New("sync conflict")
)

// DeviceCode is what the learner enters on GitHub's verification page.
type DeviceCode struct {
	UserCode        string `json:"userCode"`
	VerificationURI string `json:"verificationUri"`
}

// deviceSession holds an in-flight OAuth Device Flow request between SignIn
// and FinishSignIn.
type deviceSession struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	Interval        time.Duration
	ExpiresAt       time.Time
}

// tokenRecord is stored at <configDir>/github.json with 0600 permissions.
type tokenRecord struct {
	Token        string    `json:"token"`
	User         string    `json:"user"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitempty"`
}

type tokenStore struct {
	path string
}

func newTokenStore(configDir string) *tokenStore {
	return &tokenStore{path: filepath.Join(configDir, "github.json")}
}

func (t *tokenStore) load() (tokenRecord, error) {
	b, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return tokenRecord{}, nil
	}
	if err != nil {
		return tokenRecord{}, err
	}
	return decode.JSON[tokenRecord](b)
}

func (t *tokenStore) save(rec tokenRecord) error {
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeSecretFile(t.path, b)
}

func (t *tokenStore) clear() error {
	if err := os.Remove(t.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// writeSecretFile writes data atomically with 0600 permissions so the OAuth
// token is never world-readable or partially written.
func writeSecretFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".github-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (c *apiClient) startDeviceFlow(ctx context.Context) (deviceSession, error) {
	cid := c.clientID()
	if cid == "" {
		return deviceSession{}, ErrNoClientID
	}
	form := url.Values{
		"client_id": {cid},
		"scope":     {oauthScope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.webBase+"/login/device/code", strings.NewReader(form.Encode()))
	if err != nil {
		return deviceSession{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	var resp struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
		ErrorDesc       string `json:"error_description"`
	}
	if err := c.doJSON(req, &resp); err != nil {
		return deviceSession{}, fmt.Errorf("starting GitHub sign-in: %w", err)
	}
	if resp.Error != "" {
		return deviceSession{}, fmt.Errorf("GitHub sign-in: %s", firstNonEmpty(resp.ErrorDesc, resp.Error))
	}
	if resp.DeviceCode == "" || resp.UserCode == "" {
		return deviceSession{}, errors.New("GitHub did not return a device code")
	}
	interval := max(resp.Interval, 5)
	expires := max(resp.ExpiresIn, 300)
	return deviceSession{
		DeviceCode:      resp.DeviceCode,
		UserCode:        resp.UserCode,
		VerificationURI: firstNonEmpty(resp.VerificationURI, "https://github.com/login/device"),
		Interval:        time.Duration(interval) * time.Second,
		ExpiresAt:       time.Now().Add(time.Duration(expires) * time.Second),
	}, nil
}

func (c *apiClient) pollDeviceFlow(ctx context.Context, sess deviceSession) (tokenRecord, error) {
	cid := c.clientID()
	if cid == "" {
		return tokenRecord{}, ErrNoClientID
	}
	interval := sess.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if c.pollInterval > 0 {
		interval = c.pollInterval
	}
	for {
		if time.Now().After(sess.ExpiresAt) {
			return tokenRecord{}, errors.New("GitHub sign-in code expired; try again")
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return tokenRecord{}, ctx.Err()
		case <-timer.C:
		}
		tok, wait, done, err := c.pollOnce(ctx, cid, sess.DeviceCode, interval)
		if err != nil {
			return tokenRecord{}, err
		}
		if done {
			return tok, nil
		}
		interval = wait
	}
}

func (c *apiClient) pollOnce(ctx context.Context, cid, deviceCode string, interval time.Duration) (tokenRecord, time.Duration, bool, error) {
	form := url.Values{
		"client_id":   {cid},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.webBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return tokenRecord{}, interval, false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	var resp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	if err := c.doJSON(req, &resp); err != nil {
		return tokenRecord{}, interval, false, fmt.Errorf("checking GitHub sign-in: %w", err)
	}
	if resp.AccessToken != "" {
		rec := tokenRecord{Token: resp.AccessToken, RefreshToken: resp.RefreshToken}
		if resp.ExpiresIn > 0 {
			rec.ExpiresAt = time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second)
		}
		return rec, interval, true, nil
	}
	switch resp.Error {
	case "authorization_pending":
		return tokenRecord{}, interval, false, nil
	case "slow_down":
		return tokenRecord{}, interval + 5*time.Second, false, nil
	case "expired_token":
		return tokenRecord{}, interval, false, errors.New("GitHub sign-in code expired; try again")
	case "access_denied":
		return tokenRecord{}, interval, false, errors.New("GitHub sign-in was cancelled")
	default:
		return tokenRecord{}, interval, false, fmt.Errorf("GitHub sign-in failed: %s", firstNonEmpty(resp.ErrorDesc, resp.Error))
	}
}

func (c *apiClient) doJSON(req *http.Request, dst any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }() // read only
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrAuthExpired
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &apiErr)
		return &apiStatusError{Status: resp.StatusCode, Message: firstNonEmpty(apiErr.Message, strings.TrimSpace(string(body)))}
	}
	if dst == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, dst)
}

type apiStatusError struct {
	Status  int
	Message string
}

func (e *apiStatusError) Error() string {
	return fmt.Sprintf("GitHub API returned %d: %s", e.Status, e.Message)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
