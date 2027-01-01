// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/oauth2"
	"k8s.io/client-go/transport"
)

// EKSTokenTTL is the cache lifetime of a minted EKS bearer token. EKS accepts
// presigned GetCallerIdentity tokens for up to 15 minutes; caching for 10
// minutes keeps a 5-minute safety margin before expiration.
const EKSTokenTTL = 10 * time.Minute

const (
	eksV1Prefix              = "k8s-aws-v1."
	eksClusterIDHeader       = "x-k8s-aws-id"
	eksPresignExpiresSeconds = "60"
	eksPresignTimeout        = 10 * time.Second
	eksTokenExpiryMargin     = time.Minute
)

// Presigner generates a presigned AWS STS GetCallerIdentity URL bound to an EKS
// cluster name via the x-k8s-aws-id header.
type Presigner interface {
	PresignGetCallerIdentity(ctx context.Context, clusterName string) (url string, err error)
}

// presignedToken pairs a presigned GetCallerIdentity URL with the expiration
// of the temporary AWS credentials that signed it (zero when credentials do
// not expire).
type presignedToken struct {
	url                string
	credentialsExpires time.Time
}

type credentialPresigner interface {
	presignForToken(ctx context.Context, clusterName string, now time.Time, minTTL time.Duration) (presignedToken, error)
	invalidateCredentials()
}

type credentialInvalidator interface {
	Invalidate()
}

type stsPresigner struct {
	client *sts.PresignClient
	creds  aws.CredentialsProvider
}

// NewSTSPresigner returns a Presigner backed by the AWS STS presign client
// built from cfg.
func NewSTSPresigner(cfg aws.Config) Presigner {
	return &stsPresigner{
		client: sts.NewPresignClient(sts.NewFromConfig(cfg)),
		creds:  cfg.Credentials,
	}
}

func (p *stsPresigner) PresignGetCallerIdentity(ctx context.Context, clusterName string) (string, error) {
	res, err := p.presignForToken(ctx, clusterName, time.Now(), EKSTokenTTL+eksTokenExpiryMargin)
	if err != nil {
		return "", err
	}
	return res.url, nil
}

func (p *stsPresigner) invalidateCredentials() {
	if inv, ok := p.creds.(credentialInvalidator); ok {
		inv.Invalidate()
	}
}

func (p *stsPresigner) presignForToken(ctx context.Context, clusterName string, now time.Time, minTTL time.Duration) (presignedToken, error) {
	var (
		creds    aws.Credentials
		hasCreds bool
		credExp  time.Time
	)
	if p.creds != nil {
		var err error
		creds, err = p.creds.Retrieve(ctx)
		if err != nil {
			return presignedToken{}, fmt.Errorf("retrieve AWS credentials: %w", err)
		}
		if creds.CanExpire && !creds.Expires.IsZero() && creds.Expires.Sub(now) < minTTL {
			if inv, ok := p.creds.(credentialInvalidator); ok {
				inv.Invalidate()
				creds, err = p.creds.Retrieve(ctx)
				if err != nil {
					return presignedToken{}, fmt.Errorf("refresh AWS credentials: %w", err)
				}
			}
		}
		hasCreds = true
		if creds.CanExpire && !creds.Expires.IsZero() {
			credExp = creds.Expires
		}
	}

	req, err := p.client.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, func(po *sts.PresignOptions) {
		po.ClientOptions = append(po.ClientOptions, func(o *sts.Options) {
			if hasCreds {
				o.Credentials = credentials.NewStaticCredentialsProvider(
					creds.AccessKeyID,
					creds.SecretAccessKey,
					creds.SessionToken,
				)
			}
			o.APIOptions = append(o.APIOptions,
				smithyhttp.SetHeaderValue(eksClusterIDHeader, clusterName),
				smithyhttp.SetHeaderValue("X-Amz-Expires", eksPresignExpiresSeconds),
			)
		})
	})
	if err != nil {
		return presignedToken{}, fmt.Errorf("sts presign GetCallerIdentity: %w", err)
	}
	return presignedToken{
		url:                req.URL,
		credentialsExpires: credExp,
	}, nil
}

// EKSTokenSource mints and caches EKS Kubernetes bearer tokens in process using
// AWS STS GetCallerIdentity presigned URLs. It implements oauth2.TokenSource
// and client-go's transport.ResettableTokenSource.
type EKSTokenSource struct {
	presigner   Presigner
	clusterName string
	now         func() time.Time

	mu       sync.Mutex
	cached   *oauth2.Token
	cachedAt time.Time
}

var (
	_ oauth2.TokenSource              = (*EKSTokenSource)(nil)
	_ transport.ResettableTokenSource = (*EKSTokenSource)(nil)
)

// NewEKSTokenSource returns an EKSTokenSource that signs tokens for clusterName
// using p. If now is nil, time.Now is used.
func NewEKSTokenSource(p Presigner, clusterName string, now func() time.Time) *EKSTokenSource {
	if now == nil {
		now = time.Now
	}
	return &EKSTokenSource{
		presigner:   p,
		clusterName: clusterName,
		now:         now,
	}
}

// Token returns a cached EKS bearer token if still within its expiry, or mints
// a fresh one bounded by both EKSTokenTTL and the signing AWS credentials'
// expiration minus a safety margin. Refresh failures are returned directly and
// never fall back to an expired token.
func (s *EKSTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.presigner == nil {
		return nil, errors.New("eks token source has nil presigner")
	}

	issued := s.now()
	if s.cached != nil && issued.Before(s.cached.Expiry) {
		cp := *s.cached
		return &cp, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), eksPresignTimeout)
	defer cancel()

	var (
		res presignedToken
		err error
	)
	if cp, ok := s.presigner.(credentialPresigner); ok {
		res, err = cp.presignForToken(ctx, s.clusterName, issued, EKSTokenTTL+eksTokenExpiryMargin)
	} else {
		res.url, err = s.presigner.PresignGetCallerIdentity(ctx, s.clusterName)
	}
	if err != nil {
		s.cached = nil
		s.cachedAt = time.Time{}
		return nil, fmt.Errorf("mint EKS token for cluster %q: %w", s.clusterName, err)
	}

	expiry := issued.Add(EKSTokenTTL)
	if !res.credentialsExpires.IsZero() {
		maxExpiry := res.credentialsExpires.Add(-eksTokenExpiryMargin)
		if maxExpiry.Before(expiry) {
			expiry = maxExpiry
		}
	}

	tok := &oauth2.Token{
		AccessToken: eksV1Prefix + base64.RawURLEncoding.EncodeToString([]byte(res.url)),
		TokenType:   "Bearer",
		Expiry:      expiry,
	}
	if expiry.After(issued) {
		s.cached = tok
		s.cachedAt = s.now()
	} else {
		s.cached = nil
		s.cachedAt = time.Time{}
	}

	cp := *tok
	return &cp, nil
}

// ResetTokenOlderThan implements transport.ResettableTokenSource so client-go
// drops a cached token (and invalidates the underlying AWS credential cache,
// when available) after an HTTP 401 response for a request that started after
// the token was minted.
func (s *EKSTokenSource) ResetTokenOlderThan(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cached == nil || !s.cachedAt.Before(t) {
		return
	}
	s.cached = nil
	s.cachedAt = time.Time{}
	if cp, ok := s.presigner.(credentialPresigner); ok {
		cp.invalidateCredentials()
	}
}
