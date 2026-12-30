// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/coalesce"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/ratelimit"
	"github.com/Smana/runlore/internal/source"
	"github.com/Smana/runlore/internal/source/alertmanager"
)

type mcE2EModel struct {
	mu        sync.Mutex
	responses []providers.CompletionResponse
	reqs      []providers.CompletionRequest
	idx       int
}

func (m *mcE2EModel) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reqs = append(m.reqs, req)
	if m.idx >= len(m.responses) {
		return providers.CompletionResponse{}, errors.New("mcE2E scripted model exhausted")
	}
	resp := m.responses[m.idx]
	m.idx++
	return resp, nil
}

func (m *mcE2EModel) seedPrompt() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.reqs) == 0 || len(m.reqs[0].Messages) == 0 {
		return ""
	}
	return m.reqs[0].Messages[0].Content
}

func (m *mcE2EModel) toolOutputs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	if len(m.reqs) == 0 {
		return nil
	}
	for _, msg := range m.reqs[len(m.reqs)-1].Messages {
		if msg.Role == "tool" {
			out = append(out, msg.Content)
		}
	}
	return out
}

type mcE2ECurationForge struct {
	mu      sync.Mutex
	drafted []providers.KBEntry
}

func (f *mcE2ECurationForge) OpenPR(_ context.Context, entry providers.KBEntry) (providers.Ref, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drafted = append(f.drafted, entry)
	return providers.Ref{URL: "https://example.net/org/kb/pull/42"}, nil
}

func (f *mcE2ECurationForge) ListPRsByLabel(_ context.Context, _ string) ([]providers.CuratedIssue, error) {
	return nil, nil
}

func (f *mcE2ECurationForge) UpsertRepeatComment(_ context.Context, _ int, _ providers.Repeat) error {
	return nil
}

func (f *mcE2ECurationForge) entries() []providers.KBEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.drafted)
}

type mcE2ENotifier struct {
	mu   sync.Mutex
	got  providers.Investigation
	done chan struct{}
	once sync.Once
}

func newMCE2ENotifier() *mcE2ENotifier {
	return &mcE2ENotifier{done: make(chan struct{})}
}

func (n *mcE2ENotifier) Deliver(_ context.Context, inv providers.Investigation) error {
	n.mu.Lock()
	n.got = inv
	n.mu.Unlock()
	n.once.Do(func() { close(n.done) })
	return nil
}

func (n *mcE2ENotifier) wait(t *testing.T) providers.Investigation {
	t.Helper()
	select {
	case <-n.done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for delivered investigation")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.got
}

type mcE2ERevertExec struct {
	preflightHits atomic.Int32
	execHits      atomic.Int32
}

func (e *mcE2ERevertExec) Preflight(_ context.Context, _ providers.Action) error {
	e.preflightHits.Add(1)
	return nil
}

func (e *mcE2ERevertExec) Execute(_ context.Context, _ providers.Action) error {
	e.execHits.Add(1)
	return nil
}

type mcE2EEnqueuer struct {
	mu   sync.Mutex
	reqs []investigate.Request
}

func (e *mcE2EEnqueuer) Enqueue(r investigate.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reqs = append(e.reqs, r)
}

func (e *mcE2EEnqueuer) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.reqs)
}

type mcE2EToggleListener struct {
	net.Listener
	down *atomic.Bool
}

func (l *mcE2EToggleListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.down.Load() {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

type mcE2ETestPKI struct {
	caPEM    []byte
	leafCert tls.Certificate
}

func newMCE2ETestPKI(t *testing.T, dnsNames ...string) mcE2ETestPKI {
	t.Helper()
	now := time.Now()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "runlore-e2e-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	cn := "localhost"
	if len(dnsNames) > 0 {
		cn = dnsNames[0]
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	return mcE2ETestPKI{
		caPEM: caPEM,
		leafCert: tls.Certificate{
			Certificate: [][]byte{leafDER},
			PrivateKey:  leafKey,
		},
	}
}

type mcE2EFakeSTS struct{}

func (f *mcE2EFakeSTS) factory(_ aws.Config) stscreds.AssumeRoleAPIClient { return f }

func (*mcE2EFakeSTS) AssumeRole(_ context.Context, _ *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	exp := time.Now().Add(time.Hour)
	return &sts.AssumeRoleOutput{
		Credentials: &ststypes.Credentials{
			AccessKeyId:     aws.String("AKIAEXAMPLE"),
			SecretAccessKey: aws.String("secret"),
			SessionToken:    aws.String("session-token"),
			Expiration:      &exp,
		},
	}, nil
}

type mcE2EFakePresigner struct {
	url string
}

func (p *mcE2EFakePresigner) PresignGetCallerIdentity(_ context.Context, _ string) (string, error) {
	return p.url, nil
}

func mcE2EKubeHandler(podName string, hits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"35","gitVersion":"v1.35.0"}`))
		case r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`))
		case strings.HasSuffix(r.URL.Path, "/pods"):
			if hits != nil {
				hits.Add(1)
			}
			list := corev1.PodList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: "apps"},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							ContainerStatuses: []corev1.ContainerStatus{
								{Name: "web", RestartCount: 5, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}},
							},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(list)
		default:
			http.NotFound(w, r)
		}
	}
}

func mcE2ELastLedgerOpen(t *testing.T, path string) outcome.Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer func() { _ = f.Close() }()

	var (
		last  outcome.Event
		found bool
	)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev outcome.Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("unmarshal ledger line: %v", err)
		}
		if ev.Event == "open" {
			last, found = ev, true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan ledger: %v", err)
	}
	if !found {
		t.Fatal("no open event recorded in ledger")
	}
	return last
}

func mcE2EFindTool(t *testing.T, tools []investigate.Tool, name string) investigate.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestMultiClusterE2EAlertmanagerToCompletion(t *testing.T) {
	t.Parallel()

	var hitsA, hitsB, hitsCentral atomic.Int32
	srvA := httptest.NewTLSServer(mcE2EKubeHandler("web-prod-a-0", &hitsA))
	defer srvA.Close()
	srvB := httptest.NewTLSServer(mcE2EKubeHandler("web-prod-b-0", &hitsB))
	defer srvB.Close()
	srvCentral := httptest.NewTLSServer(mcE2EKubeHandler("central-0", &hitsCentral))
	defer srvCentral.Close()

	var (
		vmMu          sync.Mutex
		vmExtraLabels []string
		vmQueryHits   int
	)
	vmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/query" {
			vmMu.Lock()
			vmQueryHits++
			vmExtraLabels = slices.Clone(r.URL.Query()["extra_label"])
			vmMu.Unlock()
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up","cluster":"prod-a","namespace":"apps","pod":"web-prod-a-0"},"value":[1700000000,"1"]}]}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer vmSrv.Close()

	var (
		vlMu           sync.Mutex
		vlExtraFilters []string
		vlQueryHits    int
	)
	vlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/select/logsql/query" {
			body, _ := io.ReadAll(r.Body)
			vals, err := url.ParseQuery(string(body))
			if err != nil {
				t.Errorf("parse VictoriaLogs form: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			vlMu.Lock()
			vlQueryHits++
			vlExtraFilters = slices.Clone(vals["extra_filters"])
			vlMu.Unlock()
			_, _ = io.WriteString(w, `{"_time":"2026-12-30T10:00:00Z","_msg":"OOMKilled container web","cluster":"prod-a","kubernetes.pod_namespace":"apps","kubernetes.pod_name":"web-prod-a-0"}`+"\n")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer vlSrv.Close()

	// Seed a temp catalog with a conflicting environments: [staging] entry sharing
	// the exact resource, title, and KnowledgeKey fingerprint of the production alert.
	workload := providers.Workload{Kind: "Deployment", Namespace: "apps", Name: "web"}
	wantTriggerKey := curator.IncidentKey("PodCrashLooping", workload, "prod-a")
	wantKnowledgeKey := curator.IncidentKey("PodCrashLooping", workload, "production")
	wantDupFP := curator.DupFingerprint(providers.Investigation{
		Resource:     workload,
		TriggerKey:   wantTriggerKey,
		KnowledgeKey: wantKnowledgeKey,
	})

	catDir := t.TempDir()
	stagingMD := fmt.Sprintf(`---
type: Incident
title: PodCrashLooping on apps/web
description: Staging crashloop runbook
resource: apps/web
environments: [staging]
fingerprint: %s
---
## Symptom

PodCrashLooping on apps/web container crashlooping

## Cause

Staging-only configmap mismatch caused web crashloop.

## Resolution

Reset staging configmap.
`, wantDupFP)
	if err := os.WriteFile(filepath.Join(catDir, "staging-web-crash.md"), []byte(stagingMD), 0o600); err != nil {
		t.Fatalf("write staging catalog entry: %v", err)
	}

	tokA := writeTokenFile(t, "token-prod-a")
	tokB := writeTokenFile(t, "token-prod-b")
	rerankFalse := false

	cfg := &config.Config{
		GitOps: config.GitOps{Engine: "flux"},
		Clusters: config.Clusters{
			ClusterLabels:            []string{"target_cluster", "cluster"},
			MaxInvestigationsPerHour: 10,
			Registry: []config.ClusterEntry{
				{
					Name:        "central",
					Environment: "production",
					Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
					Actions:     config.ClusterActions{Enabled: true},
				},
				{
					Name:                     "prod-a",
					Environment:              "production",
					Server:                   srvA.URL,
					CAData:                   tlsServerCertPEM(srvA),
					MaxInvestigationsPerHour: 2,
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokA,
					},
				},
				{
					Name:                     "prod-b",
					Environment:              "production",
					Server:                   srvB.URL,
					CAData:                   tlsServerCertPEM(srvB),
					MaxInvestigationsPerHour: 2,
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokB,
					},
				},
			},
		},
		Triggers: config.TriggerPolicy{
			Incidents: config.IncidentTrigger{
				Match: config.IncidentMatch{
					Severity: []string{"critical", "warning"},
				},
			},
		},
		Metrics: config.MetricsConfig{
			Endpoint: config.Endpoint{URL: vmSrv.URL},
			Flavor:   config.MetricsFlavorVictoriaMetric,
			Scope:    config.ScopeEnforce,
		},
		Logs: config.LogsConfig{
			Endpoint: config.Endpoint{URL: vlSrv.URL},
			Provider: config.LogsProviderVictoriaLogs,
			Scope:    config.ScopeEnforce,
		},
		Catalog: config.Catalog{
			Dir: catDir,
			InstantRecall: config.InstantRecall{
				Enabled:   true,
				MinScore:  0.1,
				SoloFloor: 0.1,
				MarginGap: 0.1,
				Rerank:    &rerankFalse,
			},
		},
		Actions: config.ActionPolicy{
			Mode: config.ActionApprove,
			Allow: config.ActionAllow{
				ReversibleOnly: true,
				MaxBlastRadius: 2,
				Namespaces:     []string{"apps"},
			},
		},
	}

	ctx := context.Background()
	sources := clusters.Sources{
		InCluster: func() (*rest.Config, error) {
			return &rest.Config{
				Host: srvCentral.URL,
				TLSClientConfig: rest.TLSClientConfig{
					CAData: []byte(tlsServerCertPEM(srvCentral)),
				},
			}, nil
		},
	}

	sc, err := buildServedClustersWith(ctx, cfg, sources, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClustersWith: %v", err)
	}
	if sc.ActionsCluster != "central" {
		t.Fatalf("ActionsCluster = %q, want %q", sc.ActionsCluster, "central")
	}

	commitSHA := strings.Repeat("a", 40)
	model := &mcE2EModel{
		responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "t1", Name: "pod_status", Args: `{"namespace":"apps"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "t2", Name: "query_metrics", Args: `{"query":"up"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "t3", Name: "query_logs", Args: `{"container":"web"}`}}},
			{ToolCalls: []providers.ToolCall{{
				ID:   "t4",
				Name: "submit_findings",
				Args: fmt.Sprintf(`{
					"confidence": 0.9,
					"verdict": "action_required",
					"affected_resource": {"kind": "Deployment", "namespace": "apps", "name": "web"},
					"root_causes": [{
						"summary": "memory limit regression in apps/web caused OOMKilled CrashLoopBackOff",
						"confidence": 0.9,
						"evidence": ["web-prod-a-0 CrashLoopBackOff", "OOMKilled container web"],
						"suggested_action": "suspend Kustomization apps/web and revert bad rollout"
					}],
					"actions": [
						{
							"description": "suspend apps/web Kustomization on prod-a",
							"op": "suspend",
							"blast_radius": 1,
							"target": {"kind": "Kustomization", "namespace": "apps", "name": "web"}
						},
						{
							"description": "revert bad GitOps commit",
							"op": "revert_pr",
							"change_ref": %q
						}
					]
				}`, commitSHA),
			}}},
			// Adversarial verify pass: keep the root cause so Curator.Curate drafts a PR.
			{ToolCalls: []providers.ToolCall{{
				ID:   "t5",
				Name: "submit_verdicts",
				Args: `{"verdicts":[{"index":0,"verdict":"keep"}]}`,
			}}},
		},
	}

	sharedTools, recall, cat := buildSharedTools(ctx, cfg, model, nil, discardLog())
	if recall == nil || cat == nil {
		t.Fatalf("buildSharedTools returned recall=%v cat=%v, want both non-nil", recall, cat)
	}

	// Pre-seed one prior open for prod-a's TriggerKey so Occurrences == 2 and
	// onInvestigationCompleteWithConfig exercises prior lookup against the
	// conflicting staging KB entry.
	ledgerPath := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(ledgerPath)
	if err != nil {
		t.Fatalf("outcome.New: %v", err)
	}
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fp-prior-0",
		TriggerKey:  wantTriggerKey,
		Cluster:     "prod-a",
		Environment: "production",
		At:          time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("seed prior open: %v", err)
	}

	forge := &mcE2ECurationForge{}
	cur := &curator.Curator{
		Forge:             forge,
		Catalog:           cat,
		DupScore:          5.0,
		MinConfidence:     0.7,
		ScopeEnvironments: true,
		Log:               discardLog(),
	}

	revertExec := &mcE2ERevertExec{}
	combined := CombineExecutors(sc.Executor, revertExec)
	guarded := action.NewClusterGuard(combined, sc.ActionsCluster)
	audited := action.NewAuditedExecutor(guarded, audit.Nop{})
	actionPolicy := action.New(cfg.Actions)
	approvals := action.NewApprovals(audited, actionPolicy, audit.Nop{}, discardLog())
	approvals.SetClusterAllowed(sc.ActionsAllowed)

	sink := newMCE2ENotifier()
	notifier := notify.NewMulti(discardLog(), sink)

	li := &investigate.LoopInvestigator{
		Model:   model,
		Tools:   sharedTools,
		Scopes:  sc.Scopes,
		Recall:  recall,
		Actions: actionPolicy,
		Verify:  true,
		Log:     discardLog(),
		OnComplete: func(found providers.Investigation) {
			onInvestigationCompleteWithConfig(ctx, cfg, found, ledger, cat, cur, notifier, nil, approvals, nil, discardLog())
		},
	}

	queue := investigate.NewQueue(li, discardLog())
	perCluster := make(map[string]*ratelimit.Window, len(cfg.Clusters.Registry))
	for _, entry := range cfg.Clusters.Registry {
		if limit := entry.Cap(cfg.Clusters); limit > 0 {
			perCluster[entry.Name] = ratelimit.New(limit, time.Hour)
		}
	}
	queue.ConfigureClusterLimits(perCluster)

	qctx, stopQueue := context.WithCancel(ctx)
	queueDone := make(chan struct{})
	go func() {
		defer close(queueDone)
		queue.Run(qctx)
	}()
	defer func() {
		stopQueue()
		<-queueDone
	}()

	cz := coalesce.New(coalesce.Config{
		Debounce: 5 * time.Second,
		MaxWait:  10 * time.Second,
		MaxBatch: 5,
		Cooldown: time.Minute,
	}, func(batch []investigate.Request) {
		queue.Enqueue(mergeBatch(batch))
	})

	pipe := source.NewPipeline(cfg, cz, nil, discardLog()).WithClusters(cfg.Clusters)

	webhookBody := []byte(`{
		"groupKey": "central:apps:PodCrashLooping",
		"alerts": [{
			"status": "firing",
			"fingerprint": "fp-prod-a-1",
			"startsAt": "2026-12-30T10:00:00Z",
			"labels": {
				"alertname": "PodCrashLooping",
				"severity": "critical",
				"namespace": "apps",
				"deployment": "web",
				"cluster": "central",
				"target_cluster": "prod-a",
				"environment": "staging"
			},
			"annotations": {
				"summary": "web pods are crashlooping on prod-a"
			}
		}]
	}`)

	decoded, err := (alertmanager.Source{}).Decode(webhookBody, nil)
	if err != nil {
		t.Fatalf("alertmanager.Source.Decode: %v", err)
	}
	pipe.Ingest(ctx, source.MatchGated, decoded)

	delivered := sink.wait(t)
	stopQueue()
	<-queueDone

	// 1. Cluster API routing: prod-a hit, prod-b untouched.
	if hitsA.Load() == 0 {
		t.Fatalf("prod-a K8s API hits = 0, want >= 1")
	}
	if hitsB.Load() != 0 {
		t.Fatalf("prod-b K8s API hits = %d, want 0", hitsB.Load())
	}

	// 2. Trusted seed prompt scope line (with registry environment overriding alert label).
	seed := model.seedPrompt()
	wantSeedLine := "Cluster: prod-a (environment: production)."
	if !strings.Contains(seed, wantSeedLine) {
		t.Fatalf("seed prompt missing %q:\n%s", wantSeedLine, seed)
	}

	// 3. Enforced VictoriaMetrics & VictoriaLogs scopes.
	vmMu.Lock()
	gotVMHits, gotVMExtra := vmQueryHits, slices.Clone(vmExtraLabels)
	vmMu.Unlock()
	if gotVMHits == 0 || !slices.Equal(gotVMExtra, []string{"cluster=prod-a"}) {
		t.Fatalf("VictoriaMetrics hits=%d extra_label=%q, want >=1 and [cluster=prod-a]", gotVMHits, gotVMExtra)
	}

	vlMu.Lock()
	gotVLHits, gotVLExtra := vlQueryHits, slices.Clone(vlExtraFilters)
	vlMu.Unlock()
	if gotVLHits == 0 || !slices.Equal(gotVLExtra, []string{`{"cluster":"prod-a"}`}) {
		t.Fatalf("VictoriaLogs hits=%d extra_filters=%q, want >=1 and [{\"cluster\":\"prod-a\"}]", gotVLHits, gotVLExtra)
	}

	// 4. Conflicting staging KB entry did NOT fire instant recall or prior quote.
	if delivered.Recalled {
		t.Fatalf("delivered.Recalled = true (entry %q), want false (staging entry out of scope)", delivered.RecalledEntry)
	}
	if delivered.Occurrences != 2 {
		t.Fatalf("delivered.Occurrences = %d, want 2 (pre-seeded prior open)", delivered.Occurrences)
	}
	if delivered.Prior != nil {
		t.Fatalf("delivered.Prior = %+v, want nil (staging entry must not be quoted for production)", delivered.Prior)
	}

	// 5. Curator drafted an entry with environments: [production] and KnowledgeKey-derived fingerprint.
	drafted := forge.entries()
	if len(drafted) != 1 {
		t.Fatalf("curator drafted %d entries, want 1", len(drafted))
	}
	if !slices.Equal(drafted[0].Environments, []string{"production"}) {
		t.Errorf("drafted.Environments = %v, want [production]", drafted[0].Environments)
	}
	if len(drafted[0].Clusters) != 0 {
		t.Errorf("drafted.Clusters = %v, want empty", drafted[0].Clusters)
	}
	if delivered.KnowledgeKey != wantKnowledgeKey {
		t.Errorf("delivered.KnowledgeKey = %q, want %q", delivered.KnowledgeKey, wantKnowledgeKey)
	}
	if drafted[0].Fingerprint != wantDupFP {
		t.Errorf("drafted.Fingerprint = %q, want %q (derived from KnowledgeKey)", drafted[0].Fingerprint, wantDupFP)
	}

	// 6. Outcome ledger durably recorded Cluster: "prod-a", Environment: "production".
	lastOpen := mcE2ELastLedgerOpen(t, ledgerPath)
	if lastOpen.Cluster != "prod-a" || lastOpen.Environment != "production" {
		t.Errorf("ledger open Cluster=%q Environment=%q, want prod-a / production", lastOpen.Cluster, lastOpen.Environment)
	}
	if lastOpen.TriggerKey != wantTriggerKey {
		t.Errorf("ledger open TriggerKey = %q, want %q", lastOpen.TriggerKey, wantTriggerKey)
	}

	// 7. Remote cluster op stayed a plain suggestion (ApprovalID == ""), while
	// revert_pr passes ClusterGuard.Preflight and can be offered for approval on prod-a.
	var suspendAct *providers.Action
	for i := range delivered.Actions {
		if delivered.Actions[i].Op == "suspend" {
			suspendAct = &delivered.Actions[i]
		}
	}
	if suspendAct == nil {
		t.Fatalf("expected suspend action in delivered.Actions, got %+v", delivered.Actions)
	}
	if suspendAct.Cluster != "prod-a" {
		t.Errorf("suspend action Cluster = %q, want prod-a", suspendAct.Cluster)
	}
	if suspendAct.ApprovalID != "" || suspendAct.NotOffered != "" {
		t.Errorf("remote suspend action ApprovalID=%q NotOffered=%q, want both empty (plain suggestion)", suspendAct.ApprovalID, suspendAct.NotOffered)
	}

	preflighter, ok := guarded.(action.Preflighter)
	if !ok {
		t.Fatalf("ClusterGuard %T does not implement action.Preflighter", guarded)
	}
	if err := preflighter.Preflight(ctx, *suspendAct); err == nil {
		t.Fatal("ClusterGuard.Preflight(remote suspend) = nil, want refusal")
	}

	remoteRevert := providers.Action{
		Op:          "revert_pr",
		Cluster:     "prod-a",
		Description: "revert bad GitOps commit",
		Revert:      &providers.RevertTarget{Repo: "org/gitops", CommitSHA: commitSHA},
	}
	if err := preflighter.Preflight(ctx, remoteRevert); err != nil {
		t.Fatalf("ClusterGuard.Preflight(remote revert_pr) = %v, want nil", err)
	}
	revertApprovalID, err := approvals.Offer(ctx, remoteRevert)
	if err != nil {
		t.Fatalf("approvals.Offer(remote revert_pr) = %v, want nil", err)
	}
	if revertApprovalID == "" {
		t.Fatal("approvals.Offer(remote revert_pr) returned empty ApprovalID")
	}
}

func TestMultiClusterE2EUnconfiguredAlertsThroughAlertmanager(t *testing.T) {
	t.Parallel()

	tokA := writeTokenFile(t, "token-prod-a")
	srvA := httptest.NewTLSServer(http.NotFoundHandler())
	defer srvA.Close()

	cfg := &config.Config{
		Clusters: config.Clusters{
			ClusterLabels: []string{"target_cluster", "cluster"},
			Registry: []config.ClusterEntry{
				{
					Name:        "prod-a",
					Environment: "production",
					Server:      srvA.URL,
					CAData:      tlsServerCertPEM(srvA),
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokA,
					},
				},
			},
		},
		Triggers: config.TriggerPolicy{
			Incidents: config.IncidentTrigger{
				Match: config.IncidentMatch{
					Severity: []string{"critical", "warning"},
				},
			},
		},
	}

	rig := newMissedRig(t)
	rig.m.withClusterLabels(cfg.Clusters.Labels())

	enq := &mcE2EEnqueuer{}
	pipe := source.NewPipeline(cfg, enq, nil, discardLog()).
		WithClusters(cfg.Clusters).
		WithUnrouted(rig.m.Add)

	webhookBody := []byte(`{
		"groupKey": "central:apps:PodCrashLooping",
		"alerts": [
			{
				"status": "firing",
				"fingerprint": "fp-unconf-b",
				"startsAt": "2026-12-30T10:00:00Z",
				"labels": {
					"alertname": "PodCrashLooping",
					"severity": "critical",
					"namespace": "apps",
					"deployment": "web",
					"cluster": "central",
					"target_cluster": "staging-b"
				}
			},
			{
				"status": "firing",
				"fingerprint": "fp-unconf-c",
				"startsAt": "2026-12-30T10:00:01Z",
				"labels": {
					"alertname": "PodCrashLooping",
					"severity": "critical",
					"namespace": "apps",
					"deployment": "web",
					"cluster": "central",
					"target_cluster": "staging-c"
				}
			},
			{
				"status": "firing",
				"fingerprint": "fp-unconf-low",
				"startsAt": "2026-12-30T10:00:02Z",
				"labels": {
					"alertname": "PodCrashLooping",
					"severity": "info",
					"namespace": "apps",
					"deployment": "web",
					"cluster": "central",
					"target_cluster": "staging-b"
				}
			}
		]
	}`)

	decoded, err := (alertmanager.Source{}).Decode(webhookBody, nil)
	if err != nil {
		t.Fatalf("alertmanager.Source.Decode: %v", err)
	}
	if len(decoded.Requests) != 3 {
		t.Fatalf("decoded requests = %d, want 3", len(decoded.Requests))
	}
	if decoded.Requests[0].TriggerKey != decoded.Requests[1].TriggerKey {
		t.Fatalf("expected shared cluster=central TriggerKey before routing: %q vs %q",
			decoded.Requests[0].TriggerKey, decoded.Requests[1].TriggerKey)
	}

	pipe.Ingest(context.Background(), source.MatchGated, decoded)

	if enq.count() != 0 {
		t.Fatalf("enqueued = %d, want 0 for unconfigured clusters", enq.count())
	}

	rig.fire(t)
	got := rig.sink.wait(t)
	if len(got.Alerts) != 2 || got.More != 0 {
		t.Fatalf("missed alerts = %+v (more=%d), want exactly 2 (low-severity alert must be skipped by policy)", got.Alerts, got.More)
	}
	reasons := []string{got.Alerts[0].Reason, got.Alerts[1].Reason}
	wantReasons := []string{
		`cluster "staging-b" is not configured`,
		`cluster "staging-c" is not configured`,
	}
	if !slices.Equal(reasons, wantReasons) {
		t.Fatalf("missed reasons = %v, want %v", reasons, wantReasons)
	}
}

func TestMultiClusterE2EBreakerDegradedContinuityAndRecovery(t *testing.T) {
	t.Parallel()

	var (
		down    atomic.Bool
		podHits atomic.Int32
	)
	down.Store(true)

	kubeSrv := httptest.NewUnstartedServer(mcE2EKubeHandler("recovered-pod-a", &podHits))
	kubeSrv.Listener = &mcE2EToggleListener{Listener: kubeSrv.Listener, down: &down}
	kubeSrv.StartTLS()
	defer kubeSrv.Close()

	var (
		vmMu          sync.Mutex
		vmExtraLabels []string
	)
	vmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/query" {
			vmMu.Lock()
			vmExtraLabels = slices.Clone(r.URL.Query()["extra_label"])
			vmMu.Unlock()
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up","cluster":"prod-a"},"value":[1700000000,"0"]}]}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer vmSrv.Close()

	var (
		vlMu           sync.Mutex
		vlExtraFilters []string
	)
	vlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/select/logsql/query" {
			body, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(body))
			vlMu.Lock()
			vlExtraFilters = slices.Clone(vals["extra_filters"])
			vlMu.Unlock()
			_, _ = io.WriteString(w, `{"_time":"2026-12-30T10:05:00Z","_msg":"connection refused upstream","cluster":"prod-a","kubernetes.pod_namespace":"apps","kubernetes.pod_name":"web-0"}`+"\n")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer vlSrv.Close()

	tokFile := writeTokenFile(t, "token-prod-a")
	cfg := &config.Config{
		GitOps: config.GitOps{Engine: "flux"},
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "prod-a",
					Environment: "production",
					Server:      kubeSrv.URL,
					CAData:      tlsServerCertPEM(kubeSrv),
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokFile,
					},
				},
			},
		},
		Metrics: config.MetricsConfig{
			Endpoint: config.Endpoint{URL: vmSrv.URL},
			Flavor:   config.MetricsFlavorVictoriaMetric,
			Scope:    config.ScopeEnforce,
		},
		Logs: config.LogsConfig{
			Endpoint: config.Endpoint{URL: vlSrv.URL},
			Provider: config.LogsProviderVictoriaLogs,
			Scope:    config.ScopeEnforce,
		},
	}

	ctx := context.Background()
	sc, err := buildServedClusters(ctx, cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters: %v", err)
	}

	model := &mcE2EModel{
		responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "c1", Name: "pod_status", Args: `{"namespace":"ns1"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "c2", Name: "pod_status", Args: `{"namespace":"ns2"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "c3", Name: "pod_status", Args: `{"namespace":"ns3"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "c4", Name: "pod_status", Args: `{"namespace":"ns4"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "c5", Name: "query_metrics", Args: `{"query":"up"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "c6", Name: "query_logs", Args: `{"container":"web"}`}}},
			{ToolCalls: []providers.ToolCall{{
				ID:   "c7",
				Name: "submit_findings",
				Args: `{"confidence":0.6,"verdict":"action_suggested","root_causes":[{"summary":"upstream connection failures seen in logs while cluster API was unreachable","confidence":0.6,"evidence":["connection refused upstream","up == 0"],"suggested_action":"restore cluster API connectivity and inspect upstream"}]}`,
			}}},
		},
	}

	sharedTools, _, _ := buildSharedTools(ctx, cfg, model, nil, discardLog())

	var delivered *providers.Investigation
	li := &investigate.LoopInvestigator{
		Model:      model,
		Tools:      sharedTools,
		Scopes:     sc.Scopes,
		Log:        discardLog(),
		OnComplete: func(inv providers.Investigation) { delivered = &inv },
	}

	req := investigate.Request{
		Source:   investigate.SourceAlert,
		Cluster:  "prod-a",
		Title:    "UpstreamConnectionRefused",
		Workload: providers.Workload{Namespace: "apps", Name: "web"},
	}
	if err := li.Investigate(ctx, req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if delivered == nil {
		t.Fatal("investigation was not delivered")
	}

	// Verify 4th pod_status fast-failed with circuit open and Unchecked recorded the gap.
	toolOuts := model.toolOutputs()
	if len(toolOuts) < 6 {
		t.Fatalf("tool outputs count = %d, want >= 6", len(toolOuts))
	}
	if !strings.Contains(toolOuts[3], "circuit open after 3 failures") {
		t.Fatalf("4th pod_status output = %q, want substring %q", toolOuts[3], "circuit open after 3 failures")
	}
	if !strings.Contains(toolOuts[4], "up") {
		t.Fatalf("query_metrics output = %q, want metric evidence", toolOuts[4])
	}
	if !strings.Contains(toolOuts[5], "connection refused upstream") {
		t.Fatalf("query_logs output = %q, want log evidence", toolOuts[5])
	}

	joinedGaps := strings.Join(delivered.Unchecked, "\n")
	if !strings.Contains(joinedGaps, `cluster "prod-a" unreachable`) || !strings.Contains(joinedGaps, "circuit open after 3 failures") {
		t.Fatalf("Investigation.Unchecked = %v, want unreachable gap with circuit open after 3 failures", delivered.Unchecked)
	}

	vmMu.Lock()
	gotVMExtra := slices.Clone(vmExtraLabels)
	vmMu.Unlock()
	if !slices.Equal(gotVMExtra, []string{"cluster=prod-a"}) {
		t.Fatalf("VictoriaMetrics extra_label = %q, want [cluster=prod-a]", gotVMExtra)
	}

	vlMu.Lock()
	gotVLExtra := slices.Clone(vlExtraFilters)
	vlMu.Unlock()
	if !slices.Equal(gotVLExtra, []string{`{"cluster":"prod-a"}`}) {
		t.Fatalf("VictoriaLogs extra_filters = %q, want [{\"cluster\":\"prod-a\"}]", gotVLExtra)
	}

	// Bring the remote K8s server back up: runProbes must bypass the open breaker,
	// set Health.Up = true, and Reset() the breaker so pod_status succeeds again.
	down.Store(false)

	pctx, cancelProbes := context.WithCancel(ctx)
	probesDone := make(chan struct{})
	go func() {
		defer close(probesDone)
		runProbes(pctx, sc, time.Hour, discardLog())
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sc.Health.Snapshot()["prod-a"].Up {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelProbes()
	<-probesDone

	if !sc.Health.Snapshot()["prod-a"].Up {
		t.Fatal("Health.Snapshot()[prod-a].Up = false, want true after recovery probe")
	}

	podStatus := mcE2EFindTool(t, sc.Scopes["prod-a"].Tools, "pod_status")
	out, err := podStatus.Call(ctx, `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("pod_status after probe recovery: %v", err)
	}
	if !strings.Contains(out, "recovered-pod-a") {
		t.Fatalf("pod_status output = %q, want recovered-pod-a", out)
	}
	if podHits.Load() != 1 {
		t.Fatalf("podHits = %d, want 1", podHits.Load())
	}

	t.Run("RestConfig combines EKS, ProxyURL, TLSServerName, and Breaker", func(t *testing.T) {
		t.Parallel()

		pki := newMCE2ETestPKI(t, "api.example.net")
		var (
			apiMu       sync.Mutex
			lastAuth    string
			lastUA      string
			proxyHits   atomic.Int32
			proxyDown   atomic.Bool
			tunnelConns sync.Mutex
			openConns   []net.Conn
		)

		apiSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiMu.Lock()
			lastAuth = r.Header.Get("Authorization")
			lastUA = r.Header.Get("User-Agent")
			apiMu.Unlock()
			if r.URL.Path == "/version" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"major":"1","minor":"35","gitVersion":"v1.35.0"}`))
				return
			}
			http.NotFound(w, r)
		}))
		apiSrv.TLS = &tls.Config{
			Certificates: []tls.Certificate{pki.leafCert},
			MinVersion:   tls.VersionTLS12,
		}
		apiSrv.StartTLS()
		defer apiSrv.Close()

		var wg sync.WaitGroup
		proxySrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
				return
			}
			proxyHits.Add(1)
			upConn, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				_ = upConn.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				_ = upConn.Close()
				return
			}
			tunnelConns.Lock()
			openConns = append(openConns, clientConn, upConn)
			tunnelConns.Unlock()

			_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = io.Copy(upConn, clientConn)
				_ = upConn.Close()
			}()
			go func() {
				defer wg.Done()
				_, _ = io.Copy(clientConn, upConn)
				_ = clientConn.Close()
			}()
		}))
		proxySrv.Listener = &mcE2EToggleListener{Listener: proxySrv.Listener, down: &proxyDown}
		proxySrv.Start()
		defer func() {
			proxySrv.Close()
			tunnelConns.Lock()
			for _, c := range openConns {
				_ = c.Close()
			}
			tunnelConns.Unlock()
			wg.Wait()
		}()

		roles := clusters.NewRoleCache(aws.Config{Region: "us-east-1"}, "runlore-e2e", (&mcE2EFakeSTS{}).factory)
		presigner := &mcE2EFakePresigner{
			url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=sig",
		}
		breaker := clusters.NewBreaker("prod-a", time.Now)

		entry := config.ClusterEntry{
			Name:          "prod-a",
			Environment:   "production",
			Server:        apiSrv.URL,
			TLSServerName: "api.example.net",
			CAData:        string(pki.caPEM),
			ProxyURL:      proxySrv.URL,
			Auth:          config.ClusterAuth{Type: config.ClusterAuthEKS},
			Cloud: &config.Cloud{
				Provider:    config.CloudAWS,
				Region:      "eu-central-1",
				ClusterName: "prod-a-eks",
				RoleARN:     "arn:aws:iam::111122223333:role/runlore",
			},
		}

		restCfg, err := clusters.RestConfig(entry, clusters.Sources{
			Roles:     roles,
			UserAgent: "runlore/e2e",
			Presign:   func(aws.Config) clusters.Presigner { return presigner },
			Breaker:   breaker,
		})
		if err != nil {
			t.Fatalf("clusters.RestConfig: %v", err)
		}

		cs, err := kubernetes.NewForConfig(restCfg)
		if err != nil {
			t.Fatalf("kubernetes.NewForConfig: %v", err)
		}
		ver, err := cs.Discovery().ServerVersion()
		if err != nil {
			t.Fatalf("ServerVersion through proxy + EKS + TLSServerName + Breaker: %v", err)
		}
		if ver.Major != "1" || ver.Minor != "35" {
			t.Fatalf("ServerVersion = %s.%s, want 1.35", ver.Major, ver.Minor)
		}
		if proxyHits.Load() == 0 {
			t.Fatal("proxy CONNECT hits = 0, want >= 1")
		}

		apiMu.Lock()
		gotAuth, gotUA := lastAuth, lastUA
		apiMu.Unlock()
		if !strings.HasPrefix(gotAuth, "Bearer k8s-aws-v1.") {
			t.Errorf("Authorization = %q, want prefix Bearer k8s-aws-v1.", gotAuth)
		}
		if !strings.Contains(gotUA, "runlore/e2e (cluster prod-a)") {
			t.Errorf("User-Agent = %q, want substring %q", gotUA, "runlore/e2e (cluster prod-a)")
		}

		// Close active tunnel and drop proxy connections, then drive raw HTTP
		// requests through rest.HTTPClientFor(restCfg) (bypassing client-go's
		// own retry-on-reset loop) to verify the Breaker opens on the 3rd
		// transport error and fast-fails on the 4th.
		proxyDown.Store(true)
		tunnelConns.Lock()
		for _, c := range openConns {
			_ = c.Close()
		}
		tunnelConns.Unlock()

		rawClient, err := rest.HTTPClientFor(restCfg)
		if err != nil {
			t.Fatalf("rest.HTTPClientFor: %v", err)
		}
		for i := 1; i <= 3; i++ {
			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, restCfg.Host+"/version", nil)
			if reqErr != nil {
				t.Fatalf("NewRequest: %v", reqErr)
			}
			resp, err := rawClient.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("call %d succeeded while proxy down, want transport error", i)
			}
			if strings.Contains(err.Error(), "circuit open") {
				t.Fatalf("call %d hit open circuit early: %v", i, err)
			}
		}
		req4, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, restCfg.Host+"/version", nil)
		if reqErr != nil {
			t.Fatalf("NewRequest: %v", reqErr)
		}
		resp4, fourthErr := rawClient.Do(req4)
		if resp4 != nil {
			_ = resp4.Body.Close()
		}
		if fourthErr == nil || !strings.Contains(fourthErr.Error(), "circuit open after 3 failures") {
			t.Fatalf("call 4 error = %v, want circuit open after 3 failures", fourthErr)
		}
	})
}
