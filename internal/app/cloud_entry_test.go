// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
)

type fakeCloudSTS struct {
	mu      sync.Mutex
	calls   []*sts.AssumeRoleInput
	regions []string
}

func (f *fakeCloudSTS) factory(cfg aws.Config) stscreds.AssumeRoleAPIClient {
	f.mu.Lock()
	f.regions = append(f.regions, cfg.Region)
	f.mu.Unlock()
	return f
}

func (f *fakeCloudSTS) AssumeRole(_ context.Context, params *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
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

func TestCloudAWSConfigAssumesTheEntryRole(t *testing.T) {
	const roleARN = "arn:aws:iam::111122223333:role/runlore-reader"
	fake := &fakeCloudSTS{}
	roles := clusters.NewRoleCache(aws.Config{Region: "us-east-1"}, clusters.SessionName("pod-0"), fake.factory)

	awsCfg, err := cloudAWSConfig(context.Background(), config.Cloud{
		Provider: config.CloudAWS,
		Region:   "eu-central-1",
		RoleARN:  roleARN,
	}, roles)
	if err != nil {
		t.Fatalf("cloudAWSConfig: %v", err)
	}
	if awsCfg.Region != "eu-central-1" {
		t.Fatalf("Region = %q, want %q", awsCfg.Region, "eu-central-1")
	}

	creds, err := awsCfg.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Credentials.Retrieve: %v", err)
	}
	if creds.AccessKeyID != "AKIAEXAMPLE" {
		t.Errorf("AccessKeyID = %q, want %q", creds.AccessKeyID, "AKIAEXAMPLE")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if got := len(fake.calls); got != 1 {
		t.Fatalf("AssumeRole calls = %d, want 1", got)
	}
	if got := aws.ToString(fake.calls[0].RoleArn); got != roleARN {
		t.Errorf("RoleArn = %q, want %q", got, roleARN)
	}
	if got := aws.ToString(fake.calls[0].RoleSessionName); got != "runlore-pod-0" {
		t.Errorf("RoleSessionName = %q, want %q", got, "runlore-pod-0")
	}
	if len(fake.regions) != 1 || fake.regions[0] != "eu-central-1" {
		t.Errorf("STS regions = %v, want [eu-central-1]", fake.regions)
	}
}

func TestCloudAWSConfigAssumesRoleWhenCacheIsNil(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))

	awsCfg, err := cloudAWSConfig(context.Background(), config.Cloud{
		Provider: config.CloudAWS,
		Region:   "eu-central-1",
		RoleARN:  "arn:aws:iam::111122223333:role/runlore-reader",
	}, nil)
	if err != nil {
		t.Fatalf("cloudAWSConfig(nil cache): %v", err)
	}
	if awsCfg.Region != "eu-central-1" {
		t.Errorf("Region = %q, want %q", awsCfg.Region, "eu-central-1")
	}
	if awsCfg.Credentials == nil {
		t.Fatal("Credentials is nil; expected assumed-role credentials provider")
	}
}

func TestCloudAWSConfigWithoutRoleUsesDefaultChain(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))

	fake := &fakeCloudSTS{}
	roles := clusters.NewRoleCache(aws.Config{Region: "us-east-1"}, clusters.SessionName("pod-0"), fake.factory)

	awsCfg, err := cloudAWSConfig(context.Background(), config.Cloud{
		Provider: config.CloudAWS,
		Region:   "eu-west-3",
	}, roles)
	if err != nil {
		t.Fatalf("cloudAWSConfig: %v", err)
	}
	if awsCfg.Region != "eu-west-3" {
		t.Errorf("Region = %q, want %q", awsCfg.Region, "eu-west-3")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.calls) != 0 || len(fake.regions) != 0 {
		t.Errorf("expected fake STS to be untouched without RoleARN, got calls=%d regions=%v", len(fake.calls), fake.regions)
	}
}

func TestEntryWithoutCloudHasNoCloudTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))

	fake := &fakeCloudSTS{}
	roles := clusters.NewRoleCache(aws.Config{Region: "us-east-1"}, clusters.SessionName("pod-0"), fake.factory)

	// Top-level cloud is configured, so this proves an eks entry with Cloud == nil
	// does NOT inherit it.
	cfg := &config.Config{
		Cloud: config.Cloud{
			Provider:    config.CloudAWS,
			Region:      "eu-west-1",
			ClusterName: "top-cluster",
		},
	}
	entry := config.ClusterEntry{
		Name:        "prod-eks",
		Environment: "prod",
		Auth:        config.ClusterAuth{Type: config.ClusterAuthEKS},
		Cloud:       nil,
	}

	sc, _ := BuildClusterScope(context.Background(), cfg, clusterTarget{
		Entry: entry,
	}, roles, nil, discardLog())

	names := toolNames(sc.Tools)
	if names["cloud_what_changed"] {
		t.Error("cloud_what_changed must not be registered when eks entry has Cloud == nil")
	}
	if names["cloud_resource_health"] {
		t.Error("cloud_resource_health must not be registered when eks entry has Cloud == nil")
	}
}

func TestCloudEntryWithAWSRegistersTools(t *testing.T) {
	const roleARN = "arn:aws:iam::111122223333:role/runlore-reader"
	fake := &fakeCloudSTS{}
	roles := clusters.NewRoleCache(aws.Config{Region: "us-east-1"}, clusters.SessionName("pod-0"), fake.factory)

	entry := config.ClusterEntry{
		Name:        "prod-eks",
		Environment: "prod",
		Auth:        config.ClusterAuth{Type: config.ClusterAuthEKS},
		Cloud: &config.Cloud{
			Provider:    config.CloudAWS,
			Region:      "eu-central-1",
			ClusterName: "prod-eks",
			RoleARN:     roleARN,
		},
	}

	sc, _ := BuildClusterScope(context.Background(), &config.Config{}, clusterTarget{
		Entry: entry,
	}, roles, nil, discardLog())

	names := toolNames(sc.Tools)
	if !names["cloud_what_changed"] || !names["cloud_resource_health"] {
		t.Errorf("expected cloud_what_changed and cloud_resource_health, got tools %v", names)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.regions) != 1 || fake.regions[0] != "eu-central-1" {
		t.Errorf("expected RoleCache to build STS client for eu-central-1, got regions %v", fake.regions)
	}
}

func TestGCPCloudConfigUsesEntryNotTopLevel(t *testing.T) {
	// Stub the GCE metadata server so ResolveIdentity returns immediately without
	// probing 169.254.169.254, and point ADC at a missing file so gcpcloud.New does
	// not reach real Google APIs using ambient developer credentials.
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(metaSrv.Close)
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metaSrv.URL, "http://"))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))

	cfg := &config.Config{
		Cloud: config.Cloud{
			Provider: config.CloudGCP,
			GCP: config.GCPCloudCfg{
				Project:     "top-project",
				Location:    "us-central1",
				ClusterName: "top-cluster",
			},
		},
	}
	entry := config.ClusterEntry{
		Name:        "prod-gke",
		Environment: "prod",
		Auth:        config.ClusterAuth{Type: config.ClusterAuthKubeconfig},
		Cloud: &config.Cloud{
			Provider: config.CloudGCP,
			GCP: config.GCPCloudCfg{
				Project:     "entry-project",
				Location:    "europe-west1",
				ClusterName: "entry-cluster",
			},
		},
	}

	var scopeBuf bytes.Buffer
	BuildClusterScope(context.Background(), cfg, clusterTarget{
		Entry: entry,
	}, nil, nil, captureLog(&scopeBuf))

	scopeOut := scopeBuf.String()
	for _, want := range []string{"entry-project", "europe-west1", "entry-cluster"} {
		if !strings.Contains(scopeOut, want) {
			t.Errorf("BuildClusterScope GCP identity log missing entry value %q:\n%s", want, scopeOut)
		}
	}
	for _, forbidden := range []string{"top-project", "us-central1", "top-cluster"} {
		if strings.Contains(scopeOut, forbidden) {
			t.Errorf("BuildClusterScope GCP identity log leaked top-level value %q:\n%s", forbidden, scopeOut)
		}
	}

	// Also call newGCPCloud directly to pin its contract on config.GCPCloudCfg.
	var directBuf bytes.Buffer
	_, _ = newGCPCloud(context.Background(), entry.Cloud.GCP, nil, captureLog(&directBuf))
	directOut := directBuf.String()
	for _, want := range []string{"entry-project", "europe-west1", "entry-cluster"} {
		if !strings.Contains(directOut, want) {
			t.Errorf("newGCPCloud identity log missing %q:\n%s", want, directOut)
		}
	}
}
