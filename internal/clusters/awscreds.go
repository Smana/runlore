// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	sessionNamePrefix     = "runlore"
	maxSessionNameLen     = 64
	assumeRoleDuration    = time.Hour
	roleCredsExpiryWindow = time.Minute
)

// SessionName builds an AWS STS RoleSessionName from podName. It returns
// "runlore" when podName is empty, or "runlore-" plus a sanitized podName
// truncated to AWS STS's 64-character limit. Runes outside the STS
// RoleSessionName character set [\w+=,.@-] are replaced with '-'.
func SessionName(podName string) string {
	if podName == "" {
		return sessionNamePrefix
	}

	var b strings.Builder
	b.Grow(len(sessionNamePrefix) + 1 + len(podName))
	b.WriteString(sessionNamePrefix)
	b.WriteByte('-')
	for _, r := range podName {
		if isValidSessionRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= maxSessionNameLen {
			break
		}
	}

	name := b.String()
	if len(name) == len(sessionNamePrefix)+1 {
		return sessionNamePrefix
	}
	if len(name) > maxSessionNameLen {
		return name[:maxSessionNameLen]
	}
	return name
}

func isValidSessionRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '_' || r == '+' || r == '=' || r == ',' || r == '.' || r == '@' || r == '-'
}

// RoleCache memoizes assumed-role AWS configs per (roleARN, region) pair so
// callers targeting the same role and region share one credential cache and
// STS AssumeRole refresh cycle.
type RoleCache struct {
	base        aws.Config
	sessionName string
	newSTS      func(aws.Config) stscreds.AssumeRoleAPIClient

	mu      sync.Mutex
	configs map[[2]string]aws.Config
}

// NewRoleCache returns a RoleCache that derives regional STS AssumeRole
// configs from base using sessionName. When newSTS is nil, sts.NewFromConfig
// is used.
//
// WARNING: Callers MUST NEVER pass httpx.SecureClient into
// awsconfig.LoadDefaultConfig when constructing base, because refusing
// link-local 169.254.0.0/16 addresses breaks EKS Pod Identity
// (169.254.170.23).
func NewRoleCache(base aws.Config, sessionName string, newSTS func(aws.Config) stscreds.AssumeRoleAPIClient) *RoleCache {
	if newSTS == nil {
		newSTS = func(c aws.Config) stscreds.AssumeRoleAPIClient {
			return sts.NewFromConfig(c)
		}
	}
	return &RoleCache{
		base:        base,
		sessionName: sessionName,
		newSTS:      newSTS,
		configs:     make(map[[2]string]aws.Config),
	}
}

// Config returns an aws.Config scoped to region (defaulting to the base
// config's region when empty) whose Credentials assume roleARN via regional
// STS. Repeated calls for the same (roleARN, region) return the cached config
// sharing a single aws.CredentialsCache.
func (c *RoleCache) Config(roleARN, region string) aws.Config {
	if region == "" {
		region = c.base.Region
	}
	key := [2]string{roleARN, region}

	c.mu.Lock()
	defer c.mu.Unlock()

	if cfg, ok := c.configs[key]; ok {
		return cfg
	}

	regionalBase := c.base
	regionalBase.Region = region

	provider := stscreds.NewAssumeRoleProvider(c.newSTS(regionalBase), roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = c.sessionName
		o.Duration = assumeRoleDuration
	})

	cfg := regionalBase
	cfg.Credentials = aws.NewCredentialsCache(provider, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = roleCredsExpiryWindow
	})
	c.configs[key] = cfg
	return cfg
}
