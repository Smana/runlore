// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCheckConfigGitOpsClonePermissions(t *testing.T) {
	t.Run("warns when installation has write permissions without failing exit", func(t *testing.T) {
		t.Setenv("TEST_CONFIG_CHECK_CLONE_KEY", generateTestRSAKeyPEM(t))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/app/installations/101":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"permissions": map[string]string{
						"contents": "write",
						"metadata": "read",
					},
				})
			case "/app/installations/202":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"permissions": map[string]string{
						"contents": "read",
						"metadata": "read",
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		cfgYAML := fmt.Sprintf(`gitops:
  clone:
    github_app:
      app_id: 900
      private_key_env: TEST_CONFIG_CHECK_CLONE_KEY
      api_url: %s
      git_host: github.com
      installations:
        - owner: org-write
          installation_id: 101
        - owner: org-read
          installation_id: 202
`, srv.URL)
		path := filepath.Join(t.TempDir(), "runlore.yaml")
		if err := os.WriteFile(path, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var out bytes.Buffer
		if err := CheckConfig(path, &out); err != nil {
			t.Fatalf("CheckConfig returned error: %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		for _, want := range []string{"WARN", "org-write", "101", "contents: write"} {
			if !strings.Contains(got, want) {
				t.Errorf("CheckConfig output missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "org-read") {
			t.Errorf("CheckConfig should not warn about read-only org-read:\n%s", got)
		}
	})

	t.Run("clean read-only installation emits no write-permission warning", func(t *testing.T) {
		t.Setenv("TEST_CONFIG_CHECK_CLONE_KEY", generateTestRSAKeyPEM(t))
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.URL.Path != "/app/installations/101" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"permissions": map[string]string{
					"contents": "read",
					"metadata": "read",
				},
			})
		}))
		t.Cleanup(srv.Close)

		cfgYAML := fmt.Sprintf(`gitops:
  clone:
    github_app:
      app_id: 900
      private_key_env: TEST_CONFIG_CHECK_CLONE_KEY
      api_url: %s
      git_host: github.com
      installations:
        - owner: org-ro
          installation_id: 101
`, srv.URL)
		path := filepath.Join(t.TempDir(), "runlore.yaml")
		if err := os.WriteFile(path, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var out bytes.Buffer
		if err := CheckConfig(path, &out); err != nil {
			t.Fatalf("CheckConfig returned error: %v\noutput:\n%s", err, out.String())
		}
		if n := hits.Load(); n != 1 {
			t.Fatalf("expected 1 live API call for read-only installation, got %d", n)
		}
		if strings.Contains(out.String(), "WARN") {
			t.Errorf("expected no warnings for read-only installation, got:\n%s", out.String())
		}
	})

	t.Run("missing private_key_env skips live API call and emits note", func(t *testing.T) {
		const envName = "TEST_CONFIG_CHECK_UNSET_CLONE_KEY"
		_ = os.Unsetenv(envName)

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		cfgYAML := fmt.Sprintf(`gitops:
  clone:
    github_app:
      app_id: 900
      private_key_env: %s
      api_url: %s
      git_host: github.com
      installations:
        - owner: org-a
          installation_id: 101
`, envName, srv.URL)
		path := filepath.Join(t.TempDir(), "runlore.yaml")
		if err := os.WriteFile(path, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var out bytes.Buffer
		if err := CheckConfig(path, &out); err != nil {
			t.Fatalf("CheckConfig returned error: %v\noutput:\n%s", err, out.String())
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("expected 0 live API calls when private_key_env is unset, got %d", n)
		}
		got := out.String()
		if !strings.Contains(got, "note:") || !strings.Contains(got, envName) || !strings.Contains(got, "skip") {
			t.Errorf("expected skip note mentioning %s, got:\n%s", envName, got)
		}
		if strings.Contains(got, "WARN") {
			t.Errorf("expected no WARN when skipping unset private_key_env, got:\n%s", got)
		}
	})

	t.Run("API lookup failure warns without failing CheckConfig", func(t *testing.T) {
		t.Setenv("TEST_CONFIG_CHECK_CLONE_KEY", generateTestRSAKeyPEM(t))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		}))
		t.Cleanup(srv.Close)

		cfgYAML := fmt.Sprintf(`gitops:
  clone:
    github_app:
      app_id: 900
      private_key_env: TEST_CONFIG_CHECK_CLONE_KEY
      api_url: %s
      git_host: github.com
      installations:
        - owner: org-err
          installation_id: 303
`, srv.URL)
		path := filepath.Join(t.TempDir(), "runlore.yaml")
		if err := os.WriteFile(path, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var out bytes.Buffer
		if err := CheckConfig(path, &out); err != nil {
			t.Fatalf("CheckConfig returned error on API failure: %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		for _, want := range []string{"WARN", "org-err", "303"} {
			if !strings.Contains(got, want) {
				t.Errorf("expected warning mentioning %q on API failure, got:\n%s", want, got)
			}
		}
	})

	t.Run("pasted secret in private_key_env is never echoed in CheckConfig output", func(t *testing.T) {
		const fakeSecret = "-----BEGIN RSA PRIVATE KEY-----super-secret-body-----END RSA PRIVATE KEY-----"
		cfgYAML := fmt.Sprintf(`gitops:
  clone:
    github_app:
      app_id: 900
      private_key_env: %q
      installations:
        - owner: org-a
          installation_id: 101
`, fakeSecret)
		path := filepath.Join(t.TempDir(), "runlore.yaml")
		if err := os.WriteFile(path, []byte(cfgYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var out bytes.Buffer
		if err := CheckConfig(path, &out); err != nil {
			t.Fatalf("CheckConfig returned error: %v\noutput:\n%s", err, out.String())
		}
		got := out.String()
		if strings.Contains(got, "super-secret-body") || strings.Contains(got, "BEGIN RSA PRIVATE KEY") {
			t.Fatalf("CheckConfig leaked pasted secret from private_key_env:\n%s", got)
		}
	})
}
