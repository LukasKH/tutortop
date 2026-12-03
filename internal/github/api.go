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
	"slices"
	"strings"
	"time"

	"github.com/LukasKH/tutortop/internal/decode"
	"github.com/LukasKH/tutortop/internal/workspace"
)

const (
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
	clientIDValue string // overrides env/default in tests
}

func newAPIClient() *apiClient {
	return &apiClient{
		http:    &http.Client{Timeout: 20 * time.Second},
		webBase: defaultWebBase,
		apiBase: defaultAPIBase,
	}
}

func (c *apiClient) clientID() string {
	return cmp.Or(c.clientIDValue, strings.TrimSpace(os.Getenv("TUTORTOP_GITHUB_CLIENT_ID")), defaultClientID)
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
	if !existing.Private {
		return ghRepo{}, fmt.Errorf("GitHub repository %s already exists and is public; Tutortop only syncs to private repositories", existing.FullName)
	}
	if !slices.Contains(existing.Topics, workspaceTopic) {
		return ghRepo{}, fmt.Errorf("GitHub repository %s already exists without the %s topic; rename or tag it before syncing", existing.FullName, workspaceTopic)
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
			if !r.Private || !slices.Contains(r.Topics, workspaceTopic) {
				continue
			}
			wsID := strings.TrimPrefix(r.Name, repoPrefix)
			if !workspace.ValidName(wsID) {
				continue
			}
			out = append(out, r.toRemote(wsID))
		}
		if len(batch) < 100 {
			break
		}
	}
	return out, nil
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
		return zero, ErrAuthExpired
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
