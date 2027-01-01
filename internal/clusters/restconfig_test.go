// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/config"
)

type fakeAPIServer struct {
	server *httptest.Server
	pki    testPKI

	mu        sync.Mutex
	lastAuth  string
	lastAgent string
}

func startFakeAPIServer(t *testing.T, dnsName string, handler http.HandlerFunc) *fakeAPIServer {
	t.Helper()

	pki := newTestPKI(t, dnsName)
	f := &fakeAPIServer{pki: pki}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.lastAuth = r.Header.Get("Authorization")
		f.lastAgent = r.Header.Get("User-Agent")
		f.mu.Unlock()

		if handler != nil {
			handler(w, r)
			return
		}
		if r.URL.Path == "/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"major":"1","minor":"35","gitVersion":"v1.35.0"}`))
			return
		}
		http.NotFound(w, r)
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.leafCert},
		MinVersion:   tls.VersionTLS12,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	f.server = srv
	return f
}

func (f *fakeAPIServer) authHeader() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastAuth
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp file %s: %v", name, err)
	}
	return p
}

func TestRestConfigVerifiesAgainstTLSServerName(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t, "api.example.net", nil)
	tokFile := writeTempFile(t, "token", "t0k3n")

	entry := config.ClusterEntry{
		Name:          "prod-a",
		Server:        api.server.URL,
		TLSServerName: "api.example.net",
		CAData:        string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type:      config.ClusterAuthBearerTokenFile,
			TokenFile: tokFile,
		},
	}

	cfg, err := RestConfig(entry, Sources{UserAgent: "runlore/test"})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig() error = %v", err)
	}

	ver, err := cs.Discovery().ServerVersion()
	if err != nil {
		t.Fatalf("ServerVersion() error = %v", err)
	}
	if ver.Major != "1" || ver.Minor != "35" {
		t.Errorf("ServerVersion() = %s.%s, want 1.35", ver.Major, ver.Minor)
	}
	if got := api.authHeader(); got != "Bearer t0k3n" {
		t.Errorf("Authorization header = %q, want %q", got, "Bearer t0k3n")
	}
}

func TestRestConfigFailsWithoutTLSServerName(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t, "api.example.net", nil)
	tokFile := writeTempFile(t, "token", "t0k3n")

	entry := config.ClusterEntry{
		Name:   "prod-a",
		Server: api.server.URL,
		CAData: string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type:      config.ClusterAuthBearerTokenFile,
			TokenFile: tokFile,
		},
	}

	cfg, err := RestConfig(entry, Sources{})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig() error = %v", err)
	}

	_, err = cs.Discovery().ServerVersion()
	if err == nil {
		t.Fatal("ServerVersion() error = nil, want x509 hostname mismatch error")
	}
	var hostErr x509.HostnameError
	if !errors.As(err, &hostErr) {
		t.Fatalf("ServerVersion() error = %T (%v), want x509.HostnameError", err, err)
	}
}

func TestRestConfigEKSSendsToken(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t, "api.example.net", nil)
	roles := NewRoleCache(aws.Config{Region: "us-east-1"}, "runlore-test", (&fakeSTS{}).factory)
	presigner := &fakePresigner{
		url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=sig",
	}

	entry := config.ClusterEntry{
		Name:          "prod-a",
		Server:        api.server.URL,
		TLSServerName: "api.example.net",
		CAData:        string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type: config.ClusterAuthEKS,
		},
		Cloud: &config.Cloud{
			Provider:    config.CloudAWS,
			Region:      "eu-central-1",
			ClusterName: "prod-a-eks",
			RoleARN:     "arn:aws:iam::111122223333:role/runlore",
		},
	}

	cfg, err := RestConfig(entry, Sources{
		Roles:     roles,
		UserAgent: "runlore/test",
		Presign:   func(aws.Config) Presigner { return presigner },
	})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}

	// Verify callers can chain additional transport wrappers (e.g. circuit breaker)
	// via cfg.Wrap without losing the EKS token or redirect guard.
	var outerWrapped atomic.Bool
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			outerWrapped.Store(true)
			return rt.RoundTrip(req)
		})
	})

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig() error = %v", err)
	}

	if _, err := cs.Discovery().ServerVersion(); err != nil {
		t.Fatalf("ServerVersion() error = %v", err)
	}

	got := api.authHeader()
	if !strings.HasPrefix(got, "Bearer k8s-aws-v1.") {
		t.Errorf("Authorization header = %q, want prefix %q", got, "Bearer k8s-aws-v1.")
	}
	if !outerWrapped.Load() {
		t.Errorf("additional cfg.Wrap wrapper was not invoked")
	}
}

func TestRestConfigEKSResetsTokenOn401(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		seenTokens []string
	)
	api := startFakeAPIServer(t, "api.example.net", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenTokens = append(seenTokens, r.Header.Get("Authorization"))
		call := len(seenTokens)
		mu.Unlock()
		if call == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"Unauthorized","reason":"Unauthorized","code":401}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"31","gitVersion":"v1.31.0"}`))
	}))

	roles := NewRoleCache(aws.Config{Region: "us-east-1"}, "runlore-test", (&fakeSTS{}).factory)
	var mintCount atomic.Int64
	presigner := &countingPresigner{
		fn: func() string {
			n := mintCount.Add(1)
			return fmt.Sprintf("https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=sig-%d", n)
		},
	}

	entry := config.ClusterEntry{
		Name:          "prod-a",
		Server:        api.server.URL,
		TLSServerName: "api.example.net",
		CAData:        string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type: config.ClusterAuthEKS,
		},
		Cloud: &config.Cloud{
			Provider:    config.CloudAWS,
			Region:      "eu-central-1",
			ClusterName: "prod-a-eks",
			RoleARN:     "arn:aws:iam::111122223333:role/runlore",
		},
	}

	cfg, err := RestConfig(entry, Sources{
		Roles:     roles,
		UserAgent: "runlore/test",
		Presign:   func(aws.Config) Presigner { return presigner },
	})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig() error = %v", err)
	}

	// Request 1 succeeds and caches token 1.
	if _, err := cs.Discovery().ServerVersion(); err != nil {
		t.Fatalf("first ServerVersion() error = %v", err)
	}
	// Ensure request 2's RoundTrip start timestamp is strictly after token 1's
	// mint timestamp so client-go's ResetTokenOlderThan(start) resets it.
	time.Sleep(2 * time.Millisecond)

	// Request 2 returns 401 Unauthorized, which must reset the cached token.
	if _, err := cs.Discovery().ServerVersion(); err == nil {
		t.Fatal("second ServerVersion() succeeded, want 401 Unauthorized")
	}

	// Request 3 must mint a fresh token instead of reusing the rejected one.
	if _, err := cs.Discovery().ServerVersion(); err != nil {
		t.Fatalf("third ServerVersion() error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 3 {
		t.Fatalf("server saw %d requests, want 3", len(seenTokens))
	}
	if seenTokens[0] != seenTokens[1] {
		t.Fatalf("expected request 2 to use cached token 1 (%q vs %q)", seenTokens[0], seenTokens[1])
	}
	if seenTokens[2] == seenTokens[1] {
		t.Fatalf("third request after 401 reused the same cached token %q instead of resetting and minting a fresh one", seenTokens[1])
	}
}

type countingPresigner struct {
	fn func() string
}

func (c *countingPresigner) PresignGetCallerIdentity(_ context.Context, _ string) (string, error) {
	return c.fn(), nil
}

func TestRestConfigEKS401ResetsCredentialsAndAvoidsThunderingHerd(t *testing.T) {
	t.Parallel()

	const staleWorkers = 4

	staleInFlight := make(chan struct{}, staleWorkers)
	releaseStale401s := make(chan struct{})
	var rejectSession1 atomic.Bool

	api := startFakeAPIServer(t, "api.example.net", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		sess, err := parseEKSBearerSessionToken(bearer)
		if err != nil {
			t.Errorf("parseEKSBearerSessionToken: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if rejectSession1.Load() && sess == "session-1" {
			// Hold concurrent stale requests if requested via header so their
			// 401 responses arrive AFTER a fresher session-2 token is cached.
			if r.Header.Get("X-Hold-Stale") == "1" {
				staleInFlight <- struct{}{}
				<-releaseStale401s
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"Unauthorized","reason":"Unauthorized","code":401}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"31","gitVersion":"v1.31.0"}`))
	}))

	fake := &clockFakeSTS{
		now:      time.Now,
		lifetime: time.Hour,
	}
	roles := NewRoleCache(aws.Config{Region: "us-east-1"}, "runlore-test", fake.factory)

	entry := config.ClusterEntry{
		Name:          "prod-a",
		Server:        api.server.URL,
		TLSServerName: "api.example.net",
		CAData:        string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type: config.ClusterAuthEKS,
		},
		Cloud: &config.Cloud{
			Provider:    config.CloudAWS,
			Region:      "eu-central-1",
			ClusterName: "prod-a-eks",
			RoleARN:     "arn:aws:iam::111122223333:role/runlore",
		},
	}

	// Use the default NewSTSPresigner (Presign == nil) to exercise real
	// RoleCache + CredentialsCache invalidation through client-go transport.
	cfg, err := RestConfig(entry, Sources{
		Roles:     roles,
		UserAgent: "runlore/test",
	})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}

	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatalf("rest.HTTPClientFor() error = %v", err)
	}

	doVersion := func(holdStale bool) (int, error) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, api.server.URL+"/version", nil)
		if err != nil {
			return 0, err
		}
		if holdStale {
			req.Header.Set("X-Hold-Stale", "1")
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}

	// Request 1 succeeds using AssumeRole #1 (session-1).
	if code, err := doVersion(false); err != nil || code != http.StatusOK {
		t.Fatalf("initial request = (%d, %v), want (200, nil)", code, err)
	}
	if got := fake.callCount(); got != 1 {
		t.Fatalf("AssumeRole calls after request 1 = %d, want 1", got)
	}
	if got := decodeEKSBearerSessionToken(t, strings.TrimPrefix(api.authHeader(), "Bearer ")); got != "session-1" {
		t.Fatalf("initial session = %q, want session-1", got)
	}

	// Advance past token 1's cachedAt timestamp, then reject session-1.
	time.Sleep(2 * time.Millisecond)
	rejectSession1.Store(true)

	// Start concurrent requests that all pick up cached session-1 before reset.
	var wg sync.WaitGroup
	for range staleWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, err := doVersion(true); err != nil || code != http.StatusUnauthorized {
				t.Errorf("concurrent stale request = (%d, %v), want (401, nil)", code, err)
			}
		}()
	}
	for range staleWorkers {
		<-staleInFlight
	}

	// One unheld request gets 401 and resets both the bearer token AND
	// RoleCache's CredentialsCache.
	if code, err := doVersion(false); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("triggering 401 request = (%d, %v), want (401, nil)", code, err)
	}

	// Next request mints fresh credentials (AssumeRole #2, session-2) and succeeds.
	if code, err := doVersion(false); err != nil || code != http.StatusOK {
		t.Fatalf("post-401 recovery request = (%d, %v), want (200, nil)", code, err)
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("AssumeRole calls after 401 recovery = %d, want 2", got)
	}
	if got := decodeEKSBearerSessionToken(t, strings.TrimPrefix(api.authHeader(), "Bearer ")); got != "session-2" {
		t.Fatalf("recovered session = %q, want session-2", got)
	}

	// Release the concurrent stale 401 responses. Because those requests started
	// before session-2 was minted, they must NOT reset session-2 or trigger a
	// thundering herd of AssumeRole refreshes.
	close(releaseStale401s)
	wg.Wait()

	if code, err := doVersion(false); err != nil || code != http.StatusOK {
		t.Fatalf("post-stale-401 request = (%d, %v), want (200, nil)", code, err)
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("AssumeRole calls after concurrent stale 401s = %d, want 2 (no thundering herd)", got)
	}
	if got := decodeEKSBearerSessionToken(t, strings.TrimPrefix(api.authHeader(), "Bearer ")); got != "session-2" {
		t.Fatalf("session after concurrent stale 401s = %q, want session-2", got)
	}
}

func TestRestConfigRefusesExecKubeconfig(t *testing.T) {
	t.Parallel()

	kc := `apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: ctx
  context:
    cluster: c
    user: u
users:
- name: u
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: /usr/bin/aws
`
	path := writeTempFile(t, "kubeconfig", kc)

	cfg, err := RestConfig(config.ClusterEntry{
		Name: "prod-a",
		Auth: config.ClusterAuth{
			Type:       config.ClusterAuthKubeconfig,
			Kubeconfig: config.ClusterKubeconfig{Path: path},
		},
	}, Sources{})

	if err == nil {
		t.Fatal("RestConfig() error = nil, want exec refusal")
	}
	if cfg != nil {
		t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
	}
	if !strings.Contains(err.Error(), `context "ctx" uses exec`) {
		t.Errorf("error = %q, want substring %q", err.Error(), `context "ctx" uses exec`)
	}
}

func TestRestConfigRefusesAuthProvider(t *testing.T) {
	t.Parallel()

	kc := `apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: ctx
  context:
    cluster: c
    user: u
users:
- name: u
  user:
    auth-provider:
      name: gcp
`
	path := writeTempFile(t, "kubeconfig", kc)

	cfg, err := RestConfig(config.ClusterEntry{
		Name: "prod-a",
		Auth: config.ClusterAuth{
			Type:       config.ClusterAuthKubeconfig,
			Kubeconfig: config.ClusterKubeconfig{Path: path},
		},
	}, Sources{})

	if err == nil {
		t.Fatal("RestConfig() error = nil, want auth-provider refusal")
	}
	if cfg != nil {
		t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
	}
	if !strings.Contains(err.Error(), "uses auth-provider") {
		t.Errorf("error = %q, want substring %q", err.Error(), "uses auth-provider")
	}
}

func TestRestConfigRefusesMissingContext(t *testing.T) {
	t.Parallel()

	kc := `apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: ctx
  context:
    cluster: c
    user: u
users:
- name: u
  user:
    token: abc
`
	path := writeTempFile(t, "kubeconfig", kc)

	cfg, err := RestConfig(config.ClusterEntry{
		Name: "prod-a",
		Auth: config.ClusterAuth{
			Type: config.ClusterAuthKubeconfig,
			Kubeconfig: config.ClusterKubeconfig{
				Path:    path,
				Context: "nope",
			},
		},
	}, Sources{})

	if err == nil {
		t.Fatal("RestConfig() error = nil, want missing context error")
	}
	if cfg != nil {
		t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
	}
	if !strings.Contains(err.Error(), `context "nope" not found`) {
		t.Errorf("error = %q, want substring %q", err.Error(), `context "nope" not found`)
	}
}

func TestRestConfigRefusesInsecureKubeconfig(t *testing.T) {
	t.Parallel()

	kc := `apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: insecure-cluster
  cluster:
    server: https://127.0.0.1:6443
    insecure-skip-tls-verify: true
contexts:
- name: ctx
  context:
    cluster: insecure-cluster
    user: u
users:
- name: u
  user:
    token: abc
`
	path := writeTempFile(t, "kubeconfig", kc)

	cfg, err := RestConfig(config.ClusterEntry{
		Name: "prod-a",
		Auth: config.ClusterAuth{
			Type:       config.ClusterAuthKubeconfig,
			Kubeconfig: config.ClusterKubeconfig{Path: path},
		},
	}, Sources{})

	if err == nil {
		t.Fatal("RestConfig() error = nil, want insecure-skip-tls-verify refusal")
	}
	if cfg != nil {
		t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
	}
	if !strings.Contains(err.Error(), "insecure-skip-tls-verify") || !strings.Contains(err.Error(), "insecure-cluster") {
		t.Errorf("error = %q, want mention of insecure-skip-tls-verify and cluster name", err.Error())
	}
}

func TestRestConfigRefusesNonHTTPSKubeconfigServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		server  string
		wantSub string
	}{
		{
			name:    "cleartext http",
			server:  "http://127.0.0.1:6443",
			wantSub: "must be https",
		},
		{
			name:    "empty server",
			server:  "",
			wantSub: "must be https",
		},
		{
			name:    "empty host",
			server:  "https://:6443",
			wantSub: "host must not be empty",
		},
		{
			name:    "non-ASCII host",
			server:  "https://api.münchen.example.net:6443",
			wantSub: "must be ASCII",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			kc := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: c
  cluster:
    server: %q
contexts:
- name: ctx
  context:
    cluster: c
    user: u
users:
- name: u
  user:
    token: secret-token
`, tc.server)
			path := writeTempFile(t, "kubeconfig", kc)

			cfg, err := RestConfig(config.ClusterEntry{
				Name: "prod-a",
				Auth: config.ClusterAuth{
					Type:       config.ClusterAuthKubeconfig,
					Kubeconfig: config.ClusterKubeconfig{Path: path},
				},
			}, Sources{})

			if err == nil {
				t.Fatalf("RestConfig() error = nil, want refusal containing %q", tc.wantSub)
			}
			if cfg != nil {
				t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestRestConfigKubeconfigIgnoresUnusedExecContext(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t, "api.example.net", nil)
	caB64 := base64.StdEncoding.EncodeToString(api.pki.caPEM)
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: bad-exec
clusters:
- name: good-cluster
  cluster:
    server: %s
    tls-server-name: api.example.net
    certificate-authority-data: %s
- name: bad-cluster
  cluster:
    server: https://127.0.0.1:6443
    insecure-skip-tls-verify: true
contexts:
- name: good
  context:
    cluster: good-cluster
    user: good-user
- name: bad-exec
  context:
    cluster: bad-cluster
    user: bad-user
users:
- name: good-user
  user:
    token: kc-token
- name: bad-user
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: /bin/false
`, api.server.URL, caB64)

	path := writeTempFile(t, "kubeconfig", kc)

	cfg, err := RestConfig(config.ClusterEntry{
		Name: "prod-a",
		Auth: config.ClusterAuth{
			Type: config.ClusterAuthKubeconfig,
			Kubeconfig: config.ClusterKubeconfig{
				Path:    path,
				Context: "good",
			},
		},
	}, Sources{UserAgent: "runlore/test"})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig() error = %v", err)
	}
	if _, err := cs.Discovery().ServerVersion(); err != nil {
		t.Fatalf("ServerVersion() error = %v", err)
	}
	if got := api.authHeader(); got != "Bearer kc-token" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer kc-token")
	}
}

func TestRestConfigUnreadableCA(t *testing.T) {
	t.Parallel()

	tokFile := writeTempFile(t, "token", "t0k3n")
	missingCA := filepath.Join(t.TempDir(), "does-not-exist.crt")

	cfg, err := RestConfig(config.ClusterEntry{
		Name:   "prod-a",
		Server: "https://127.0.0.1:6443",
		CAFile: missingCA,
		Auth: config.ClusterAuth{
			Type:      config.ClusterAuthBearerTokenFile,
			TokenFile: tokFile,
		},
	}, Sources{})

	if err == nil {
		t.Fatal("RestConfig() error = nil, want fs.ErrNotExist")
	}
	if cfg != nil {
		t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want wrapped fs.ErrNotExist", err)
	}
}

func TestRestConfigRejectsInvalidCAData(t *testing.T) {
	t.Parallel()

	tokFile := writeTempFile(t, "token", "t0k3n")
	badCAFile := writeTempFile(t, "bad-ca.crt", "not-valid-pem")

	tests := []struct {
		name   string
		caData string
		caFile string
	}{
		{name: "invalid ca_data", caData: "not-valid-pem"},
		{name: "invalid ca_file", caFile: badCAFile},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := RestConfig(config.ClusterEntry{
				Name:   "prod-a",
				Server: "https://127.0.0.1:6443",
				CAData: tc.caData,
				CAFile: tc.caFile,
				Auth: config.ClusterAuth{
					Type:      config.ClusterAuthBearerTokenFile,
					TokenFile: tokFile,
				},
			}, Sources{})

			if err == nil {
				t.Fatalf("RestConfig() error = nil, want invalid CA error")
			}
			if cfg != nil {
				t.Fatalf("RestConfig() returned non-nil config %+v on error", cfg)
			}
		})
	}
}

func TestRestConfigProxy(t *testing.T) {
	t.Parallel()

	pki := newTestPKI(t, "api.example.net")
	tokFile := writeTempFile(t, "token", "t0k3n")

	cfg, err := RestConfig(config.ClusterEntry{
		Name:     "prod-a",
		Server:   "https://api.example.net:6443",
		CAData:   string(pki.caPEM),
		ProxyURL: "http://127.0.0.1:3128",
		Auth: config.ClusterAuth{
			Type:      config.ClusterAuthBearerTokenFile,
			TokenFile: tokFile,
		},
	}, Sources{})
	if err != nil {
		t.Fatalf("RestConfig() error = %v", err)
	}
	if cfg.Proxy == nil {
		t.Fatal("cfg.Proxy is nil, want proxy function")
	}

	req, err := http.NewRequest(http.MethodGet, "https://api.example.net:6443/version", nil)
	if err != nil {
		t.Fatalf("http.NewRequest: %v", err)
	}
	proxyURL, err := cfg.Proxy(req)
	if err != nil {
		t.Fatalf("cfg.Proxy(req) error = %v", err)
	}
	if proxyURL == nil || proxyURL.String() != "http://127.0.0.1:3128" {
		t.Errorf("cfg.Proxy(req) = %v, want %q", proxyURL, "http://127.0.0.1:3128")
	}
}

func TestRestConfigUserAgent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		userAgent string
		want      string
	}{
		{
			name:      "explicit user agent",
			userAgent: "runlore/test",
			want:      "runlore/test (cluster prod-a)",
		},
		{
			name:      "default user agent",
			userAgent: "",
			want:      "runlore (cluster prod-a)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := RestConfig(config.ClusterEntry{
				Name: "prod-a",
				Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster},
			}, Sources{
				UserAgent: tc.userAgent,
				InCluster: func() (*rest.Config, error) {
					return &rest.Config{Host: "https://kubernetes.default.svc"}, nil
				},
			})
			if err != nil {
				t.Fatalf("RestConfig() error = %v", err)
			}
			if cfg.UserAgent != tc.want {
				t.Errorf("cfg.UserAgent = %q, want %q", cfg.UserAgent, tc.want)
			}
		})
	}
}

func TestRestConfigRefusesRedirect(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	redirectTargets := []struct {
		name     string
		location string
	}{
		{name: "pod identity metadata IP", location: "http://169.254.170.23/v1/credentials"},
		{name: "arbitrary server", location: target.URL + "/secret"},
	}

	for _, rtCase := range redirectTargets {
		t.Run(rtCase.name, func(t *testing.T) {
			api := startFakeAPIServer(t, "api.example.net", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, rtCase.location, http.StatusFound)
			})
			tokFile := writeTempFile(t, "token", "t0k3n")
			caB64 := base64.StdEncoding.EncodeToString(api.pki.caPEM)
			kcPath := writeTempFile(t, "kubeconfig", fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: c
  cluster:
    server: %s
    tls-server-name: api.example.net
    certificate-authority-data: %s
contexts:
- name: ctx
  context:
    cluster: c
    user: u
users:
- name: u
  user:
    token: kc-token
`, api.server.URL, caB64))

			roles := NewRoleCache(aws.Config{Region: "us-east-1"}, "runlore-test", (&fakeSTS{}).factory)
			presigner := &fakePresigner{
				url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=sig",
			}

			entries := []struct {
				name    string
				entry   config.ClusterEntry
				sources Sources
			}{
				{
					name: "bearer_token_file",
					entry: config.ClusterEntry{
						Name:          "prod-a",
						Server:        api.server.URL,
						TLSServerName: "api.example.net",
						CAData:        string(api.pki.caPEM),
						Auth: config.ClusterAuth{
							Type:      config.ClusterAuthBearerTokenFile,
							TokenFile: tokFile,
						},
					},
				},
				{
					name: "eks",
					entry: config.ClusterEntry{
						Name:          "prod-a",
						Server:        api.server.URL,
						TLSServerName: "api.example.net",
						CAData:        string(api.pki.caPEM),
						Auth:          config.ClusterAuth{Type: config.ClusterAuthEKS},
						Cloud: &config.Cloud{
							Provider:    config.CloudAWS,
							Region:      "eu-central-1",
							ClusterName: "prod-a-eks",
							RoleARN:     "arn:aws:iam::111122223333:role/runlore",
						},
					},
					sources: Sources{
						Roles:   roles,
						Presign: func(aws.Config) Presigner { return presigner },
					},
				},
				{
					name: "kubeconfig",
					entry: config.ClusterEntry{
						Name: "prod-a",
						Auth: config.ClusterAuth{
							Type:       config.ClusterAuthKubeconfig,
							Kubeconfig: config.ClusterKubeconfig{Path: kcPath},
						},
					},
				},
			}

			for _, ec := range entries {
				t.Run(ec.name, func(t *testing.T) {
					cfg, err := RestConfig(ec.entry, ec.sources)
					if err != nil {
						t.Fatalf("RestConfig() error = %v", err)
					}
					cs, err := kubernetes.NewForConfig(cfg)
					if err != nil {
						t.Fatalf("kubernetes.NewForConfig() error = %v", err)
					}
					_, err = cs.Discovery().ServerVersion()
					if err == nil {
						t.Fatal("ServerVersion() error = nil, want redirect refusal")
					}
					if !strings.Contains(err.Error(), "refusing HTTP 302 redirect") {
						t.Errorf("error = %q, want redirect refusal message", err.Error())
					}
				})
			}
		})
	}

	if hits := targetHits.Load(); hits != 0 {
		t.Errorf("redirect target received %d requests, want 0", hits)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
