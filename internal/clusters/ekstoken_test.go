// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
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
