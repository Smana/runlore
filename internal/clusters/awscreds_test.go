// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
)

type fakeSTS struct {
	mu      sync.Mutex
	calls   []*sts.AssumeRoleInput
	regions []string
}

func (f *fakeSTS) factory(cfg aws.Config) stscreds.AssumeRoleAPIClient {
	f.mu.Lock()
	f.regions = append(f.regions, cfg.Region)
	f.mu.Unlock()
	return f
}

func (f *fakeSTS) AssumeRole(_ context.Context, params *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.mu.Lock()
	f.calls = append(f.calls, params)
	f.mu.Unlock()
	exp := time.Now().Add(time.Hour)
	return &sts.AssumeRoleOutput{
		Credentials: &ststypes.Credentials{
			AccessKeyId:     aws.String("AKIAEXAMPLE"),
			SecretAccessKey: aws.String("secret"),
			SessionToken:    aws.String("token"),
			Expiration:      &exp,
		},
	}, nil
}

func TestRoleCacheSharesOneAssumeRole(t *testing.T) {
	t.Parallel()

	const roleARN = "arn:aws:iam::111122223333:role/r"
	fake := &fakeSTS{}
	cache := NewRoleCache(aws.Config{Region: "us-east-1"}, SessionName("pod-0"), fake.factory)

	cfg1 := cache.Config(roleARN, "eu-central-1")
	cfg2 := cache.Config(roleARN, "eu-central-1")

	ctx := context.Background()
	creds1, err := cfg1.Credentials.Retrieve(ctx)
	if err != nil {
		t.Fatalf("cfg1.Credentials.Retrieve: %v", err)
	}
	creds2, err := cfg2.Credentials.Retrieve(ctx)
	if err != nil {
		t.Fatalf("cfg2.Credentials.Retrieve: %v", err)
	}
	if creds1.AccessKeyID != "AKIAEXAMPLE" || creds2.AccessKeyID != "AKIAEXAMPLE" {
		t.Fatalf("unexpected credentials: %+v / %+v", creds1, creds2)
	}

	if got := len(fake.calls); got != 1 {
		t.Fatalf("AssumeRole calls = %d, want 1", got)
	}
	call := fake.calls[0]
	if got := aws.ToString(call.RoleArn); got != roleARN {
		t.Errorf("RoleArn = %q, want %q", got, roleARN)
	}
	if got := aws.ToString(call.RoleSessionName); got != "runlore-pod-0" {
		t.Errorf("RoleSessionName = %q, want %q", got, "runlore-pod-0")
	}
	if got, want := aws.ToInt32(call.DurationSeconds), int32(time.Hour/time.Second); got != want {
		t.Errorf("DurationSeconds = %d, want %d (1h)", got, want)
	}
}

func TestRoleCacheSeparatesRegions(t *testing.T) {
	t.Parallel()

	const roleARN = "arn:aws:iam::111122223333:role/r"
	fake := &fakeSTS{}
	cache := NewRoleCache(aws.Config{Region: "us-east-1"}, SessionName("pod-0"), fake.factory)

	cfg1 := cache.Config(roleARN, "eu-central-1")
	cfg2 := cache.Config(roleARN, "eu-west-1")

	if cfg1.Region != "eu-central-1" {
		t.Errorf("cfg1.Region = %q, want %q", cfg1.Region, "eu-central-1")
	}
	if cfg2.Region != "eu-west-1" {
		t.Errorf("cfg2.Region = %q, want %q", cfg2.Region, "eu-west-1")
	}

	ctx := context.Background()
	if _, err := cfg1.Credentials.Retrieve(ctx); err != nil {
		t.Fatalf("cfg1.Credentials.Retrieve: %v", err)
	}
	if _, err := cfg2.Credentials.Retrieve(ctx); err != nil {
		t.Fatalf("cfg2.Credentials.Retrieve: %v", err)
	}

	if got := len(fake.calls); got != 2 {
		t.Fatalf("AssumeRole calls = %d, want 2", got)
	}
	if len(fake.regions) != 2 || fake.regions[0] != "eu-central-1" || fake.regions[1] != "eu-west-1" {
		t.Errorf("STS client regions = %v, want [eu-central-1 eu-west-1]", fake.regions)
	}
}

func TestRoleCacheEmptyRegionInheritsBase(t *testing.T) {
	t.Parallel()

	const roleARN = "arn:aws:iam::111122223333:role/r"
	fake := &fakeSTS{}
	cache := NewRoleCache(aws.Config{Region: "us-east-1"}, SessionName("pod-0"), fake.factory)

	cfgEmpty := cache.Config(roleARN, "")
	cfgExplicit := cache.Config(roleARN, "us-east-1")

	if cfgEmpty.Region != "us-east-1" {
		t.Errorf("cfgEmpty.Region = %q, want %q", cfgEmpty.Region, "us-east-1")
	}
	if cfgExplicit.Region != "us-east-1" {
		t.Errorf("cfgExplicit.Region = %q, want %q", cfgExplicit.Region, "us-east-1")
	}

	ctx := context.Background()
	if _, err := cfgEmpty.Credentials.Retrieve(ctx); err != nil {
		t.Fatalf("cfgEmpty.Credentials.Retrieve: %v", err)
	}
	if _, err := cfgExplicit.Credentials.Retrieve(ctx); err != nil {
		t.Fatalf("cfgExplicit.Credentials.Retrieve: %v", err)
	}

	if got := len(fake.calls); got != 1 {
		t.Fatalf("AssumeRole calls = %d, want 1 (empty region must share cache with explicit base.Region)", got)
	}
	if len(fake.regions) != 1 || fake.regions[0] != "us-east-1" {
		t.Errorf("STS client regions = %v, want [us-east-1]", fake.regions)
	}
}

func TestSessionName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		podName string
		want    string
	}{
		{
			name:    "empty",
			podName: "",
			want:    "runlore",
		},
		{
			name:    "plain pod name",
			podName: "pod-0",
			want:    "runlore-pod-0",
		},
		{
			name:    "truncated to 64 chars",
			podName: strings.Repeat("a", 70),
			want:    "runlore-" + strings.Repeat("a", 56),
		},
		{
			name:    "disallowed characters replaced with hyphen",
			podName: "my pod/name:1",
			want:    "runlore-my-pod-name-1",
		},
		{
			name:    "allowed punctuation preserved",
			podName: "pod_0+=,.@-",
			want:    "runlore-pod_0+=,.@-",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := SessionName(tc.podName)
			if got != tc.want {
				t.Errorf("SessionName(%q) = %q (len %d), want %q (len %d)", tc.podName, got, len(got), tc.want, len(tc.want))
			}
			if len(got) > 64 {
				t.Errorf("SessionName(%q) length = %d, exceeds 64", tc.podName, len(got))
			}
		})
	}
}
