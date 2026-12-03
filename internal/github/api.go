package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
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
	CloneURL    string    `json:"cloneUrl"`
	HTMLURL     string    `json:"htmlUrl"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type apiClient struct {
	http          *http.Client
	webBase       string
	apiBase       string
	clientIDValue string        // overrides env/default in tests
	pollInterval  time.Duration // overrides GitHub's interval in tests
}

func newAPIClient() *apiClient {
	return &apiClient{
		http:    &http.Client{Timeout: 20 * time.Second},
		webBase: defaultWebBase,
		apiBase: defaultAPIBase,
	}
}

func (c *apiClient) clientID() string {
	if c.clientIDValue != "" {
		return c.clientIDValue
	}
	if v := strings.TrimSpace(os.Getenv("TUTORTOP_GITHUB_CLIENT_ID")); v != "" {
		return v
	}
	return defaultClientID
}

func (c *apiClient) currentUser(ctx context.Context, token string) (string, error) {
	req, err := c.newAPIRequest(ctx, http.MethodGet, "/user", token, nil)
	if err != nil {
		return "", err
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := c.doJSON(req, &user); err != nil {
		return "", err
	}
	if user.Login == "" {
		return "", errors.New("GitHub returned an empty username")
	}
	return user.Login, nil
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

// ensureRepo creates a private repository tutortop-<wsID> (or adopts an
// existing one owned by owner) and tags it with workspaceTopic.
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
	var repo ghRepo
	err = c.doJSON(req, &repo)
	if statusErr, ok := errors.AsType[*apiStatusError](err); ok && statusErr.Status == http.StatusUnprocessableEntity {
		// Repository already exists under this account: fetch and adopt it.
		repo, err = c.getRepo(ctx, token, owner, repoName)
	}
	if err != nil {
		return ghRepo{}, fmt.Errorf("creating GitHub repository %s: %w", repoName, err)
	}
	if err := c.tagRepo(ctx, token, repo.FullName, repo.Topics); err != nil {
		return repo, fmt.Errorf("tagging GitHub repository %s: %w", repo.FullName, err)
	}
	return repo, nil
}

func (c *apiClient) getRepo(ctx context.Context, token, owner, name string) (ghRepo, error) {
	req, err := c.newAPIRequest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, name), token, nil)
	if err != nil {
		return ghRepo{}, err
	}
	var repo ghRepo
	return repo, c.doJSON(req, &repo)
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
	return c.doJSON(req, nil)
}

// listWorkspaceRepos lists private and public repositories owned by the signed-in
// user that carry the tutortop-workspace topic.
func (c *apiClient) listWorkspaceRepos(ctx context.Context, token string) ([]RemoteWorkspace, error) {
	out := []RemoteWorkspace{}
	for page := 1; page <= 10; page++ {
		path := fmt.Sprintf("/user/repos?affiliation=owner&sort=updated&per_page=100&page=%d", page)
		req, err := c.newAPIRequest(ctx, http.MethodGet, path, token, nil)
		if err != nil {
			return nil, err
		}
		var batch []ghRepo
		if err := c.doJSON(req, &batch); err != nil {
			return nil, err
		}
		for _, r := range batch {
			if !slices.Contains(r.Topics, workspaceTopic) {
				continue
			}
			wsID := strings.TrimPrefix(r.Name, repoPrefix)
			if !validWorkspaceID(wsID) {
				continue
			}
			out = append(out, RemoteWorkspace{
				Repo:        r.FullName,
				WorkspaceID: wsID,
				Title:       firstNonEmpty(strings.TrimSpace(r.Description), wsID),
				CloneURL:    r.CloneURL,
				HTMLURL:     r.HTMLURL,
				UpdatedAt:   r.UpdatedAt,
			})
		}
		if len(batch) < 100 {
			break
		}
	}
	return out, nil
}

func (c *apiClient) newAPIRequest(ctx context.Context, method, path, token string, body any) (*http.Request, error) {
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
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

func validWorkspaceID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`)
}
