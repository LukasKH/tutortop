package github

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/LukasKH/tutortop/internal/decode"
	"github.com/LukasKH/tutortop/internal/workspace"
	"golang.org/x/oauth2"
)

// defaultClientID is Tutortop's GitHub OAuth App client ID (public, no secret
// needed for Device Flow). Override at build time with -ldflags or at runtime
// with TUTORTOP_GITHUB_CLIENT_ID.
var defaultClientID = "Ov23ligb5OAQ3q4avt8F"

const (
	defaultWebBase = "https://github.com"
	defaultAPIBase = "https://api.github.com"
	oauthScope     = "repo"
	workspaceTopic = "tutortop-workspace"
	repoPrefix     = "tutortop-"
)

// RemoteWorkspace is a synced Tutortop workspace repository on GitHub.
type RemoteWorkspace struct {
	Repo        string    `json:"repo"`        // owner/name
	WorkspaceID string    `json:"workspaceId"` // local folder name, e.g. "learn-go"
	Title       string    `json:"title"`
	UpdatedAt   time.Time `json:"updatedAt"`

	cloneURL string
	htmlURL  string
}

type apiStatusError struct {
	Status  int
	Message string
}

func (e *apiStatusError) Error() string {
	return fmt.Sprintf("GitHub API returned %d: %s", e.Status, e.Message)
}

type ghRepo struct {
	Name        string    `json:"name"`
	FullName    string    `json:"full_name"`
	Description string    `json:"description"`
	Private     bool      `json:"private"`
	CloneURL    string    `json:"clone_url"`
	HTMLURL     string    `json:"html_url"`
	Topics      []string  `json:"topics"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (r ghRepo) workspaceID() string {
	wsID := strings.TrimPrefix(r.Name, repoPrefix)
	if !workspace.ValidName(wsID) {
		return ""
	}
	return wsID
}

func (r ghRepo) isEligibleWorkspace() bool {
	return r.Private && slices.Contains(r.Topics, workspaceTopic) && r.workspaceID() != ""
}

func (r ghRepo) checkEligible(action string) error {
	if !r.Private {
		return fmt.Errorf("GitHub repository %s is public; Tutortop only %s private workspace repositories", r.FullName, action)
	}
	if !slices.Contains(r.Topics, workspaceTopic) {
		return fmt.Errorf("GitHub repository %s does not carry the %s topic", r.FullName, workspaceTopic)
	}
	if r.workspaceID() == "" {
		return fmt.Errorf("invalid workspace repository %q", r.FullName)
	}
	return nil
}

func (r ghRepo) toRemote(wsID string) RemoteWorkspace {
	return RemoteWorkspace{
		Repo:        r.FullName,
		WorkspaceID: wsID,
		Title:       cmp.Or(strings.TrimSpace(r.Description), wsID),
		UpdatedAt:   r.UpdatedAt,
		cloneURL:    r.CloneURL,
		htmlURL:     r.HTMLURL,
	}
}

type apiClient struct {
	http          *http.Client
	webBase       string
	apiBase       string
	remoteBase    string // required prefix for eligible git remotes; "https://github.com/" in production
	clientIDValue string // overrides env/default in tests
	onAuthExpired func() // called once on any HTTP 401 response
}

func newAPIClient() *apiClient {
	return &apiClient{
		http:       &http.Client{Timeout: 20 * time.Second},
		webBase:    defaultWebBase,
		apiBase:    defaultAPIBase,
		remoteBase: defaultWebBase + "/",
	}
}

func (c *apiClient) clientID() string {
	return cmp.Or(c.clientIDValue, strings.TrimSpace(os.Getenv("TUTORTOP_GITHUB_CLIENT_ID")), defaultClientID)
}

func (c *apiClient) oauthConfig() (*oauth2.Config, error) {
	cid := c.clientID()
	if cid == "" {
		return nil, errors.New("GitHub sync is not configured: set TUTORTOP_GITHUB_CLIENT_ID to your GitHub OAuth App client ID")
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

func (c *apiClient) currentUser(ctx context.Context, token string) (string, error) {
	req, err := c.newAPIRequest(ctx, http.MethodGet, "/user", token, nil)
	if err != nil {
		return "", err
	}
	user, err := doJSON[struct {
		Login string `json:"login"`
	}](c, req)
	if err != nil {
		return "", err
	}
	if user.Login == "" {
		return "", errors.New("GitHub returned an empty username")
	}
	return user.Login, nil
}

// ensureRepo creates a private repository tutortop-<wsID> (or adopts an
// existing private one owned by owner) and tags it with workspaceTopic.
func (c *apiClient) ensureRepo(ctx context.Context, token, owner, wsID, title string) (ghRepo, error) {
	repoName := repoPrefix + wsID
	payload := map[string]any{
		"name":        repoName,
		"description": title,
		"private":     true,
		"auto_init":   false,
	}
	req, err := c.newAPIRequest(ctx, http.MethodPost, "/user/repos", token, payload)
	if err != nil {
		return ghRepo{}, err
	}
	repo, err := doJSON[ghRepo](c, req)
	if statusErr, ok := errors.AsType[*apiStatusError](err); ok && statusErr.Status == http.StatusUnprocessableEntity {
		repo, err = c.adoptExistingRepo(ctx, token, owner, repoName, err)
	}
	if err != nil {
		return ghRepo{}, fmt.Errorf("creating GitHub repository %s: %w", repoName, err)
	}
	if err := c.tagRepo(ctx, token, repo.FullName, repo.Topics); err != nil {
		return repo, fmt.Errorf("tagging GitHub repository %s: %w", repo.FullName, err)
	}
	return repo, nil
}

func (c *apiClient) adoptExistingRepo(ctx context.Context, token, owner, repoName string, createErr error) (ghRepo, error) {
	existing, getErr := c.getRepo(ctx, token, owner, repoName)
	if getErr != nil {
		// Keep the original 422 error when getRepo fails (e.g. 404 on invalid description).
		return ghRepo{}, createErr
	}
	if err := existing.checkEligible("syncs to"); err != nil {
		return ghRepo{}, err
	}
	return existing, nil
}

func (c *apiClient) getRepo(ctx context.Context, token, owner, name string) (ghRepo, error) {
	req, err := c.newAPIRequest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, name), token, nil)
	if err != nil {
		return ghRepo{}, err
	}
	return doJSON[ghRepo](c, req)
}

func (c *apiClient) tagRepo(ctx context.Context, token, fullName string, existing []string) error {
	if slices.Contains(existing, workspaceTopic) {
		return nil
	}
	topics := append(slices.Clone(existing), workspaceTopic)
	req, err := c.newAPIRequest(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/topics", fullName), token, map[string][]string{"names": topics})
	if err != nil {
		return err
	}
	_, err = doJSON[struct{}](c, req)
	return err
}

// listWorkspaceRepos lists repositories owned by the signed-in user that carry
// the tutortop-workspace topic.
func (c *apiClient) listWorkspaceRepos(ctx context.Context, token string) ([]RemoteWorkspace, error) {
	out := []RemoteWorkspace{}
	for page := 1; page <= 10; page++ {
		path := fmt.Sprintf("/user/repos?affiliation=owner&sort=updated&per_page=100&page=%d", page)
		req, err := c.newAPIRequest(ctx, http.MethodGet, path, token, nil)
		if err != nil {
			return nil, err
		}
		batch, err := doJSON[[]ghRepo](c, req)
		if err != nil {
			return nil, err
		}
		for _, r := range batch {
			if !r.isEligibleWorkspace() {
				continue
			}
			out = append(out, r.toRemote(r.workspaceID()))
		}
		if len(batch) < 100 {
			break
		}
	}
	return out, nil
}

// originRepo verifies that every resolved fetch and push URL for origin names
// the exact same GitHub repository under c.remoteBase.
func (c *apiClient) originRepo(fetchURLs, pushURLs []string) (owner, name string, err error) {
	if len(fetchURLs) == 0 || len(pushURLs) == 0 {
		return "", "", errors.New("origin has no configured remote URL")
	}
	owner, name, ok := c.parseRemote(fetchURLs[0])
	if !ok {
		return "", "", fmt.Errorf("origin %q isn't a GitHub repository; Tutortop only syncs to private repositories in your GitHub account", fetchURLs[0])
	}
	for _, u := range fetchURLs[1:] {
		if !c.matchesRepo(u, owner, name) {
			return "", "", fmt.Errorf("origin fetches from %q, not %s/%s", u, owner, name)
		}
	}
	for _, u := range pushURLs {
		if !c.matchesRepo(u, owner, name) {
			return "", "", fmt.Errorf("origin pushes to %q, not %s/%s", u, owner, name)
		}
	}
	return owner, name, nil
}

func (c *apiClient) matchesRepo(remoteURL, owner, name string) bool {
	uOwner, uName, ok := c.parseRemote(remoteURL)
	return ok && strings.EqualFold(uOwner, owner) && strings.EqualFold(uName, name)
}

// parseRemote splits a remote URL under c.remoteBase into owner and repo name.
// Any other host, scheme, credentials or path shape is rejected.
func (c *apiClient) parseRemote(remoteURL string) (owner, name string, ok bool) {
	m := githubRepoPath.FindStringSubmatch(c.repoFullName(remoteURL))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// repoFullName extracts "owner/name" from a remote URL under c.remoteBase, or
// "" for other URLs.
func (c *apiClient) repoFullName(remoteURL string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(remoteURL), c.remoteBase)
	if !ok {
		return ""
	}
	return strings.TrimSuffix(rest, ".git")
}

// repoHTMLURL turns a remote URL under c.remoteBase into a GitHub browser URL,
// or "" for non-GitHub remotes.
func (c *apiClient) repoHTMLURL(remoteURL string) string {
	full := c.repoFullName(remoteURL)
	if full == "" {
		return ""
	}
	return defaultWebBase + "/" + full
}

func (c *apiClient) newAPIRequest(ctx context.Context, method, path, token string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "Tutortop")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

func doJSON[T any](c *apiClient, req *http.Request) (T, error) {
	var zero T
	resp, err := c.http.Do(req)
	if err != nil {
		return zero, err
	}
	defer func() { _ = resp.Body.Close() }() // read only
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return zero, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if c.onAuthExpired != nil {
			c.onAuthExpired()
		}
		return zero, errors.New(authExpired)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr, decodeErr := decode.JSON[struct {
			Message string `json:"message"`
		}](body)
		msg := strings.TrimSpace(string(body))
		if decodeErr == nil {
			msg = cmp.Or(apiErr.Message, msg)
		}
		return zero, &apiStatusError{Status: resp.StatusCode, Message: msg}
	}
	if len(body) == 0 {
		return zero, nil
	}
	return decode.JSON[T](body)
}

func parseRepoFullName(fullName string) (owner, name, wsID string, err error) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || name == "" {
		return "", "", "", fmt.Errorf("invalid repository name %q", fullName)
	}
	wsID = strings.TrimPrefix(name, repoPrefix)
	if !workspace.ValidName(wsID) {
		return "", "", "", fmt.Errorf("invalid workspace repository %q", fullName)
	}
	return owner, name, wsID, nil
}

// githubRepoPath matches the owner/name part of a GitHub repository URL.
var githubRepoPath = regexp.MustCompile(`^([A-Za-z0-9-]+)/([A-Za-z0-9._-]+)$`)

// repoHTMLFullName extracts "owner/name" from a GitHub browser URL.
func repoHTMLFullName(htmlURL string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(htmlURL), defaultWebBase+"/")
	if !ok {
		return ""
	}
	return strings.TrimSuffix(rest, ".git")
}
