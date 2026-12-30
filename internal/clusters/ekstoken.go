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
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/oauth2"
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
)

// Presigner generates a presigned AWS STS GetCallerIdentity URL bound to an EKS
// cluster name via the x-k8s-aws-id header.
type Presigner interface {
	PresignGetCallerIdentity(ctx context.Context, clusterName string) (url string, err error)
}

type stsPresigner struct {
	client *sts.PresignClient
}

// NewSTSPresigner returns a Presigner backed by the AWS STS presign client
// built from cfg.
func NewSTSPresigner(cfg aws.Config) Presigner {
	return &stsPresigner{
		client: sts.NewPresignClient(sts.NewFromConfig(cfg)),
	}
}

func (p *stsPresigner) PresignGetCallerIdentity(ctx context.Context, clusterName string) (string, error) {
	req, err := p.client.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, func(po *sts.PresignOptions) {
		po.ClientOptions = append(po.ClientOptions, func(o *sts.Options) {
			o.APIOptions = append(o.APIOptions,
				smithyhttp.SetHeaderValue(eksClusterIDHeader, clusterName),
				smithyhttp.SetHeaderValue("X-Amz-Expires", eksPresignExpiresSeconds),
			)
		})
	})
	if err != nil {
		return "", fmt.Errorf("sts presign GetCallerIdentity: %w", err)
	}
	return req.URL, nil
}

// EKSTokenSource mints and caches EKS Kubernetes bearer tokens in process using
// AWS STS GetCallerIdentity presigned URLs. It implements oauth2.TokenSource.
type EKSTokenSource struct {
	presigner   Presigner
	clusterName string
	now         func() time.Time

	mu     sync.Mutex
	cached *oauth2.Token
}

var _ oauth2.TokenSource = (*EKSTokenSource)(nil)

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

// Token returns a cached EKS bearer token if still within EKSTokenTTL, or
// mints a fresh one. Refresh failures are returned directly and never fall back
// to an expired token.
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

	presignedURL, err := s.presigner.PresignGetCallerIdentity(ctx, s.clusterName)
	if err != nil {
		s.cached = nil
		return nil, fmt.Errorf("mint EKS token for cluster %q: %w", s.clusterName, err)
	}

	tok := &oauth2.Token{
		AccessToken: eksV1Prefix + base64.RawURLEncoding.EncodeToString([]byte(presignedURL)),
		TokenType:   "Bearer",
		Expiry:      issued.Add(EKSTokenTTL),
	}
	s.cached = tok

	cp := *tok
	return &cp, nil
}
