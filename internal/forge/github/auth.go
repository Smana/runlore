// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/httpx"
)

// AppTokenSource mints and caches GitHub App installation tokens, all with the same
// permissions: those it was built for, and never everything the App was granted.
type AppTokenSource struct {
	appID     int64
	installID int64
	key       *rsa.PrivateKey
	baseURL   string
	perms     Permissions
	log       *slog.Logger
	http      *http.Client

	mu     sync.Mutex
	tokens map[string]appToken // by repository, or one of the two keys below
	warned bool                // the missing permissions were logged
}

// The cache keys of the tokens that are not for one repository.
const (
	allRepos = "all"
	lookup   = "lookup"
)

type appToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// NewAppTokenSource builds a token source from an App ID, installation ID, RSA private key
// and the permissions its tokens get. baseURL may be empty (defaults to DefaultBaseURL).
func NewAppTokenSource(baseURL string, appID, installID int64, key *rsa.PrivateKey, perms Permissions, log *slog.Logger) *AppTokenSource {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &AppTokenSource{appID: appID, installID: installID, key: key, perms: perms, log: log,
		baseURL: strings.TrimRight(baseURL, "/"), http: httpx.SecureClient(30 * time.Second),
		tokens: map[string]appToken{}}
}

// Token returns a valid token for every repository of the installation, refreshing when
// near expiry.
func (s *AppTokenSource) Token(ctx context.Context) (string, error) {
	return s.cachedToken(allRepos, func() (appToken, error) { return s.mint(ctx, s.perms, nil) })
}

// RepoToken returns a valid token for one repository ("owner/name") of the installation.
//
// The token names the repository by its id, which GitHub still finds under an old name.
func (s *AppTokenSource) RepoToken(ctx context.Context, repo string) (string, error) {
	return s.cachedToken("repo "+repo, func() (appToken, error) {
		id, err := s.repoID(ctx, repo)
		if err != nil {
			return appToken{}, err
		}
		tok, err := s.mint(ctx, s.perms, []int64{id})
		if err != nil {
			return appToken{}, fmt.Errorf("%s: %w", repo, err)
		}
		return tok, nil
	})
}

// cachedToken returns the token kept under key, or a new one from mint. mint runs WITHOUT
// the lock (double-checked locking), so a slow/hung GitHub round-trip can't block every
// other token consumer.
func (s *AppTokenSource) cachedToken(key string, mint func() (appToken, error)) (string, error) {
	if tok := s.cached(key); tok != "" {
		return tok, nil
	}
	tok, err := mint()
	if err != nil {
		return "", err
	}
	if won := s.cached(key); won != "" {
		return won, nil // a concurrent caller refreshed while we fetched
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[key] = tok
	return tok.Token, nil
}

// cached returns the token kept under key if still valid, else "".
func (s *AppTokenSource) cached(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tokens[key]; t.Token != "" && time.Now().Before(t.ExpiresAt.Add(-1*time.Minute)) {
		return t.Token
	}
	return ""
}

// repoID looks a repository up with a token that can do nothing else.
func (s *AppTokenSource) repoID(ctx context.Context, repo string) (int64, error) {
	tok, err := s.cachedToken(lookup, func() (appToken, error) { return s.mint(ctx, findRepo, nil) })
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	code, msg, err := s.call(ctx, http.MethodGet, "/repos/"+repo, tok, nil, &out)
	if err != nil {
		return 0, err
	}
	if code/100 != 2 || out.ID == 0 {
		return 0, fmt.Errorf("the GitHub App cannot find repository %s (status %d: %s): check its name, and that the App is installed on it", repo, code, msg)
	}
	return out.ID, nil
}

// mint asks for a token with perms on the repositories with these ids, or on all of them.
//
// GitHub refuses the whole token when the installation lacks one of the permissions, which
// happens on an App set up for part of what RunLore does. mint then asks for those it has,
// and says which are missing.
func (s *AppTokenSource) mint(ctx context.Context, perms Permissions, ids []int64) (appToken, error) {
	jwt, err := mintJWT(s.appID, s.key, time.Now())
	if err != nil {
		return appToken{}, err
	}
	ask := func(perms Permissions) (tok appToken, code int, msg string, err error) {
		body := struct {
			Permissions Permissions `json:"permissions"`
			IDs         []int64     `json:"repository_ids,omitempty"`
		}{perms, ids}
		code, msg, err = s.call(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", s.installID), jwt, body, &tok)
		return tok, code, msg, err
	}
	tok, code, msg, err := ask(perms)
	if code == http.StatusUnprocessableEntity {
		var missing []string
		if perms, missing, err = s.granted(ctx, jwt, perms); err != nil {
			return appToken{}, fmt.Errorf("installation token refused (%s): %w", msg, err)
		}
		if len(perms) == 0 {
			return appToken{}, fmt.Errorf("installation token refused (%s): the GitHub App lacks %s", msg, strings.Join(missing, ", "))
		}
		if len(missing) > 0 {
			s.warnMissing(missing)
			tok, code, msg, err = ask(perms)
		}
	}
	if err != nil {
		return appToken{}, err
	}
	if code/100 != 2 {
		return appToken{}, fmt.Errorf("installation token: status %d: %s", code, msg)
	}
	return tok, nil
}

// InstallationPermissions returns the full permission map granted to the
// installation, authenticated with the App's RS256 JWT without minting an
// installation access token.
func (s *AppTokenSource) InstallationPermissions(ctx context.Context) (Permissions, error) {
	jwt, err := mintJWT(s.appID, s.key, time.Now())
	if err != nil {
		return nil, err
	}
	return s.installationPermissions(ctx, jwt)
}

// installationPermissions reads the installation's granted permissions from GitHub.
func (s *AppTokenSource) installationPermissions(ctx context.Context, jwt string) (Permissions, error) {
	var inst struct {
		Permissions Permissions `json:"permissions"`
	}
	code, msg, err := s.call(ctx, http.MethodGet, fmt.Sprintf("/app/installations/%d", s.installID), jwt, nil, &inst)
	if err == nil && code/100 != 2 {
		err = fmt.Errorf("status %d: %s", code, msg)
	}
	if err != nil {
		return nil, fmt.Errorf("read the installation's permissions: %w", err)
	}
	return inst.Permissions, nil
}

// granted returns the part of perms the installation was granted, and what is missing.
func (s *AppTokenSource) granted(ctx context.Context, jwt string, perms Permissions) (Permissions, []string, error) {
	instPerms, err := s.installationPermissions(ctx, jwt)
	if err != nil {
		return nil, nil, err
	}
	allowed, missing := perms.within(instPerms)
	return allowed, missing, nil
}

func (s *AppTokenSource) warnMissing(missing []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.warned {
		s.log.Warn("the GitHub App lacks permissions RunLore asks for; what needs them will fail",
			"installation_id", s.installID, "missing", strings.Join(missing, ", "))
	}
	s.warned = true
}

// call sends one JSON request with a bearer credential. It decodes a 2xx answer into out,
// and returns the text of any other.
func (s *AppTokenSource) call(ctx context.Context, method, path, bearer string, body, out any) (code int, msg string, err error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, "", err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, rdr)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { httpx.Drain(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, httpx.ReadErrorBody(resp.Body, bearer), nil
	}
	return resp.StatusCode, "", json.NewDecoder(resp.Body).Decode(out)
}

// mintJWT builds a short-lived RS256 JWT signed with the App private key.
func mintJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := func(v any) (string, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return base64.RawURLEncoding.EncodeToString(b), nil
	}
	header, err := enc(map[string]string{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := enc(map[string]any{
		"iat": now.Add(-30 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": appID,
	})
	if err != nil {
		return "", err
	}
	signing := header + "." + claims
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ParsePrivateKey parses a PEM-encoded RSA private key (PKCS#1 or PKCS#8).
func ParsePrivateKey(pemData string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return nil, fmt.Errorf("no PEM block found")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("not an RSA private key")
	}
	return rk, nil
}
