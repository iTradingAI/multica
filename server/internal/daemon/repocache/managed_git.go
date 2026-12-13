package repocache

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type managedGitKey struct{}

type managedGit struct {
	registered string
	httpsURL   string
	token      string
	rewrites   []string
}

var (
	githubOwner            = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$")
	githubRepo             = regexp.MustCompile("^[a-zA-Z0-9._-]{1,100}$")
	errUnsafeManagedRemote = errors.New("managed Git remote could not be verified")
)

// ManagedGitContext binds checkout subprocesses to the single installation
// repository verified against the registered remote.
func ManagedGitContext(ctx context.Context, registered, owner, repo, token string) (context.Context, string, error) {
	target := githubHTTPS(registered)
	want := "https://github.com/" + strings.ToLower(owner) + "/" + strings.ToLower(repo) + ".git"
	if target == "" || target != want || token == "" || strings.TrimSpace(token) != token ||
		strings.ContainsAny(token, "\r\n\x00") {
		return ctx, "", errUnsafeManagedRemote
	}
	return context.WithValue(ctx, managedGitKey{}, &managedGit{
		registered: registered, httpsURL: target, token: token,
		rewrites: []string{registered},
	}), target, nil
}

func githubHTTPS(raw string) string {
	var path string
	if userHost, scpPath, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(userHost, "git@github.com") {
		path = scpPath
	} else {
		u, err := url.Parse(raw)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") ||
			u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
			return ""
		}
		switch u.Scheme {
		case "https":
			if u.User != nil || (u.Port() != "" && u.Port() != "443") {
				return ""
			}
		case "ssh":
			if u.User == nil || u.User.String() != "git" || (u.Port() != "" && u.Port() != "22") {
				return ""
			}
		default:
			return ""
		}
		path = strings.TrimPrefix(u.Path, "/")
	}

	owner, repo, ok := strings.Cut(strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git"), "/")
	if !ok || !githubOwner.MatchString(owner) || !githubRepo.MatchString(repo) || repo == "." || repo == ".." {
		return ""
	}
	return "https://github.com/" + strings.ToLower(owner) + "/" + strings.ToLower(repo) + ".git"
}

func managedGitFrom(ctx context.Context) *managedGit {
	managed, _ := ctx.Value(managedGitKey{}).(*managedGit)
	return managed
}

func (m *managedGit) basicAuthorization() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+m.token))
}

func (m *managedGit) env() []string {
	// GIT_CONFIG_COUNT and every other inherited Git setting are excluded.
	// Git's children inherit this request's environment during lazy fetches.
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		switch {
		case strings.HasPrefix(name, "GIT_"), strings.HasPrefix(name, "GCM_"),
			strings.HasSuffix(name, "_PROXY"), name == "SSLKEYLOGFILE", name == "NETRC", name == "CURL_SSL_BACKEND":
			continue
		default:
			env = append(env, entry)
		}
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:file", "NETRC="+os.DevNull)
	settings := [][2]string{
		{"safe.directory", "*"},
		{"core.askPass", ""},
		{"core.hooksPath", os.DevNull},
		{"credential.helper", ""},
		{"http.sslVerify", "true"},
		{"http.followRedirects", "false"},
		{"http.proxy", ""},
		{"http.extraHeader", ""},
		{"http." + m.httpsURL + ".extraHeader", "Authorization: " + m.basicAuthorization()},
	}
	for _, raw := range m.rewrites {
		if raw != m.httpsURL {
			settings = append(settings, [2]string{"url." + m.httpsURL + ".insteadOf", raw})
		}
	}
	for idx, kv := range settings {
		i := strconv.Itoa(idx)
		env = append(env, "GIT_CONFIG_KEY_"+i+"="+kv[0], "GIT_CONFIG_VALUE_"+i+"="+kv[1])
	}
	return append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(settings)))
}

func redactManagedGitOutput(ctx context.Context, out []byte) []byte {
	if managed := managedGitFrom(ctx); managed != nil {
		out = bytes.ReplaceAll(out, []byte(managed.token), []byte("[redacted]"))
		out = bytes.ReplaceAll(out, []byte(managed.basicAuthorization()), []byte("[redacted]"))
	}
	return out
}

// bindManagedGitOrigin verifies raw and rewritten fetch origins. Secondary
// remotes and external filters are excluded during the authenticated request:
// a lazy fetch and a checkout filter would otherwise inherit its environment.
func bindManagedGitOrigin(ctx context.Context, repoPath string) (context.Context, error) {
	managed := managedGitFrom(ctx)
	if managed == nil {
		return ctx, nil
	}
	raw, err := runGitOutputContext(ctx, "-C", repoPath, "config", "--null", "--get-all", "remote.origin.url")
	origin := strings.TrimSuffix(string(raw), "\x00")
	if err != nil || githubHTTPS(origin) != managed.httpsURL {
		return ctx, fmt.Errorf("registered origin: %w", errUnsafeManagedRemote)
	}

	settings, err := runGitOutputContext(ctx, "-C", repoPath, "config", "--null", "--show-scope", "--name-only", "--list")
	if err != nil {
		return ctx, fmt.Errorf("read configuration: %w", errUnsafeManagedRemote)
	}
	fields := strings.Split(strings.TrimSuffix(string(settings), "\x00"), "\x00")
	if len(fields)%2 != 0 {
		return ctx, fmt.Errorf("parse configuration: %w", errUnsafeManagedRemote)
	}
	for i := 0; i < len(fields); i += 2 {
		scope, key := fields[i], fields[i+1]
		if scope != "local" && scope != "worktree" {
			continue
		}
		switch {
		case strings.HasPrefix(key, "remote.") && !strings.HasPrefix(key, "remote.origin."),
			key == "remote.origin.proxy", key == "remote.origin.proxyauthmethod", key == "remote.origin.vcs",
			strings.HasPrefix(key, "filter."),
			strings.HasPrefix(key, "http.") && managedLocalHTTPOverride(key):
			return ctx, fmt.Errorf("local Git configuration: %w", errUnsafeManagedRemote)
		}
	}

	bound := *managed
	// Inspect repository rewrites before applying the request's exact rewrite.
	// A competing equal-length rule can otherwise be masked by Git's ordering.
	unrewritten := *managed
	unrewritten.rewrites = nil
	baseline := context.WithValue(ctx, managedGitKey{}, &unrewritten)
	existing, err := runGitOutputContext(baseline, "-C", repoPath, "remote", "get-url", "--all", "origin")
	effectiveOrigin := strings.TrimSpace(string(existing))
	if err != nil || (effectiveOrigin != origin && effectiveOrigin != bound.httpsURL) {
		return ctx, fmt.Errorf("existing origin rewrite: %w", errUnsafeManagedRemote)
	}
	if origin != bound.registered && origin != bound.httpsURL {
		bound.rewrites = append(append([]string(nil), bound.rewrites...), origin)
	}
	ctx = context.WithValue(ctx, managedGitKey{}, &bound)
	effective, err := runGitOutputContext(ctx, "-C", repoPath, "remote", "get-url", "--all", "origin")
	if err != nil || strings.TrimSpace(string(effective)) != bound.httpsURL {
		return ctx, fmt.Errorf("effective origin: %w", errUnsafeManagedRemote)
	}
	return ctx, nil
}

func managedLocalHTTPOverride(key string) bool {
	// Generic options can be reset by the command environment. More specific
	// URL options would take precedence even from a lower configuration scope.
	name := key[strings.LastIndexByte(key, '.')+1:]
	switch name {
	case "extraheader", "sslverify", "followredirects", "proxy":
		return key != "http."+name
	case "sslcert", "sslkey", "cookiefile", "savecookies", "delegation", "emptyauth", "proactiveauth":
		return true
	default:
		return false
	}
}

func refreshOriginHead(ctx context.Context, path string) error {
	if out, err := runGitCombinedOutputContext(ctx, "-C", path, "remote", "set-head", "origin", "--auto"); err != nil && managedGitFrom(ctx) != nil {
		return fmt.Errorf("verify managed remote HEAD: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}
