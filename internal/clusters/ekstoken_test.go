// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"k8s.io/client-go/transport"
)

type fakePresigner struct {
	mu          sync.Mutex
	url         string
	err         error
	calls       int
	lastCluster string
	hasDeadline bool
}

func (f *fakePresigner) PresignGetCallerIdentity(ctx context.Context, clusterName string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastCluster = clusterName
	_, f.hasDeadline = ctx.Deadline()
	if f.err != nil {
		return "", f.err
	}
	return f.url, nil
}

func TestEKSTokenFormat(t *testing.T) {
	p := &fakePresigner{
		url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=x",
	}

	tok, err := NewEKSTokenSource(p, "prod-a-eks", nil).Token()
	if err != nil {
		t.Fatalf("Token() error = %v, want nil", err)
	}

	want := "k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte(p.url))
	if tok.AccessToken != want {
		t.Fatalf("AccessToken = %q, want %q", tok.AccessToken, want)
	}
	if tok.TokenType != "Bearer" {
		t.Errorf("TokenType = %q, want %q", tok.TokenType, "Bearer")
	}
	if p.lastCluster != "prod-a-eks" {
		t.Errorf("lastCluster = %q, want %q", p.lastCluster, "prod-a-eks")
	}
	if !p.hasDeadline {
		t.Errorf("presign context had no deadline, want 10s timeout")
	}
}

func TestEKSTokenCachedTenMinutes(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	now := t0
	p := &fakePresigner{
		url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=first",
	}

	src := NewEKSTokenSource(p, "prod-a-eks", func() time.Time { return now })

	tok1, err := src.Token()
	if err != nil {
		t.Fatalf("first Token() error = %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("calls after t0 = %d, want 1", p.calls)
	}
	if wantExp := t0.Add(EKSTokenTTL); !tok1.Expiry.Equal(wantExp) {
		t.Errorf("tok1.Expiry = %v, want %v", tok1.Expiry, wantExp)
	}

	now = t0.Add(9*time.Minute + 59*time.Second)
	tok2, err := src.Token()
	if err != nil {
		t.Fatalf("second Token() at t0+9m59s error = %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("calls after t0+9m59s = %d, want 1", p.calls)
	}
	if tok2.AccessToken != tok1.AccessToken {
		t.Errorf("cached token mismatch: got %q, want %q", tok2.AccessToken, tok1.AccessToken)
	}

	now = t0.Add(10 * time.Minute)
	p.url = "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=second"
	tok3, err := src.Token()
	if err != nil {
		t.Fatalf("third Token() at t0+10m error = %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("calls after t0+10m = %d, want 2", p.calls)
	}
	if tok3.AccessToken == tok1.AccessToken {
		t.Errorf("expected refreshed token at t0+10m, got identical token")
	}
	if wantExp := now.Add(EKSTokenTTL); !tok3.Expiry.Equal(wantExp) {
		t.Errorf("tok3.Expiry = %v, want %v", tok3.Expiry, wantExp)
	}
}

func TestEKSTokenRefreshFailureIsReturned(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	now := t0
	p := &fakePresigner{
		url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=initial",
	}

	src := NewEKSTokenSource(p, "prod-a-eks", func() time.Time { return now })

	if _, err := src.Token(); err != nil {
		t.Fatalf("initial Token() error = %v", err)
	}

	sentinel := errors.New("sts presign failed")
	p.err = sentinel
	now = t0.Add(10 * time.Minute)

	tok, err := src.Token()
	if !errors.Is(err, sentinel) {
		t.Fatalf("Token() error = %v, want wrapped %v", err, sentinel)
	}
	if tok != nil {
		t.Fatalf("Token() returned non-nil stale token %+v on refresh failure", tok)
	}

	// Subsequent calls must also fail rather than returning the expired token.
	tok, err = src.Token()
	if !errors.Is(err, sentinel) {
		t.Fatalf("second Token() error = %v, want wrapped %v", err, sentinel)
	}
	if tok != nil {
		t.Fatalf("second Token() returned non-nil stale token %+v", tok)
	}
}

func TestSTSPresignerSignsClusterHeader(t *testing.T) {
	cfg := aws.Config{
		Region:      "eu-central-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	}

	presigned, err := NewSTSPresigner(cfg).PresignGetCallerIdentity(context.Background(), "prod-a-eks")
	if err != nil {
		t.Fatalf("PresignGetCallerIdentity() error = %v", err)
	}

	u, err := url.Parse(presigned)
	if err != nil {
		t.Fatalf("url.Parse(%q) error = %v", presigned, err)
	}
	if u.Host != "sts.eu-central-1.amazonaws.com" {
		t.Errorf("host = %q, want %q", u.Host, "sts.eu-central-1.amazonaws.com")
	}

	q := u.Query()
	if got := q.Get("Action"); got != "GetCallerIdentity" {
		t.Errorf("Action = %q, want %q", got, "GetCallerIdentity")
	}
	if got := q.Get("X-Amz-Expires"); got != "60" {
		t.Errorf("X-Amz-Expires = %q, want %q", got, "60")
	}

	signedHeaders := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	if !slices.Contains(signedHeaders, "x-k8s-aws-id") {
		t.Errorf("X-Amz-SignedHeaders = %q, want it to contain %q", q.Get("X-Amz-SignedHeaders"), "x-k8s-aws-id")
	}
	wantHeaders := []string{"host", "x-k8s-aws-id"}
	if !slices.Equal(signedHeaders, wantHeaders) {
		t.Errorf("X-Amz-SignedHeaders = %v, want %v", signedHeaders, wantHeaders)
	}
}

type clockFakeSTS struct {
	mu       sync.Mutex
	now      func() time.Time
	lifetime time.Duration
	calls    int
	errAfter int
	err      error
	expiries map[string]time.Time
}

func (f *clockFakeSTS) factory(_ aws.Config) stscreds.AssumeRoleAPIClient {
	return f
}

func (f *clockFakeSTS) AssumeRole(_ context.Context, _ *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil && f.calls > f.errAfter {
		return nil, f.err
	}
	sessionTok := fmt.Sprintf("session-%d", f.calls)
	exp := f.now().Add(f.lifetime)
	if f.expiries == nil {
		f.expiries = make(map[string]time.Time)
	}
	f.expiries[sessionTok] = exp
	return &sts.AssumeRoleOutput{
		Credentials: &ststypes.Credentials{
			AccessKeyId:     aws.String(fmt.Sprintf("ASIAEXAMPLE%04d", f.calls)),
			SecretAccessKey: aws.String("super-secret-key-do-not-leak"),
			SessionToken:    aws.String(sessionTok),
			Expiration:      &exp,
		},
	}, nil
}

func (f *clockFakeSTS) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *clockFakeSTS) expiryFor(sessionTok string) (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	exp, ok := f.expiries[sessionTok]
	return exp, ok
}

type staticExpiringCreds struct {
	expires time.Time
	token   string
}

func (s staticExpiringCreds) Retrieve(_ context.Context) (aws.Credentials, error) {
	return aws.Credentials{
		AccessKeyID:     "ASIAFIXED",
		SecretAccessKey: "secret",
		SessionToken:    s.token,
		CanExpire:       true,
		Expires:         s.expires,
	}, nil
}

func parseEKSBearerSessionToken(accessToken string) (string, error) {
	rawB64, ok := strings.CutPrefix(accessToken, eksV1Prefix)
	if !ok {
		return "", fmt.Errorf("AccessToken %q missing %q prefix", accessToken, eksV1Prefix)
	}
	rawURL, err := base64.RawURLEncoding.DecodeString(rawB64)
	if err != nil {
		return "", fmt.Errorf("decode bearer token base64: %w", err)
	}
	u, err := url.Parse(string(rawURL))
	if err != nil {
		return "", fmt.Errorf("parse presigned URL %q: %w", string(rawURL), err)
	}
	tok := u.Query().Get("X-Amz-Security-Token")
	if tok == "" {
		return "", fmt.Errorf("presigned URL %q missing X-Amz-Security-Token", string(rawURL))
	}
	return tok, nil
}

func decodeEKSBearerSessionToken(t *testing.T, accessToken string) string {
	t.Helper()
	tok, err := parseEKSBearerSessionToken(accessToken)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestEKSTokenExpiryCappedToCredentialsMinusMargin(t *testing.T) {
	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	t.Run("15-minute credentials bound token expiry at or before credentials expiry minus margin", func(t *testing.T) {
		now := t0
		fake := &clockFakeSTS{
			now:      func() time.Time { return now },
			lifetime: 15 * time.Minute,
		}
		roles := NewRoleCache(aws.Config{Region: "eu-central-1"}, "runlore-test", fake.factory)
		awsCfg := roles.Config("arn:aws:iam::111122223333:role/spoke", "eu-central-1")
		src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

		tok, err := src.Token()
		if err != nil {
			t.Fatalf("Token() error = %v", err)
		}
		sess := decodeEKSBearerSessionToken(t, tok.AccessToken)
		credExp, ok := fake.expiryFor(sess)
		if !ok {
			t.Fatalf("unknown signing session %q", sess)
		}
		maxAllowed := credExp.Add(-time.Minute)
		if tok.Expiry.After(maxAllowed) {
			t.Fatalf("tok.Expiry = %v exceeds creds expiry minus 1m margin (%v)", tok.Expiry, maxAllowed)
		}
		if wantExp := t0.Add(EKSTokenTTL); !tok.Expiry.Equal(wantExp) {
			t.Errorf("tok.Expiry = %v, want full TTL %v", tok.Expiry, wantExp)
		}
	})

	t.Run("short-lived non-renewable credentials clamp token expiry below TTL", func(t *testing.T) {
		now := t0
		credExp := t0.Add(5 * time.Minute)
		awsCfg := aws.Config{
			Region:      "eu-central-1",
			Credentials: staticExpiringCreds{expires: credExp, token: "short-sess"},
		}
		src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

		tok, err := src.Token()
		if err != nil {
			t.Fatalf("Token() error = %v", err)
		}
		maxAllowed := credExp.Add(-time.Minute)
		if tok.Expiry.After(maxAllowed) {
			t.Fatalf("tok.Expiry = %v exceeds creds expiry minus 1m margin (%v)", tok.Expiry, maxAllowed)
		}
		if !tok.Expiry.Equal(maxAllowed) {
			t.Errorf("tok.Expiry = %v, want %v", tok.Expiry, maxAllowed)
		}
	})
}

func TestEKSTokenReplaysLiveTimelineNoOutage(t *testing.T) {
	// Start the fake clock in the future so aws.CredentialsCache's wall-clock
	// Expired() check does not accidentally expire credentials ahead of our
	// fake clock; refresh must come from EKSTokenSource's credential check.
	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	now := t0

	fake := &clockFakeSTS{
		now:      func() time.Time { return now },
		lifetime: 15 * time.Minute,
	}
	roles := NewRoleCache(aws.Config{Region: "eu-central-1"}, "runlore-test", fake.factory)
	awsCfg := roles.Config("arn:aws:iam::111122223333:role/spoke", "eu-central-1")
	src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

	for _, minute := range []int{0, 10, 14, 16, 21} {
		now = t0.Add(time.Duration(minute) * time.Minute)
		tok, err := src.Token()
		if err != nil {
			t.Fatalf("minute %d: Token() error = %v", minute, err)
		}
		sess := decodeEKSBearerSessionToken(t, tok.AccessToken)
		credExp, ok := fake.expiryFor(sess)
		if !ok {
			t.Fatalf("minute %d: unknown signing session %q", minute, sess)
		}
		if !now.Before(credExp) {
			t.Fatalf("minute %d: token signed with expired credentials %q (now=%v >= credExp=%v)", minute, sess, now, credExp)
		}
		maxAllowed := credExp.Add(-time.Minute)
		if tok.Expiry.After(maxAllowed) {
			t.Fatalf("minute %d: token expiry %v outlives signing credentials %q expiry minus margin (%v)", minute, tok.Expiry, sess, maxAllowed)
		}
	}
}

func TestEKSTokenRefreshesCredentialsWhenLessThanTTLRemains(t *testing.T) {
	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	now := t0

	fake := &clockFakeSTS{
		now:      func() time.Time { return now },
		lifetime: 15 * time.Minute,
	}
	roles := NewRoleCache(aws.Config{Region: "eu-central-1"}, "runlore-test", fake.factory)
	awsCfg := roles.Config("arn:aws:iam::111122223333:role/spoke", "eu-central-1")
	src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

	tok1, err := src.Token()
	if err != nil {
		t.Fatalf("minute 0 Token() error = %v", err)
	}
	if got := fake.callCount(); got != 1 {
		t.Fatalf("AssumeRole calls at minute 0 = %d, want 1", got)
	}
	sess1 := decodeEKSBearerSessionToken(t, tok1.AccessToken)

	// At minute 10 the cached 15-minute credentials have only 5 minutes left
	// (< EKSTokenTTL). Minting a new token must force a fresh AssumeRole so
	// the new token gets a full TTL.
	now = t0.Add(10 * time.Minute)
	tok2, err := src.Token()
	if err != nil {
		t.Fatalf("minute 10 Token() error = %v", err)
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("AssumeRole calls at minute 10 = %d, want 2", got)
	}
	sess2 := decodeEKSBearerSessionToken(t, tok2.AccessToken)
	if sess2 == sess1 {
		t.Fatalf("minute 10 token reused stale credentials %q instead of fresh AssumeRole", sess1)
	}
	if wantExp := now.Add(EKSTokenTTL); !tok2.Expiry.Equal(wantExp) {
		t.Errorf("tok2.Expiry = %v, want full TTL %v", tok2.Expiry, wantExp)
	}
}

func TestEKSTokenResetTokenOlderThan(t *testing.T) {
	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	now := t0

	fake := &clockFakeSTS{
		now:      func() time.Time { return now },
		lifetime: time.Hour,
	}
	roles := NewRoleCache(aws.Config{Region: "eu-central-1"}, "runlore-test", fake.factory)
	awsCfg := roles.Config("arn:aws:iam::111122223333:role/spoke", "eu-central-1")
	src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

	var resettable transport.ResettableTokenSource = src

	tok1, err := resettable.Token()
	if err != nil {
		t.Fatalf("first Token() error = %v", err)
	}
	sess1 := decodeEKSBearerSessionToken(t, tok1.AccessToken)

	// Equal timestamp (token minted at t, not older than t) must NOT reset.
	resettable.ResetTokenOlderThan(t0)
	tokSame, err := resettable.Token()
	if err != nil {
		t.Fatalf("Token() after equal-timestamp reset error = %v", err)
	}
	if tokSame.AccessToken != tok1.AccessToken {
		t.Fatalf("equal-timestamp ResetTokenOlderThan dropped newly minted token")
	}
	if got := fake.callCount(); got != 1 {
		t.Fatalf("AssumeRole calls after equal-timestamp reset = %d, want 1", got)
	}

	// A 401 from a request that started after tok1 was minted must drop tok1
	// (and invalidate the credential cache) so the next Token() mints fresh.
	now = t0.Add(30 * time.Second)
	resettable.ResetTokenOlderThan(t0.Add(10 * time.Second))

	tok2, err := resettable.Token()
	if err != nil {
		t.Fatalf("Token() after reset error = %v", err)
	}
	if tok2.AccessToken == tok1.AccessToken {
		t.Fatalf("expected fresh token after ResetTokenOlderThan, got identical token")
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("AssumeRole calls after reset = %d, want 2", got)
	}
	if sess2 := decodeEKSBearerSessionToken(t, tok2.AccessToken); sess2 == sess1 {
		t.Fatalf("expected fresh signing credentials after reset, still %q", sess1)
	}

	// A stale 401 from a request started BEFORE tok2 was minted must NOT drop tok2.
	resettable.ResetTokenOlderThan(t0.Add(20 * time.Second))
	tok3, err := resettable.Token()
	if err != nil {
		t.Fatalf("Token() after stale reset error = %v", err)
	}
	if tok3.AccessToken != tok2.AccessToken {
		t.Fatalf("stale ResetTokenOlderThan dropped newly minted token")
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("AssumeRole calls after stale reset = %d, want 2", got)
	}
}

func TestEKSTokenOneHourAssumeRoleCadence(t *testing.T) {
	t0 := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	now := t0

	fake := &clockFakeSTS{
		now:      func() time.Time { return now },
		lifetime: time.Hour,
	}
	roles := NewRoleCache(aws.Config{Region: "eu-central-1"}, "runlore-test", fake.factory)
	awsCfg := roles.Config("arn:aws:iam::111122223333:role/spoke", "eu-central-1")
	src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

	// Minutes 0, 10, 20, 30, 40 must all reuse the single 1-hour AssumeRole
	// session with a full 10-minute token TTL.
	var firstSession string
	for _, minute := range []int{0, 10, 20, 30, 40} {
		now = t0.Add(time.Duration(minute) * time.Minute)
		tok, err := src.Token()
		if err != nil {
			t.Fatalf("minute %d: Token() error = %v", minute, err)
		}
		if got := fake.callCount(); got != 1 {
			t.Fatalf("minute %d: AssumeRole calls = %d, want 1", minute, got)
		}
		sess := decodeEKSBearerSessionToken(t, tok.AccessToken)
		if firstSession == "" {
			firstSession = sess
		} else if sess != firstSession {
			t.Fatalf("minute %d: session = %q, want reused %q", minute, sess, firstSession)
		}
		if wantExp := now.Add(EKSTokenTTL); !tok.Expiry.Equal(wantExp) {
			t.Errorf("minute %d: tok.Expiry = %v, want full TTL %v", minute, tok.Expiry, wantExp)
		}
	}

	// At minute 50, the 1-hour session (adjusted by RoleCache's 1m ExpiryWindow)
	// has 9m remaining (< EKSTokenTTL + 1m margin), so presigning must refresh
	// to AssumeRole #2 and mint a token with a full 10m TTL.
	now = t0.Add(50 * time.Minute)
	tok50, err := src.Token()
	if err != nil {
		t.Fatalf("minute 50: Token() error = %v", err)
	}
	if got := fake.callCount(); got != 2 {
		t.Fatalf("minute 50: AssumeRole calls = %d, want 2", got)
	}
	if sess := decodeEKSBearerSessionToken(t, tok50.AccessToken); sess == firstSession {
		t.Fatalf("minute 50: reused stale session %q instead of refreshed AssumeRole #2", firstSession)
	}
	if wantExp := now.Add(EKSTokenTTL); !tok50.Expiry.Equal(wantExp) {
		t.Errorf("minute 50: tok.Expiry = %v, want full TTL %v", tok50.Expiry, wantExp)
	}
}

type countingExpiringCreds struct {
	mu          sync.Mutex
	expires     time.Time
	retrieves   int
	invalidates int
}

func (c *countingExpiringCreds) Retrieve(_ context.Context) (aws.Credentials, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retrieves++
	return aws.Credentials{
		AccessKeyID:     "ASIAFIXED",
		SecretAccessKey: "secret",
		SessionToken:    fmt.Sprintf("short-sess-%d", c.retrieves),
		CanExpire:       true,
		Expires:         c.expires,
	}, nil
}

func (c *countingExpiringCreds) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidates++
}

func TestEKSTokenWithinMarginCredentialsNotCachedAndNilResetSafe(t *testing.T) {
	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	now := t0

	// Credentials expiring in 30s are already within the 1m expiry margin, so
	// expiry <= issued and the token must not be cached.
	creds := &countingExpiringCreds{expires: t0.Add(30 * time.Second)}
	awsCfg := aws.Config{
		Region:      "eu-central-1",
		Credentials: creds,
	}
	src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

	// ResetTokenOlderThan on an empty cache must be a safe no-op.
	src.ResetTokenOlderThan(t0.Add(time.Minute))
	if creds.invalidates != 0 {
		t.Fatalf("ResetTokenOlderThan on nil cache invalidated credentials %d times, want 0", creds.invalidates)
	}

	tok1, err := src.Token()
	if err != nil {
		t.Fatalf("first Token() error = %v", err)
	}
	if tok1.Expiry.After(t0) {
		t.Fatalf("tok1.Expiry = %v, want <= issued (%v) for 30s credentials", tok1.Expiry, t0)
	}

	// ResetTokenOlderThan after an uncached mint must still be a safe no-op.
	invalidatesBefore := creds.invalidates
	src.ResetTokenOlderThan(t0.Add(time.Minute))
	if creds.invalidates != invalidatesBefore {
		t.Fatalf("ResetTokenOlderThan with uncached token called Invalidate (%d -> %d)", invalidatesBefore, creds.invalidates)
	}

	// Second Token() at the same timestamp must mint again rather than serving
	// an already-expired cached token.
	retrievesBefore := creds.retrieves
	tok2, err := src.Token()
	if err != nil {
		t.Fatalf("second Token() error = %v", err)
	}
	if creds.retrieves == retrievesBefore {
		t.Fatalf("second Token() reused cached expired token instead of re-minting")
	}
	if tok2.AccessToken == tok1.AccessToken {
		t.Fatalf("second Token() returned identical AccessToken %q, want fresh mint", tok2.AccessToken)
	}
}

func TestEKSTokenCredentialRefreshFailureClearsCacheWithoutLeakingSecrets(t *testing.T) {
	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	now := t0

	sentinel := errors.New("sts assume role denied")
	fake := &clockFakeSTS{
		now:      func() time.Time { return now },
		lifetime: 15 * time.Minute,
		errAfter: 1,
		err:      sentinel,
	}
	roles := NewRoleCache(aws.Config{Region: "eu-central-1"}, "runlore-test", fake.factory)
	awsCfg := roles.Config("arn:aws:iam::111122223333:role/spoke", "eu-central-1")
	src := NewEKSTokenSource(NewSTSPresigner(awsCfg), "prod-a-eks", func() time.Time { return now })

	if _, err := src.Token(); err != nil {
		t.Fatalf("initial Token() error = %v", err)
	}

	// At minute 10, presignForToken calls Invalidate() and Retrieve(ctx), which fails.
	now = t0.Add(10 * time.Minute)
	tok, err := src.Token()
	if !errors.Is(err, sentinel) {
		t.Fatalf("refresh Token() error = %v, want wrapped %v", err, sentinel)
	}
	if tok != nil {
		t.Fatalf("refresh Token() returned non-nil token %+v on error", tok)
	}
	if strings.Contains(err.Error(), "super-secret-key-do-not-leak") || strings.Contains(err.Error(), "session-1") {
		t.Fatalf("refresh error leaked credential material: %q", err.Error())
	}

	// Cache must remain cleared even if the clock has not moved further.
	now = t0.Add(5 * time.Minute)
	tok, err = src.Token()
	if !errors.Is(err, sentinel) {
		t.Fatalf("subsequent Token() error = %v, want wrapped %v (cache must be cleared)", err, sentinel)
	}
	if tok != nil {
		t.Fatalf("subsequent Token() returned stale token %+v after failed refresh", tok)
	}
}
