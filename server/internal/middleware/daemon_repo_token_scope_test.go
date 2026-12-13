package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestDaemonAuth_RepoTokenScopeColdAndWarm(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL required for the daemon credential database paths")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture := testutil.New(pool, "", "")
	suffix := uuid.NewString()
	workspace := fixture.Workspace(t, "Repo credential test", "repo-credential-"+suffix)
	user := fixture.User(t, "Repo credential owner", suffix+"@example.test")
	daemonID, taskID := uuid.NewString(), uuid.NewString()
	expiry := time.Now().Add(time.Hour)
	digest, err := auth.FileEvidenceClaimDigest([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	scope := auth.FileEvidenceScope{
		WorkspaceID: workspace, DaemonID: daemonID, TaskID: taskID, RuntimeID: uuid.NewString(),
		DispatchedAt: time.Now().UTC().Format(time.RFC3339Nano), ClaimDigest: digest, ExpiresAt: expiry.Unix(),
	}
	evidenceToken, err := auth.GenerateFileEvidenceToken(scope)
	if err != nil {
		t.Fatal(err)
	}
	fixture.Insert(t, "daemon_token", testutil.Cols{
		"token_hash": auth.HashToken(evidenceToken), "workspace_id": workspace, "daemon_id": daemonID,
		"expires_at": expiry, "owner_id": user,
	})
	mcpToken, fullToken := "mul_mcp_"+suffix, "mul_full_"+suffix
	for raw, scopes := range map[string][]string{mcpToken: {"mcp:read"}, fullToken: {"full"}} {
		fixture.Insert(t, "personal_access_token", testutil.Cols{
			"token_hash": auth.HashToken(raw), "token_prefix": raw[:12], "user_id": user, "name": "Test",
			"expires_at": expiry, "scopes": scopes, "workspace_id": workspace,
		})
	}

	repoTokenPath := "/api/daemon/workspaces/" + workspace + "/github/repo-token"
	taskPath := "/api/daemon/tasks/" + taskID
	for _, tc := range []struct {
		name, token, method, path string
		status                    int
	}{
		{"evidence repo token", evidenceToken, "POST", repoTokenPath, 403},
		{"evidence other task", evidenceToken, "POST", "/api/daemon/tasks/" + uuid.NewString() + "/messages", 403},
		{"evidence get", evidenceToken, "GET", taskPath + "/messages", 403},
		{"evidence messages", evidenceToken, "POST", taskPath + "/messages", 204},
		{"evidence execution", evidenceToken, "POST", taskPath + "/file-executions", 204},
		{"MCP-only repo token", mcpToken, "POST", repoTokenPath, 403},
		{"workspace PAT repo token", fullToken, "POST", repoTokenPath, 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newFileEvidenceCacheClient()
			patCache, daemonCache := auth.NewPATCache(cache), auth.NewDaemonTokenCache(cache)
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 204 {
					t.Fatal("denied credential reached its target")
				}
				if tc.token == evidenceToken {
					if got := FileEvidenceScopeFromContext(r.Context()); got == nil || *got != scope {
						t.Fatal("file evidence scope was not bound")
					}
				} else {
					pat, ok := PersonalAccessTokenFromContext(r.Context())
					if !ok || pat.WorkspaceID != workspace || pat.UserID != user ||
						DaemonUserIDFromContext(r.Context()) != user {
						t.Fatal("workspace PAT context was not preserved")
					}
				}
				w.WriteHeader(http.StatusNoContent)
			})
			for _, stage := range []struct {
				name string
				q    *db.Queries
			}{{"cold", db.New(pool)}, {"warm", nil}} {
				req := httptest.NewRequest(tc.method, tc.path, nil)
				req.Header.Set("Authorization", "Bearer "+tc.token)
				rec := httptest.NewRecorder()
				DaemonAuth(stage.q, patCache, daemonCache)(next).ServeHTTP(rec, req)
				if rec.Code != tc.status {
					t.Fatalf("%s status = %d, want %d", stage.name, rec.Code, tc.status)
				}
				t.Logf("%s: %d", stage.name, rec.Code)
			}
		})
	}
}
