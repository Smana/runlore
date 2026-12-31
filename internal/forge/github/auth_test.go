// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTokenExchange(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_, _ = w.Write([]byte(`{"token":"inst-tok","expires_at":"2099-01-01T00:00:00Z"}`))
	}))
	defer srv.Close()

	ts := NewAppTokenSource(srv.URL, 123, 42, key, CloneRead, slog.New(slog.DiscardHandler))
	tok, err := ts.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "inst-tok" {
		t.Fatalf("token = %q", tok)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Fatalf("auth = %q (want a Bearer JWT)", gotAuth)
	}
	if gotPath != "/app/installations/42/access_tokens" {
		t.Fatalf("path = %q", gotPath)
	}
}

func TestMintJWT(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := mintJWT(12345, key, time.Unix(1_000_000, 0))
	if err != nil {
		t.Fatalf("mintJWT: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("want 3 JWT segments, got %d", len(parts))
	}
	// signature verifies against the public key
	signing := parts[0] + "." + parts[1]
	sum := sha256.Sum256([]byte(signing))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
	// claims carry the app id as issuer
	claimsJSON, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	_ = json.Unmarshal(claimsJSON, &claims)
	if fmt.Sprint(claims["iss"]) != "12345" {
		t.Fatalf("iss=%v", claims["iss"])
	}
}

func TestInstallationPermissions(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("read-only installation returns empty WritePermissions and calls only GET /app/installations/{id} with JWT", func(t *testing.T) {
		var calls []string
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.Method+" "+r.URL.Path)
			gotAuth = r.Header.Get("Authorization")
			if r.Method != http.MethodGet || r.URL.Path != "/app/installations/42" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          42,
				"permissions": map[string]string{"contents": "read", "metadata": "read"},
			})
		}))
		defer srv.Close()

		ts := NewAppTokenSource(srv.URL, 123, 42, key, CloneRead, slog.New(slog.DiscardHandler))
		perms, err := ts.InstallationPermissions(context.Background())
		if err != nil {
			t.Fatalf("InstallationPermissions: %v", err)
		}
		if len(calls) != 1 || calls[0] != "GET /app/installations/42" {
			t.Fatalf("calls = %v, want only [GET /app/installations/42]", calls)
		}
		bearer, ok := strings.CutPrefix(gotAuth, "Bearer ")
		if !ok || len(strings.Split(bearer, ".")) != 3 {
			t.Fatalf("Authorization = %q, want Bearer <RS256 JWT>", gotAuth)
		}
		if got := perms.WritePermissions(); len(got) != 0 {
			t.Fatalf("WritePermissions() = %v, want empty", got)
		}
		if perms["contents"] != "read" || perms["metadata"] != "read" {
			t.Fatalf("perms = %v, want contents=read and metadata=read", perms)
		}
	})

	t.Run("write and admin permissions return full map and sorted WritePermissions", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/app/installations/99" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 99,
				"permissions": map[string]string{
					"metadata":       "read",
					"contents":       "write",
					"pull_requests":  "write",
					"administration": "admin",
					"issues":         "",
				},
			})
		}))
		defer srv.Close()

		// Even when AppTokenSource was built with CloneRead, InstallationPermissions
		// returns the full granted map of the installation, not the narrowed subset.
		ts := NewAppTokenSource(srv.URL, 123, 99, key, CloneRead, slog.New(slog.DiscardHandler))
		perms, err := ts.InstallationPermissions(context.Background())
		if err != nil {
			t.Fatalf("InstallationPermissions: %v", err)
		}
		want := []string{"administration: admin", "contents: write", "pull_requests: write"}
		if got := perms.WritePermissions(); !slices.Equal(got, want) {
			t.Fatalf("WritePermissions() = %v, want %v", got, want)
		}
	})

	t.Run("HTTP error propagates wrapped error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		}))
		defer srv.Close()

		ts := NewAppTokenSource(srv.URL, 123, 42, key, CloneRead, slog.New(slog.DiscardHandler))
		_, err := ts.InstallationPermissions(context.Background())
		if err == nil {
			t.Fatal("want error on HTTP 403, got nil")
		}
		if !strings.Contains(err.Error(), "403") {
			t.Fatalf("error %q should include HTTP status 403", err)
		}
	})
}

func TestPermissionsWritePermissions(t *testing.T) {
	tests := []struct {
		name string
		p    Permissions
		want []string
	}{
		{"nil", nil, nil},
		{"empty", Permissions{}, nil},
		{"all read", Permissions{"contents": "read", "metadata": "read"}, nil},
		{"empty levels ignored", Permissions{"contents": "read", "issues": ""}, nil},
		{"sorted write and admin", Permissions{
			"pull_requests":  "write",
			"metadata":       "read",
			"contents":       "write",
			"administration": "admin",
		}, []string{"administration: admin", "contents: write", "pull_requests: write"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.p.WritePermissions()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("WritePermissions() = %v, want %v", got, tc.want)
			}
		})
	}
}
