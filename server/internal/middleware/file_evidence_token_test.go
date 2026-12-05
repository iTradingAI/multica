package middleware

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/redis/go-redis/v9"
)

// Exercise the real auth/cache path without a database or Redis service. Only
// the cache's GET, SET and SETNX transport is substituted.
type fileEvidenceCacheClient struct {
	redis.UniversalClient
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]fileEvidenceCacheEntry
}

type fileEvidenceCacheEntry struct {
	data    string
	expires time.Time
}

func (e fileEvidenceCacheEntry) expired(now time.Time) bool {
	return !e.expires.IsZero() && !now.Before(e.expires)
}

func newFileEvidenceCacheClient() *fileEvidenceCacheClient {
	return &fileEvidenceCacheClient{
		now:     time.Now,
		entries: make(map[string]fileEvidenceCacheEntry),
	}
}

func (c *fileEvidenceCacheClient) Get(_ context.Context, key string) *redis.StringCmd {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || entry.expired(c.now()) {
		return redis.NewStringResult("", redis.Nil)
	}
	return redis.NewStringResult(entry.data, nil)
}

func (c *fileEvidenceCacheClient) Set(_ context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeEntry(key, value, expiration, c.now())
	return redis.NewStatusResult("OK", nil)
}

func (c *fileEvidenceCacheClient) SetNX(_ context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if entry, ok := c.entries[key]; ok && !entry.expired(now) {
		return redis.NewBoolResult(false, nil)
	}
	c.storeEntry(key, value, expiration, now)
	return redis.NewBoolResult(true, nil)
}

// storeEntry requires the caller to hold c.mu.
func (c *fileEvidenceCacheClient) storeEntry(key string, value any, expiration time.Duration, now time.Time) {
	var data string
	switch v := value.(type) {
	case string:
		data = v
	case []byte:
		data = string(v)
	default:
		panic("unsupported test cache value")
	}
	entry := fileEvidenceCacheEntry{data: data}
	if expiration > 0 {
		entry.expires = now.Add(expiration)
	}
	c.entries[key] = entry
}

func TestFileEvidenceCacheClientSetNXHonorsExpiry(t *testing.T) {
	ctx := context.Background()
	cache := newFileEvidenceCacheClient()
	now := time.Unix(1, 0)
	cache.now = func() time.Time { return now }
	const key = "pat"

	if written, err := cache.SetNX(ctx, key, "revoked", time.Minute).Result(); err != nil || !written {
		t.Fatalf("SetNX on an absent key = (%v, %v), want (true, nil)", written, err)
	}
	now = now.Add(30 * time.Second)
	if written, err := cache.SetNX(ctx, key, "stale", time.Hour).Result(); err != nil || written {
		t.Fatalf("SetNX on an existing key = (%v, %v), want (false, nil)", written, err)
	}
	if value, err := cache.Get(ctx, key).Result(); err != nil || value != "revoked" {
		t.Fatalf("Get before expiry = (%q, %v), want (revoked, nil)", value, err)
	}
	now = now.Add(30 * time.Second)
	if _, err := cache.Get(ctx, key).Result(); err != redis.Nil {
		t.Fatalf("Get at expiry: got %v, want redis.Nil", err)
	}
	if written, err := cache.SetNX(ctx, key, "fresh", 0).Result(); err != nil || !written {
		t.Fatalf("SetNX on an expired key = (%v, %v), want (true, nil)", written, err)
	}
	now = now.Add(time.Hour)
	if value, err := cache.Get(ctx, key).Result(); err != nil || value != "fresh" {
		t.Fatalf("Get after SETNX with no TTL = (%q, %v), want (fresh, nil)", value, err)
	}
}

func TestFileEvidenceCredentialScopeAndCache(t *testing.T) {
	cache := auth.NewDaemonTokenCache(newFileEvidenceCacheClient())
	digest, _ := auth.FileEvidenceClaimDigest([]byte(`{"proof_version":1}`))
	scope := auth.FileEvidenceScope{WorkspaceID: uuid.NewString(), DaemonID: uuid.NewString(), TaskID: uuid.NewString(), RuntimeID: uuid.NewString(), DispatchedAt: time.Now().UTC().Format(time.RFC3339Nano), ClaimDigest: digest, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	token, err := auth.GenerateFileEvidenceToken(scope)
	if err != nil {
		t.Fatal(err)
	}
	id := auth.DaemonTokenIdentity{WorkspaceID: scope.WorkspaceID, DaemonID: scope.DaemonID}
	cache.Set(context.Background(), auth.HashToken(token), id, time.Hour)
	base := "/api/daemon/tasks/" + scope.TaskID
	for _, tc := range []struct {
		name, method, path string
		status             int
	}{
		{"execution", "POST", base + "/file-executions", 204},
		{"messages", "POST", base + "/messages", 204},
		{"another-task", "POST", "/api/daemon/tasks/" + uuid.NewString() + "/messages", 403},
		{"claim", "POST", "/api/daemon/tasks/claim", 403},
		{"mcp", "POST", base + "/remote-mcp/resolve", 403},
		{"method", "GET", base + "/messages", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := FileEvidenceScopeFromContext(r.Context()); got == nil || *got != scope || DaemonIDFromContext(r.Context()) != scope.DaemonID {
					t.Fatal("authenticated scope missing")
				}
				if r.Header.Get("X-Agent-ID") != "" || r.Header.Get("X-Task-ID") != "" {
					t.Fatal("caller headers survived authentication")
				}
				w.WriteHeader(204)
			})
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("X-Agent-ID", "forged")
			r.Header.Set("X-Task-ID", "forged")
			w := httptest.NewRecorder()
			DaemonAuth(nil, nil, cache)(next).ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d want=%d", w.Code, tc.status)
			}
		})
	}
	for _, tc := range []struct {
		name, raw string
		identity  auth.DaemonTokenIdentity
		status    int
	}{
		{"binding-mismatch", token, auth.DaemonTokenIdentity{WorkspaceID: uuid.NewString(), DaemonID: scope.DaemonID}, 403},
		{"daemon-mismatch", token, auth.DaemonTokenIdentity{WorkspaceID: scope.WorkspaceID, DaemonID: uuid.NewString()}, 403},
		{"tampered-hash", token + "0", id, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := auth.NewDaemonTokenCache(newFileEvidenceCacheClient())
			// Only the original persisted hash authenticates; a caller cannot
			// rewrite metadata while retaining that authority.
			fresh.Set(context.Background(), auth.HashToken(token), tc.identity, time.Hour)
			r := httptest.NewRequest("POST", base+"/messages", nil)
			r.Header.Set("Authorization", "Bearer "+tc.raw)
			w := httptest.NewRecorder()
			DaemonAuth(nil, nil, fresh)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("invalid credential reached handler") })).ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d want=%d", w.Code, tc.status)
			}
		})
	}
	t.Run("expired-warm-cache", func(t *testing.T) {
		scope.ExpiresAt = time.Now().Add(-time.Minute).Unix()
		data, _ := json.Marshal(scope)
		expired := auth.FileEvidenceTokenPrefix + base64.RawURLEncoding.EncodeToString(data) + "." + strings.Repeat("a", 40)
		cache.Set(context.Background(), auth.HashToken(expired), id, time.Hour)
		r := httptest.NewRequest("POST", base+"/messages", nil)
		r.Header.Set("Authorization", "Bearer "+expired)
		w := httptest.NewRecorder()
		DaemonAuth(nil, nil, cache)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("expired scope reached handler") })).ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("expired status=%d", w.Code)
		}
	})
}

func TestDaemonPATIdentityIsNotMachineEvidence(t *testing.T) {
	cache := auth.NewPATCache(newFileEvidenceCacheClient())
	owner := uuid.NewString()
	cache.Set(context.Background(), auth.HashToken("mul_owner"), owner, time.Hour)
	r := httptest.NewRequest("POST", "/api/daemon/tasks/claim", nil)
	r.Header.Set("Authorization", "Bearer mul_owner")
	r.Header.Set("X-User-ID", uuid.NewString())
	r.Header.Set("X-Daemon-ID", uuid.NewString())
	w := httptest.NewRecorder()
	DaemonAuth(nil, cache, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if DaemonUserIDFromContext(r.Context()) != owner || DaemonIDFromContext(r.Context()) != "" || FileEvidenceScopeFromContext(r.Context()) != nil {
			t.Fatal("PAT self-proof was promoted or owner identity was forged")
		}
		w.WriteHeader(204)
	})).ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("PAT status=%d", w.Code)
	}
}
