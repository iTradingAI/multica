package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"time"
)

const r6ServerWithoutRepoToken = "eca8b9c208965fe756c9745ab680f722ed302d16"

func (c *Client) IssueGitHubRepoToken(ctx context.Context, workspaceID, repoURL string) (*GitHubRepoTokenResponse, error) {
	return c.IssueGitHubReposToken(ctx, workspaceID, []string{repoURL})
}

func (c *Client) IssueGitHubReposToken(ctx context.Context, workspaceID string, repoURLs []string) (*GitHubRepoTokenResponse, error) {
	client := *c.client
	client.CheckRedirect = noRepoTokenRedirect
	return c.requestRepoToken(ctx, &client, workspaceID, repoURLs)
}

func noRepoTokenRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *Client) requestRepoToken(ctx context.Context, client *http.Client, workspaceID string, repoURLs []string) (*GitHubRepoTokenResponse, error) {
	var input any = map[string][]string{"repo_urls": repoURLs}
	if len(repoURLs) == 1 {
		input = map[string]string{"repo_url": repoURLs[0]}
	}
	path := "/api/daemon/workspaces/" + url.PathEscape(workspaceID) + "/github/repo-token"
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setRepoAuthorization(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		// Recognize the known Go router's miss without exposing response bodies
		// from a credential endpoint to the task or daemon log.
		category := "unverified response"
		if resp.StatusCode == http.StatusNotFound && mediaType == "text/plain" &&
			resp.Header.Get("X-Content-Type-Options") == "nosniff" &&
			bytes.Equal(body, []byte("404 page not found\n")) {
			category = "router miss"
		} else if mediaType == "application/json" && resp.StatusCode == http.StatusNotFound {
			category = "access denied"
		}
		return nil, &requestError{Method: req.Method, Path: path, StatusCode: resp.StatusCode, Body: category}
	}

	var wire struct {
		GitHubRepoTokenResponse
		Managed *bool `json:"managed"`
	}
	if err := decodeRepoJSON(resp, &wire); err != nil || wire.Managed == nil {
		return nil, errInvalidResponseBody
	}
	wire.GitHubRepoTokenResponse.Managed = *wire.Managed
	if (*wire.Managed && (wire.Token == "" || wire.PermissionsMissing)) ||
		(!*wire.Managed && wire.Token != "") {
		return nil, errInvalidResponseBody
	}
	return &wire.GitHubRepoTokenResponse, nil
}

func decodeRepoJSON(resp *http.Response, dest any) error {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errInvalidResponseBody
	}
	const maxRepoResponse = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRepoResponse+1))
	if err != nil || len(data) > maxRepoResponse || json.Unmarshal(data, dest) != nil {
		return errInvalidResponseBody
	}
	return nil
}

func (c *Client) setRepoAuthorization(req *http.Request) {
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	c.setIdentityHeaders(req)
}

type repoBackendIdentity struct {
	Status    string `json:"status"`
	Commit    string `json:"commit"`
	StartedAt string `json:"started_at"`
}

var errUnverifiedRepoTokenBackend = errors.New("repository token endpoint could not be verified")

// verifyLegacyRepoTokenMiss requires a deployment-designated single backend.
// A proxied or mixed service address cannot use the direct legacy exception.
func (c *Client) verifyLegacyRepoTokenMiss(ctx context.Context, workspaceID, repoURL string) (*WorkspaceReposResponse, error) {
	if direct := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_DIRECT_REPO_TOKEN_BACKEND")), "/"); direct == "" || direct != c.baseURL {
		return nil, errUnverifiedRepoTokenBackend
	}
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Hostname() == "" || (base.Scheme != "https" && base.Scheme != "http") ||
		base.User != nil || base.Path != "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, errUnverifiedRepoTokenBackend
	}

	original, ok := c.client.Transport.(*http.Transport)
	if !ok {
		return nil, errUnverifiedRepoTokenBackend
	}
	transport := original.Clone()
	transport.Proxy = nil
	transport.MaxConnsPerHost = 1
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: c.client.Timeout, CheckRedirect: noRepoTokenRedirect}

	var connection net.Conn
	var changed bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if connection == nil {
			connection = info.Conn
		} else if connection != info.Conn {
			changed = true
		}
	}})
	probe := func(path string, authenticated bool, dest any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
		if err != nil {
			return err
		}
		if authenticated {
			c.setRepoAuthorization(req)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return errUnverifiedRepoTokenBackend
		}
		return decodeRepoJSON(resp, dest)
	}

	var before, after repoBackendIdentity
	if err := probe("/health", false, &before); err != nil {
		return nil, errUnverifiedRepoTokenBackend
	}
	if before.Status != "ok" || before.Commit != r6ServerWithoutRepoToken {
		return nil, errUnverifiedRepoTokenBackend
	}
	if _, err := time.Parse(time.RFC3339, before.StartedAt); err != nil {
		return nil, errUnverifiedRepoTokenBackend
	}

	var miss *requestError
	_, err = c.requestRepoToken(ctx, client, workspaceID, []string{repoURL})
	if !errors.As(err, &miss) || miss.StatusCode != http.StatusNotFound || miss.Body != "router miss" || changed {
		return nil, errUnverifiedRepoTokenBackend
	}
	var repos WorkspaceReposResponse
	if err := probe("/api/daemon/workspaces/"+url.PathEscape(workspaceID)+"/repos", true, &repos); err != nil {
		return nil, errUnverifiedRepoTokenBackend
	}
	if err := probe("/health", false, &after); err != nil || changed || after != before {
		return nil, errUnverifiedRepoTokenBackend
	}
	// An alias is insufficient here: the retry has to authorize the same
	// registered remote that will be handed to Git.
	for _, repo := range repos.Repos {
		if repo.URL == repoURL {
			return &repos, nil
		}
	}
	return nil, errUnverifiedRepoTokenBackend
}
