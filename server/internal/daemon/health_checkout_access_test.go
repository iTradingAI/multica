package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
)

type checkoutAccessCache struct {
	recordingRepoCache
	preparedPath string
	touches      []string
}

func (c *checkoutAccessCache) Lookup(ws, repo string) string {
	c.touches = append(c.touches, "lookup")
	return c.recordingRepoCache.Lookup(ws, repo)
}

func (c *checkoutAccessCache) SyncContext(_ context.Context, _ string, repos []repocache.RepoInfo) error {
	if len(repos) != 1 || repos[0].URL != "git@github.com:fixture/demo.git" {
		return fmt.Errorf("unexpected checkout sync repositories")
	}
	c.touches = append(c.touches, "sync")
	c.lookupPath = c.preparedPath
	return nil
}

func (c *checkoutAccessCache) Sync(workspaceID string, repos []repocache.RepoInfo) error {
	return c.SyncContext(context.Background(), workspaceID, repos)
}

func (c *checkoutAccessCache) SetExtraCACerts(string) error {
	c.touches = append(c.touches, "ca")
	return nil
}

func (c *checkoutAccessCache) WriteCoAuthoredByState(string, bool) error {
	c.touches = append(c.touches, "state")
	return nil
}

func (c *checkoutAccessCache) ReconcileCoAuthoredByHooks(string, bool) error {
	c.touches = append(c.touches, "hooks")
	return nil
}

func (*checkoutAccessCache) ReconcileCoAuthoredByHookInCheckout(string, string, bool) error {
	return nil
}

func TestRepoCheckoutHandler_AuthorizesBeforeCacheAndPaths(t *testing.T) {
	const repo = "git@github.com:fixture/demo.git"
	cases := []struct {
		name, issue, health, initiator, accountable string
		status                                      int
		direct, denyReread, host                    bool
	}{
		{name: "current-hidden", issue: "hidden", status: 403},
		{name: "current-forbidden", issue: "forbidden", status: 403},
		{name: "current-method", issue: "method", status: 502},
		{name: "unknown-404", issue: "unknown", status: 502},
		{name: "router-miss-unbound", issue: "router", status: 502},
		{name: "router-miss-current", issue: "router", health: "current", direct: true, status: 502},
		{name: "router-miss-probe-short-sha", issue: "router", health: "short", direct: true, status: 502},
		{name: "router-miss-switches-backend", issue: "changed", health: "old", direct: true, status: 502},
		{name: "mixed-backends", issue: "mixed", health: "old", direct: true, status: 502},
		{name: "redirect", issue: "redirect", status: 502},
		{name: "missing-managed", issue: "missing", status: 502},
		{name: "wrong-content-type", issue: "wrong-type", status: 502},
		{name: "signing-error", issue: "error", status: 502},
		{name: "wrong-repository", issue: "wrong-repository", status: 502},
		{name: "old-direct-owner", issue: "router", health: "old", direct: true, status: 200},
		{name: "old-direct-cross-user", issue: "router", health: "old", direct: true, initiator: "requester", status: 403},
		{name: "old-direct-access-revoked", issue: "router", health: "old", direct: true, denyReread: true, status: 502},
		{name: "explicit-uncovered-owner", issue: "uncovered", status: 200},
		{name: "explicit-permissions-cross-user", issue: "permissions", initiator: "requester", status: 403},
		{name: "explicit-permissions-owner", issue: "permissions", status: 200},
		{name: "explicit-uncovered-autopilot", issue: "uncovered", initiator: "-", accountable: "owner", status: 200},
		{name: "explicit-uncovered-unknown-identity", issue: "uncovered", initiator: "-", status: 403},
		{name: "managed-cross-user", issue: "managed", initiator: "requester", status: 200},
		{name: "host-cross-user", issue: "unused", initiator: "requester", host: true, status: 200},
	}

	for _, reference := range []bool{false, true} {
		for _, hot := range []bool{false, true} {
			for _, c := range cases {
				t.Run(fmt.Sprintf("reference=%v/hot=%v/%s", reference, hot, c.name), func(t *testing.T) {
					var reads, issues, probes int
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						switch r.URL.Path {
						case "/health":
							probes++
							commit := r6ServerWithoutRepoToken
							switch c.health {
							case "current":
								commit = strings.Repeat("c", 40)
							case "short":
								commit = commit[:8]
							}
							_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "commit": commit, "started_at": "2026-12-13T00:00:00Z"})
						case "/api/daemon/workspaces/ws-1/repos":
							reads++
							if r.Header.Get("Authorization") != "Bearer synthetic-daemon" {
								t.Error("repository listing did not use the daemon credential")
							}
							if reads > 1 && c.denyReread {
								http.Error(w, "denied", http.StatusForbidden)
								return
							}
							mode := "bot"
							if c.host {
								mode = "host"
							}
							_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
								WorkspaceID: "ws-1", Repos: []RepoData{{URL: repo}}, CACerts: "changed CA input",
								Settings: json.RawMessage(fmt.Sprintf("{\"agent_git_identity_mode\":%q,\"co_authored_by_enabled\":false}", mode)),
							})
						case "/api/daemon/workspaces/ws-1/github/repo-token":
							issues++
							if r.Header.Get("Authorization") != "Bearer synthetic-daemon" {
								t.Error("issuance used the wrong identity")
							}
							switch c.issue {
							case "router", "mixed", "changed":
								if c.issue == "mixed" && issues > 1 {
									w.WriteHeader(http.StatusNotFound)
									fmt.Fprint(w, "{\"error\":\"not found\"}")
									return
								}
								if c.issue == "changed" && issues > 1 {
									w.Header().Set("Connection", "close")
								}
								w.Header().Del("Content-Type")
								http.NotFound(w, r)
							case "hidden":
								w.WriteHeader(http.StatusNotFound)
								fmt.Fprint(w, "{\"error\":\"not found\"}")
							case "forbidden":
								w.WriteHeader(http.StatusForbidden)
							case "method":
								w.WriteHeader(http.StatusMethodNotAllowed)
							case "unknown":
								w.Header().Set("Content-Type", "text/html")
								w.WriteHeader(http.StatusNotFound)
							case "error":
								w.WriteHeader(http.StatusBadGateway)
							case "redirect":
								http.Redirect(w, r, "/health", http.StatusTemporaryRedirect)
							case "wrong-type":
								w.Header().Set("Content-Type", "text/plain")
								fmt.Fprint(w, "{\"managed\":false}")
							case "missing":
								fmt.Fprint(w, "{}")
							case "uncovered", "permissions":
								_ = json.NewEncoder(w).Encode(GitHubRepoTokenResponse{PermissionsMissing: c.issue == "permissions"})
							case "managed", "wrong-repository":
								name := "demo"
								if c.issue == "wrong-repository" {
									name = "other"
								}
								_ = json.NewEncoder(w).Encode(GitHubRepoTokenResponse{Managed: true, Token: "synthetic-installation", Owner: "fixture", Repo: name})
							default:
								t.Error("unexpected token request")
							}
						default:
							t.Errorf("unexpected path %s", r.URL.Path)
							w.WriteHeader(http.StatusNotFound)
						}
					}))
					defer server.Close()
					if c.direct {
						t.Setenv("MULTICA_DIRECT_REPO_TOKEN_BACKEND", server.URL)
					} else {
						t.Setenv("MULTICA_DIRECT_REPO_TOKEN_BACKEND", "")
					}
					root := t.TempDir()
					marker := filepath.Join(root, "state")
					stamp := time.Unix(1710000000, 0)
					if err := os.WriteFile(marker, []byte("existing state"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(marker, stamp, stamp); err != nil {
						t.Fatal(err)
					}
					cache := &checkoutAccessCache{preparedPath: root}
					if hot {
						cache.lookupPath = root
					}
					d := newTestDaemonForHealth(t, server.URL)
					d.client.token = "synthetic-daemon"
					d.repoCache = cache
					d.cfg.WorkspacesRoot = root
					d.workspaces["ws-1"] = newWorkspaceState("ws-1", nil, "old", nil, nil)
					initiator := c.initiator
					if initiator == "" {
						initiator = "owner"
					} else if initiator == "-" {
						initiator = ""
					}
					d.registerActiveRepoCheckoutTask("mat_checkout_fixture", activeRepoCheckoutTask{
						WorkspaceID: "ws-1", TaskID: "task-1", WorkDir: root, RuntimeOwnerID: "owner", InitiatorID: initiator, AccountableUserID: c.accountable,
					})
					data, _ := json.Marshal(repoCheckoutRequest{WorkspaceID: "ws-1", TaskID: "task-1", URL: repo, WorkDir: root, Reference: reference, Fresh: true})
					req := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(data))
					req.Header.Set("Authorization", "Bearer mat_checkout_fixture")
					out := httptest.NewRecorder()
					d.repoCheckoutHandler().ServeHTTP(out, req)
					if out.Code != c.status {
						t.Fatalf("status %d, want %d, response %s (reads=%d token=%d health=%d)", out.Code, c.status, out.Body.String(), reads, issues, probes)
					}
					if out.Code != 200 {
						if len(cache.touches) != 0 || len(cache.params) != 0 {
							t.Fatalf("denied checkout touched cache or paths: %v", cache.touches)
						}
						content, err := os.ReadFile(marker)
						if err != nil || string(content) != "existing state" {
							t.Fatalf("state content changed: %v", err)
						}
						info, err := os.Stat(marker)
						if err != nil || !info.ModTime().Equal(stamp) {
							t.Fatal("state timestamp changed")
						}
						entries, err := os.ReadDir(root)
						if err != nil || len(entries) != 1 {
							t.Fatalf("checkout created files: %v, %v", entries, err)
						}
					} else {
						if len(cache.params) != 1 || len(cache.touches) < 4 || cache.touches[0] != "ca" {
							t.Fatalf("admitted checkout calls: %v", cache.touches)
						}
						if c.health == "old" && (reads != 2 || probes != 2) {
							t.Fatalf("old backend checks: reads=%d probes=%d", reads, probes)
						}
						if c.health == "" && probes != 0 {
							t.Fatalf("200 issuance unnecessarily probed health")
						}
					}
				})
			}
		}
	}
}

func TestRepoCheckoutHandler_DaemonCredentialsAreNotTaskCredentials(t *testing.T) {
	d := newTestDaemonForHealth(t, "http://127.0.0.1")
	for _, credential := range []string{"mul_fixture_workspace_pat", "mdt_fe_fixture_evidence"} {
		for _, reference := range []bool{false, true} {
			data, err := json.Marshal(repoCheckoutRequest{
				WorkspaceID: "ws-1", TaskID: "task-1", Reference: reference,
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(data))
			req.Header.Set("Authorization", "Bearer "+credential)
			rec := httptest.NewRecorder()
			d.repoCheckoutHandler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("reference=%t: daemon credential reached checkout (status %d)", reference, rec.Code)
			}
		}
	}
}
