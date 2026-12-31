// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/forge/github"
)

func generateTestRSAKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

type fakeCloneGitHub struct {
	srv *httptest.Server

	mu     sync.Mutex
	minted []int64
	perms  []github.Permissions
}

func newFakeCloneGitHub(t *testing.T) *fakeCloneGitHub {
	t.Helper()
	f := &fakeCloneGitHub{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var installID int64
		if _, err := fmt.Sscanf(r.URL.Path, "/app/installations/%d/access_tokens", &installID); err != nil {
			t.Errorf("unexpected clone GitHub API path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body struct {
			Permissions github.Permissions `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode access_tokens body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.minted = append(f.minted, installID)
		f.perms = append(f.perms, body.Permissions)
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"token":"tok-inst-%d","expires_at":"2099-01-01T00:00:00Z"}`, installID)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCloneGitHub) observed() ([]int64, []github.Permissions) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int64, len(f.minted))
	copy(ids, f.minted)
	ps := make([]github.Permissions, len(f.perms))
	copy(ps, f.perms)
	return ids, ps
}

func TestBuildGitOpsDifferMultiOrgCloneRouting(t *testing.T) {
	t.Setenv("TEST_CLONE_APP_KEY", generateTestRSAKeyPEM(t))
	cloneGH := newFakeCloneGitHub(t)

	// Configure a separate forge GitHub API server that must never be touched
	// when gitops.clone.github_app is configured.
	var forgeHits atomic.Int32
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forgeHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(forgeSrv.Close)

	remote := newRecordingRemote(t)
	cfg := forgeConfigured(t)
	cfg.Forge.GitHubAPIURL = forgeSrv.URL
	cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
		AppID:         900,
		PrivateKeyEnv: "TEST_CLONE_APP_KEY",
		APIURL:        cloneGH.srv.URL,
		GitHost:       remote.host(t),
		Installations: []config.GitOpsCloneInstallation{
			{Owner: "org-a", InstallationID: 101},
			{Owner: "org-b", InstallationID: 202},
		},
	}

	d := buildGitOpsDiffer(cfg, discardLog())
	if d.TokenSource == nil {
		t.Fatal("expected non-nil TokenSource for gitops.clone.github_app")
	}
	if d.TokenHost != remote.host(t) || d.SSHRewriteHost != remote.host(t) {
		t.Fatalf("TokenHost=%q SSHRewriteHost=%q, want %q", d.TokenHost, d.SSHRewriteHost, remote.host(t))
	}

	cases := []struct {
		name      string
		clonePath string
		wantTok   string
	}{
		{"org-a routes to installation 101", "/org-a/repo.git", "tok-inst-101"},
		{"org-b routes to installation 202", "/org-b/repo.git", "tok-inst-202"},
		{"case-insensitive owner Org-A routes to installation 101", "/Org-A/repo.git", "tok-inst-101"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remote.mu.Lock()
			remote.hits, remote.saw, remote.token = 0, false, ""
			remote.mu.Unlock()

			if _, err := d.Remote(context.Background(), remote.srv.URL+tc.clonePath, "a", "b", ""); err == nil {
				t.Fatal("want clone error from 404 stub remote, got nil")
			}
			hits, saw, tok := remote.observed()
			if hits == 0 {
				t.Fatal("no request reached stub remote")
			}
			if !saw || tok != tc.wantTok {
				t.Fatalf("remote saw auth=%v token=%q, want %q", saw, tok, tc.wantTok)
			}
		})
	}

	// Verify SSH URL rewritten to HTTPS routes to the right installation.
	t.Run("SSH URL rewritten to HTTPS routes to matching installation", func(t *testing.T) {
		sshGH := newFakeCloneGitHub(t)
		sshCfg := forgeConfigured(t)
		sshCfg.Forge.GitHubAPIURL = forgeSrv.URL
		sshCfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
			AppID:         900,
			PrivateKeyEnv: "TEST_CLONE_APP_KEY",
			APIURL:        sshGH.srv.URL,
			GitHost:       "clone.invalid",
			Installations: []config.GitOpsCloneInstallation{
				{Owner: "org-a", InstallationID: 101},
				{Owner: "org-b", InstallationID: 202},
			},
		}
		sd := buildGitOpsDiffer(sshCfg, discardLog())
		if _, err := sd.Remote(context.Background(), "git@clone.invalid:Org-B/gitops.git", "a", "b", ""); err == nil {
			t.Fatal("want clone error from .invalid host, got nil")
		}
		ids, perms := sshGH.observed()
		if len(ids) != 1 || ids[0] != 202 {
			t.Fatalf("minted installations = %v, want [202]", ids)
		}
		if !maps.Equal(perms[0], github.CloneRead) {
			t.Fatalf("minted permissions = %v, want %v", perms[0], github.CloneRead)
		}
	})

	_, perms := cloneGH.observed()
	for i, p := range perms {
		if !maps.Equal(p, github.CloneRead) {
			t.Fatalf("mint[%d] permissions = %v, want %v", i, p, github.CloneRead)
		}
	}
	if n := forgeHits.Load(); n != 0 {
		t.Fatalf("forge API was hit %d times, want 0 when gitops.clone.github_app is configured", n)
	}
}

func TestBuildGitOpsDifferUnlistedOrgClonesAnonymously(t *testing.T) {
	t.Setenv("TEST_CLONE_APP_KEY", generateTestRSAKeyPEM(t))
	cloneGH := newFakeCloneGitHub(t)

	var forgeHits atomic.Int32
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forgeHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(forgeSrv.Close)

	remote := newRecordingRemote(t)
	cfg := forgeConfigured(t)
	cfg.Forge.GitHubAPIURL = forgeSrv.URL
	cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
		AppID:         900,
		PrivateKeyEnv: "TEST_CLONE_APP_KEY",
		APIURL:        cloneGH.srv.URL,
		GitHost:       remote.host(t),
		Installations: []config.GitOpsCloneInstallation{
			{Owner: "org-a", InstallationID: 101},
			{Owner: "org-b", InstallationID: 202},
		},
	}

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	d := buildGitOpsDiffer(cfg, log)

	tok, err := d.TokenSource(context.Background(), remote.srv.URL+"/org-c/repo.git")
	if err != nil || tok != "" {
		t.Fatalf("unlisted org TokenSource = (%q, %v), want (\"\", nil)", tok, err)
	}
	if _, err := d.Remote(context.Background(), remote.srv.URL+"/org-c/repo.git", "a", "b", ""); err == nil {
		t.Fatal("want clone error from 404 stub remote, got nil")
	}

	hits, saw, gotTok := remote.observed()
	if hits == 0 {
		t.Fatal("no request reached stub remote")
	}
	if saw {
		t.Fatalf("unlisted org sent basic auth token %q, want anonymous clone", gotTok)
	}
	if ids, _ := cloneGH.observed(); len(ids) != 0 {
		t.Fatalf("clone GitHub App minted %v for unlisted org, want none", ids)
	}
	if n := forgeHits.Load(); n != 0 {
		t.Fatalf("forge API hit %d times for unlisted org, want 0", n)
	}
	if !strings.Contains(logBuf.String(), "org-c") || !strings.Contains(logBuf.String(), remote.host(t)) {
		t.Fatalf("expected warning log naming owner org-c and host %s, got:\n%s", remote.host(t), logBuf.String())
	}
}

func TestBuildGitOpsDifferCloneAppOffHostNeverMints(t *testing.T) {
	t.Setenv("TEST_CLONE_APP_KEY", generateTestRSAKeyPEM(t))
	cloneGH := newFakeCloneGitHub(t)

	foreign := newRecordingRemote(t)
	cfg := &config.Config{}
	cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
		AppID:         900,
		PrivateKeyEnv: "TEST_CLONE_APP_KEY",
		APIURL:        cloneGH.srv.URL,
		GitHost:       "github.com",
		Installations: []config.GitOpsCloneInstallation{
			{Owner: "org-a", InstallationID: 101},
		},
	}

	d := buildGitOpsDiffer(cfg, discardLog())
	if d.TokenSource == nil || d.TokenHost != "github.com" {
		t.Fatalf("TokenSource=%v TokenHost=%q, want non-nil TokenSource and github.com", d.TokenSource != nil, d.TokenHost)
	}
	d.TokenOverHTTP = true // only host confinement may withhold here

	if _, err := d.Remote(context.Background(), foreign.srv.URL+"/org-a/repo.git", "a", "b", ""); err == nil {
		t.Fatal("want clone error from 404 stub remote, got nil")
	}
	hits, saw, gotTok := foreign.observed()
	if hits == 0 {
		t.Fatal("no request reached foreign remote")
	}
	if saw {
		t.Fatalf("off-host clone carried basic auth token %q", gotTok)
	}
	if ids, _ := cloneGH.observed(); len(ids) != 0 {
		t.Fatalf("off-host URL minted clone App token for installations %v, want none", ids)
	}
}

func TestBuildGitOpsDifferCloneAppInvalidOrMissingKeyFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		keyVal string
	}{
		{"missing private key env", ""},
		{"invalid PEM in private key env", "not-a-valid-pem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_BAD_CLONE_KEY", tc.keyVal)

			var forgeHits atomic.Int32
			forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				forgeHits.Add(1)
				_, _ = w.Write([]byte(`{"token":"forge-secret","expires_at":"2099-01-01T00:00:00Z"}`))
			}))
			t.Cleanup(forgeSrv.Close)

			cfg := forgeConfigured(t)
			cfg.Forge.GitHubAPIURL = forgeSrv.URL
			cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
				AppID:         900,
				PrivateKeyEnv: "TEST_BAD_CLONE_KEY",
				GitHost:       "clone.invalid",
				Installations: []config.GitOpsCloneInstallation{
					{Owner: "org-a", InstallationID: 101},
				},
			}

			d := buildGitOpsDiffer(cfg, discardLog())
			if d.TokenSource == nil {
				t.Fatal("TokenSource must not be nil when gitops.clone.github_app fails closed")
			}
			tok, err := d.TokenSource(context.Background(), "https://clone.invalid/org-a/repo.git")
			if err == nil || tok != "" {
				t.Fatalf("TokenSource = (%q, %v), want error and empty token", tok, err)
			}
			if _, rerr := d.Remote(context.Background(), "https://clone.invalid/org-a/repo.git", "a", "b", ""); rerr == nil || !strings.Contains(rerr.Error(), "clone auth token") {
				t.Fatalf("Remote err = %v, want clone auth token failure", rerr)
			}
			if n := forgeHits.Load(); n != 0 {
				t.Fatalf("forge API was hit %d times — must NEVER fall back to forge when gitops.clone.github_app is configured", n)
			}
		})
	}
}

func TestBuildGitOpsDifferFallsBackToForgeWhenCloneAppUnset(t *testing.T) {
	cfg, g := forgeConfigured(t), &scopedGitHub{}
	g.start(t, cfg)
	cfg.GitOps.Clone.GitHubApp = nil

	d := buildGitOpsDiffer(cfg, discardLog())
	if d.TokenSource == nil {
		t.Fatal("expected forge fallback TokenSource")
	}
	if _, err := d.TokenSource(context.Background(), "https://github.com/acme/gitops.git"); err != nil {
		t.Fatalf("TokenSource fallback failed: %v", err)
	}
	if len(g.tokens) != 1 || !g.tokens[0].is(github.CloneRead) {
		t.Fatalf("forge tokens = %+v, want 1 CloneRead token", g.tokens)
	}
}

func TestForgePathsIgnoreGitOpsCloneApp(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TEST_CLONE_APP_ONLY_KEY", generateTestRSAKeyPEM(t))

	var cloneHits atomic.Int32
	cloneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloneHits.Add(1)
		t.Errorf("clone GitHub App API was unexpectedly called by a forge path: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(cloneSrv.Close)

	cfg, g := forgeConfigured(t), &scopedGitHub{}
	g.start(t, cfg)
	cfg.SourceRepos.Allow = []string{"github.com/acme/*"}
	cfg.Actions.RevertPR = config.RevertPRPolicy{Enabled: true, ReuseForgeCredentials: true}
	cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
		AppID:         999,
		PrivateKeyEnv: "TEST_CLONE_APP_ONLY_KEY",
		APIURL:        cloneSrv.URL,
		GitHost:       "github.com",
		Installations: []config.GitOpsCloneInstallation{
			{Owner: "acme", InstallationID: 555},
		},
	}

	if _, err := BuildForgeTokenSource(cfg, discardLog())(ctx); err != nil {
		t.Fatalf("BuildForgeTokenSource: %v", err)
	}
	if _, err := BuildCloneTokenSource(cfg, discardLog())(ctx); err != nil {
		t.Fatalf("BuildCloneTokenSource: %v", err)
	}
	if _, err := buildGitHubClient(cfg, discardLog()).IsPROpen(ctx, 7); err != nil {
		t.Fatalf("buildGitHubClient.IsPROpen: %v", err)
	}
	readRevertBranch(t, cfg)

	sd := sourceDifferFrom(t, appendSourceDiffTool(cfg, nil, discardLog()))
	if _, err := sd.TokenSource(ctx, "https://github.com/acme/app.git"); err != nil {
		t.Fatalf("source_diff TokenSource: %v", err)
	}

	if n := cloneHits.Load(); n != 0 {
		t.Fatalf("clone GitHub App API hit %d times from forge/source_diff paths, want 0", n)
	}
}

func TestGitOpsCloneGitHost(t *testing.T) {
	for _, tc := range []struct {
		name string
		ga   *config.GitOpsCloneGitHubApp
		want string
	}{
		{
			name: "default github.com when api_url and git_host empty",
			ga:   &config.GitOpsCloneGitHubApp{},
			want: "github.com",
		},
		{
			name: "public api.github.com maps to github.com",
			ga:   &config.GitOpsCloneGitHubApp{APIURL: "https://api.github.com"},
			want: "github.com",
		},
		{
			name: "GHES api_url derives host",
			ga:   &config.GitOpsCloneGitHubApp{APIURL: "https://GHE.Example.COM/api/v3"},
			want: "ghe.example.com",
		},
		{
			name: "explicit git_host overrides api_url",
			ga: &config.GitOpsCloneGitHubApp{
				APIURL:  "https://api.ghe.example.com",
				GitHost: "  GHE.Example.COM  ",
			},
			want: "ghe.example.com",
		},
		{
			name: "non-ASCII git_host is not folded to ASCII",
			ga:   &config.GitOpsCloneGitHubApp{GitHost: "g" + dottedCapitalI + "thub.com"},
			want: "g" + dottedCapitalI + "thub.com",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gitOpsCloneGitHost(tc.ga); got != tc.want {
				t.Fatalf("gitOpsCloneGitHost() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildGitOpsDifferCloneURLEdgeCases(t *testing.T) {
	t.Setenv("TEST_CLONE_EDGE_KEY", generateTestRSAKeyPEM(t))
	cloneGH := newFakeCloneGitHub(t)

	cfg := &config.Config{}
	cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
		AppID:         900,
		PrivateKeyEnv: "TEST_CLONE_EDGE_KEY",
		APIURL:        cloneGH.srv.URL,
		GitHost:       "github.com",
		Installations: []config.GitOpsCloneInstallation{
			{Owner: "org-i", InstallationID: 101},
			{Owner: "org-b", InstallationID: 202},
		},
	}

	d := buildGitOpsDiffer(cfg, discardLog())

	// Valid URL shapes that MUST resolve to their owner's installation.
	for _, tc := range []struct {
		name     string
		cloneURL string
		wantTok  string
	}{
		{"explicit port 443", "https://github.com:443/org-i/repo.git", "tok-inst-101"},
		{"uppercase host and mixed-case owner", "https://GITHUB.COM/Org-I/repo.git", "tok-inst-101"},
		{"userinfo on matching host", "https://git:unused@github.com/org-b/repo.git", "tok-inst-202"},
	} {
		t.Run("valid "+tc.name, func(t *testing.T) {
			tok, err := d.TokenSource(context.Background(), tc.cloneURL)
			if err != nil || tok != tc.wantTok {
				t.Fatalf("TokenSource(%q) = (%q, %v), want (%q, nil)", tc.cloneURL, tok, err, tc.wantTok)
			}
		})
	}

	// Hostile or malformed URLs that MUST NOT mint any installation token.
	for _, tc := range []struct {
		name     string
		cloneURL string
	}{
		{"dotdot path traversal from org-i to org-b", "https://github.com/org-i/../org-b/repo.git"},
		{"percent-encoded dotdot traversal", "https://github.com/org-i/%2e%2e/org-b/repo.git"},
		{"percent-encoded slash in owner", "https://github.com/org-i%2fother/repo.git"},
		{"dot segment before owner", "https://github.com/./org-i/repo.git"},
		{"single path segment without repo", "https://github.com/org-i"},
		{"empty path", "https://github.com/"},
		{"local filesystem path", "/org-i/repo.git"},
		{"non-ASCII homoglyph owner U+0130 must not fold to org-i", "https://github.com/org-" + dottedCapitalI + "/repo.git"},
	} {
		t.Run("refused "+tc.name, func(t *testing.T) {
			tok, err := d.TokenSource(context.Background(), tc.cloneURL)
			if err != nil || tok != "" {
				t.Fatalf("TokenSource(%q) = (%q, %v), want (\"\", nil)", tc.cloneURL, tok, err)
			}
		})
	}

	// ssh:// scheme URLs (with and without explicit SSH port) and uppercase host
	// scp URLs rewrite to HTTPS and route to the right installation.
	for _, rawSSH := range []string{
		"ssh://git@clone.invalid/Org-B/repo.git",
		"ssh://git@clone.invalid:22/Org-B/repo.git",
		"git@CLONE.INVALID:Org-B/repo.git",
	} {
		t.Run("ssh rewrite "+rawSSH, func(t *testing.T) {
			sshGH := newFakeCloneGitHub(t)
			sshCfg := &config.Config{}
			sshCfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
				AppID:         900,
				PrivateKeyEnv: "TEST_CLONE_EDGE_KEY",
				APIURL:        sshGH.srv.URL,
				GitHost:       "clone.invalid",
				Installations: []config.GitOpsCloneInstallation{
					{Owner: "org-i", InstallationID: 101},
					{Owner: "org-b", InstallationID: 202},
				},
			}
			sd := buildGitOpsDiffer(sshCfg, discardLog())
			if _, err := sd.Remote(context.Background(), rawSSH, "a", "b", ""); err == nil {
				t.Fatal("want clone error from .invalid host, got nil")
			}
			ids, _ := sshGH.observed()
			if len(ids) != 1 || ids[0] != 202 {
				t.Fatalf("minted installations = %v, want [202]", ids)
			}
		})
	}

	// Userinfo lookalike host (https://github.com@evil.invalid/org-i/repo.git)
	// must be treated as off-host and never mint a token.
	t.Run("userinfo lookalike host never mints", func(t *testing.T) {
		lookGH := newFakeCloneGitHub(t)
		lookCfg := &config.Config{}
		lookCfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
			AppID:         900,
			PrivateKeyEnv: "TEST_CLONE_EDGE_KEY",
			APIURL:        lookGH.srv.URL,
			GitHost:       "github.com",
			Installations: []config.GitOpsCloneInstallation{
				{Owner: "org-i", InstallationID: 101},
			},
		}
		ld := buildGitOpsDiffer(lookCfg, discardLog())
		if _, err := ld.Remote(context.Background(), "https://github.com@evil.invalid/org-i/repo.git", "a", "b", ""); err == nil {
			t.Fatal("want clone error from .invalid host, got nil")
		}
		if ids, _ := lookGH.observed(); len(ids) != 0 {
			t.Fatalf("userinfo lookalike host minted installations %v, want none", ids)
		}
	})
}

func TestBuildGitOpsDifferPastedSecretNotLoggedOrReturned(t *testing.T) {
	const fakeSecret = "-----BEGIN RSA PRIVATE KEY-----super-secret-body-----END RSA PRIVATE KEY-----"
	cfg := &config.Config{}
	cfg.GitOps.Clone.GitHubApp = &config.GitOpsCloneGitHubApp{
		AppID:         900,
		PrivateKeyEnv: fakeSecret,
		GitHost:       "clone.invalid",
		Installations: []config.GitOpsCloneInstallation{
			{Owner: "org-a", InstallationID: 101},
		},
	}

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	d := buildGitOpsDiffer(cfg, log)
	_, err := d.TokenSource(context.Background(), "https://clone.invalid/org-a/repo.git")
	if err == nil {
		t.Fatal("want fail-closed error, got nil")
	}
	if strings.Contains(err.Error(), "super-secret-body") || strings.Contains(logBuf.String(), "super-secret-body") {
		t.Fatalf("pasted private_key_env secret leaked in err=%q or log=%q", err.Error(), logBuf.String())
	}
}
