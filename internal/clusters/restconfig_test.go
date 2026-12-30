// SPDX-License-Identifier: Apache-2.0

package clusters

import (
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
