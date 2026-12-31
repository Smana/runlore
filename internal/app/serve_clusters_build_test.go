// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
	argoexec "github.com/Smana/runlore/internal/executor/argocd"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/providers/gitops/argocd"
)

func tlsServerCertPEM(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	}))
}

func writeTokenFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	return p
}

func findTool(t *testing.T, tools []investigate.Tool, name string) investigate.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found in scope", name)
	return nil
}

func podListHandler(podName string, hits *atomic.Int32) http.HandlerFunc {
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
						Status:     corev1.PodStatus{Phase: corev1.PodRunning},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(list)
		default:
			http.NotFound(w, r)
		}
	}
}

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type scriptedModel struct {
	mu        sync.Mutex
	responses []providers.CompletionResponse
	idx       int
}

func (m *scriptedModel) Complete(_ context.Context, _ providers.CompletionRequest) (providers.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idx >= len(m.responses) {
		return providers.CompletionResponse{}, errors.New("scripted model exhausted")
	}
	resp := m.responses[m.idx]
	m.idx++
	return resp, nil
}

func TestBuildServedClustersFatalOnBadEntry(t *testing.T) {
	t.Parallel()

	t.Run("unreadable ca_file", func(t *testing.T) {
		t.Parallel()
		tokFile := writeTokenFile(t, "test-token")
		cfg := &config.Config{
			Clusters: config.Clusters{
				Registry: []config.ClusterEntry{
					{
						Name:        "bad-ca",
						Environment: "production",
						Server:      "https://127.0.0.1:6443",
						CAFile:      filepath.Join(t.TempDir(), "does-not-exist.crt"),
						Auth: config.ClusterAuth{
							Type:      config.ClusterAuthBearerTokenFile,
							TokenFile: tokFile,
						},
					},
				},
			},
		}

		sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
		if err == nil {
			t.Fatal("buildServedClusters() = nil error, want fatal error for missing ca_file")
		}
		if sc != nil {
			t.Fatalf("buildServedClusters() returned non-nil servedClusters on error: %+v", sc)
		}
		if !strings.Contains(err.Error(), "bad-ca") {
			t.Fatalf("error %q does not name entry %q", err.Error(), "bad-ca")
		}
	})

	t.Run("exec plugin kubeconfig", func(t *testing.T) {
		t.Parallel()
		kcPath := filepath.Join(t.TempDir(), "kubeconfig")
		const execKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: remote
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: remote
  context:
    cluster: remote
    user: exec-user
current-context: remote
users:
- name: exec-user
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: aws
`
		if err := os.WriteFile(kcPath, []byte(execKubeconfig), 0o600); err != nil {
			t.Fatalf("write kubeconfig: %v", err)
		}

		cfg := &config.Config{
			Clusters: config.Clusters{
				Registry: []config.ClusterEntry{
					{
						Name:        "exec-cluster",
						Environment: "staging",
						Auth: config.ClusterAuth{
							Type:       config.ClusterAuthKubeconfig,
							Kubeconfig: config.ClusterKubeconfig{Path: kcPath},
						},
					},
				},
			},
		}

		sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
		if err == nil {
			t.Fatal("buildServedClusters() = nil error, want fatal error for exec kubeconfig")
		}
		if sc != nil {
			t.Fatalf("buildServedClusters() returned non-nil servedClusters on error: %+v", sc)
		}
		if !strings.Contains(err.Error(), "exec-cluster") {
			t.Fatalf("error %q does not name entry %q", err.Error(), "exec-cluster")
		}
	})
}

func TestBuildServedClustersToleratesUnreachable(t *testing.T) {
	t.Parallel()

	// Grab a valid self-signed PEM certificate, then close the server immediately
	// so nothing listens and nothing can be dialed during build.
	tmpSrv := httptest.NewTLSServer(http.NotFoundHandler())
	caPEM := tlsServerCertPEM(tmpSrv)
	tmpSrv.Close()

	tokFile := writeTokenFile(t, "test-token")
	cfg := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "offline-prod",
					Environment: "production",
					Server:      "https://127.0.0.1:1",
					CAData:      caPEM,
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokFile,
					},
				},
			},
		},
	}

	sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters() unexpected error: %v", err)
	}
	if _, ok := sc.Scopes.For("offline-prod"); !ok {
		t.Fatal("expected scope for offline-prod")
	}
	if sc.Breakers["offline-prod"] == nil {
		t.Fatal("expected breaker for offline-prod")
	}
	if sc.ProbeClients["offline-prod"] == nil {
		t.Fatal("expected probe client for offline-prod")
	}
	if sc.Health == nil {
		t.Fatal("expected non-nil Health in multi-cluster mode")
	}
	snap := sc.Health.Snapshot()
	st, ok := snap["offline-prod"]
	if !ok {
		t.Fatal("expected offline-prod in Health snapshot")
	}
	if st.Up || st.Watched || st.WatchUp {
		t.Fatalf("initial health = %+v, want all false", st)
	}
}

func TestServedScopeToolsAreBoundToTheirCluster(t *testing.T) {
	t.Parallel()

	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewTLSServer(podListHandler("pod-from-a", &hitsA))
	defer srvA.Close()
	srvB := httptest.NewTLSServer(podListHandler("pod-from-b", &hitsB))
	defer srvB.Close()

	tokA := writeTokenFile(t, "token-a")
	tokB := writeTokenFile(t, "token-b")

	cfg := &config.Config{
		Clusters: config.Clusters{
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
				{
					Name:        "prod-b",
					Environment: "production",
					Server:      srvB.URL,
					CAData:      tlsServerCertPEM(srvB),
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokB,
					},
				},
			},
		},
	}

	sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters() error: %v", err)
	}

	scopeA, ok := sc.Scopes.For("prod-a")
	if !ok {
		t.Fatal("missing scope for prod-a")
	}
	scopeB, ok := sc.Scopes.For("prod-b")
	if !ok {
		t.Fatal("missing scope for prod-b")
	}

	toolA := findTool(t, scopeA.Tools, "pod_status")
	toolB := findTool(t, scopeB.Tools, "pod_status")

	outA, err := toolA.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("scope prod-a pod_status error: %v", err)
	}
	if !strings.Contains(outA, "pod-from-a") {
		t.Fatalf("scope prod-a pod_status output = %q, want pod-from-a", outA)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 0 {
		t.Fatalf("after prod-a call: hitsA=%d hitsB=%d, want 1 and 0", hitsA.Load(), hitsB.Load())
	}

	outB, err := toolB.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("scope prod-b pod_status error: %v", err)
	}
	if !strings.Contains(outB, "pod-from-b") {
		t.Fatalf("scope prod-b pod_status output = %q, want pod-from-b", outB)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("after prod-b call: hitsA=%d hitsB=%d, want 1 and 1", hitsA.Load(), hitsB.Load())
	}
}

func TestUnreachableClusterBecomesGap(t *testing.T) {
	t.Parallel()

	closedSrv := httptest.NewTLSServer(http.NotFoundHandler())
	caPEM := tlsServerCertPEM(closedSrv)
	closedURL := closedSrv.URL
	closedSrv.Close()

	tokFile := writeTokenFile(t, "test-token")
	cfg := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "a",
					Environment: "production",
					Server:      closedURL,
					CAData:      caPEM,
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokFile,
					},
				},
			},
		},
	}

	sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters() error: %v", err)
	}

	// Verify direct 4-call breaker transition on the scope's pod_status tool:
	// 3 transport errors open the breaker, and the 4th fails fast with circuit-open.
	scope, ok := sc.Scopes.For("a")
	if !ok {
		t.Fatal("missing scope for cluster a")
	}
	podStatus := findTool(t, scope.Tools, "pod_status")
	for i := 1; i <= 3; i++ {
		_, callErr := podStatus.Call(context.Background(), `{"namespace":"apps"}`)
		if callErr == nil {
			t.Fatalf("call %d succeeded against closed server, want transport error", i)
		}
		if strings.Contains(callErr.Error(), "circuit open") {
			t.Fatalf("call %d unexpectedly hit open circuit early: %v", i, callErr)
		}
	}
	_, fourthErr := podStatus.Call(context.Background(), `{"namespace":"apps"}`)
	if fourthErr == nil {
		t.Fatal("call 4 succeeded, want circuit-open error")
	}
	if !strings.Contains(fourthErr.Error(), "circuit open after 3 failures") {
		t.Fatalf("call 4 error = %q, want substring %q", fourthErr.Error(), "circuit open after 3 failures")
	}

	// Reset the breaker and run a full LoopInvestigator pass with a scripted model
	// calling pod_status 4 times against the closed server to verify the unreachable
	// cluster surfaces in Investigation.Unchecked and the investigation still delivers.
	sc.Breakers["a"].Reset()

	model := &scriptedModel{
		responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "1", Name: "pod_status", Args: `{"namespace":"ns1"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "2", Name: "pod_status", Args: `{"namespace":"ns2"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "3", Name: "pod_status", Args: `{"namespace":"ns3"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "4", Name: "pod_status", Args: `{"namespace":"ns4"}`}}},
			{ToolCalls: []providers.ToolCall{{
				ID:   "5",
				Name: "submit_findings",
				Args: `{"confidence":0.2,"verdict":"inconclusive","root_causes":[{"summary":"cluster API unreachable","confidence":0.2,"evidence":["pod_status failed"],"suggested_action":"check API connectivity"}]}`,
			}}},
		},
	}

	var delivered *providers.Investigation
	li := &investigate.LoopInvestigator{
		Model:      model,
		Scopes:     sc.Scopes,
		Log:        discardLog(),
		OnComplete: func(inv providers.Investigation) { delivered = &inv },
	}

	req := investigate.Request{
		Source:   investigate.SourceAlert,
		Cluster:  "a",
		Title:    "PodCrashLooping",
		Workload: providers.Workload{Namespace: "apps", Name: "web"},
	}
	if err := li.Investigate(context.Background(), req); err != nil {
		t.Fatalf("Investigate() error: %v", err)
	}
	if delivered == nil {
		t.Fatal("investigation was not delivered")
	}
	joinedGaps := strings.Join(delivered.Unchecked, "\n")
	if !strings.Contains(joinedGaps, `cluster "a" unreachable`) || !strings.Contains(joinedGaps, "circuit open after 3 failures") {
		t.Fatalf("Investigation.Unchecked = %v, want gap mentioning cluster \"a\" unreachable and circuit open after 3 failures", delivered.Unchecked)
	}
}

func TestBuildServedClustersProbesBypassBreaker(t *testing.T) {
	t.Parallel()

	var podHits atomic.Int32
	srv := httptest.NewTLSServer(podListHandler("healthy-pod", &podHits))
	defer srv.Close()

	tokFile := writeTokenFile(t, "test-token")
	cfg := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "prod-a",
					Environment: "production",
					Server:      srv.URL,
					CAData:      tlsServerCertPEM(srv),
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: tokFile,
					},
				},
			},
		},
	}

	sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters() error: %v", err)
	}

	// Force the cluster's circuit breaker open via 3 synthetic transport errors.
	breaker := sc.Breakers["prod-a"]
	failingRT := breaker.Wrap(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}))
	for i := 0; i < 3; i++ {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/version", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := failingRT.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("synthetic failure %d unexpectedly succeeded", i+1)
		}
	}

	// Investigation tool must fail fast while the breaker is open without hitting srv.
	podStatus := findTool(t, sc.Scopes["prod-a"].Tools, "pod_status")
	_, err = podStatus.Call(context.Background(), `{"namespace":"apps"}`)
	if err == nil || !strings.Contains(err.Error(), "circuit open after 3 failures") {
		t.Fatalf("pod_status while breaker open: err = %v, want circuit open", err)
	}
	if podHits.Load() != 0 {
		t.Fatalf("podHits = %d while breaker open, want 0", podHits.Load())
	}

	// Run the real probe loop: ProbeClients["prod-a"] uses the unwrapped baseRest,
	// so it bypasses the open breaker, succeeds against srv, updates Health, and
	// calls breaker.Reset().
	pctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProbes(pctx, sc, time.Hour, discardLog())
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sc.Health.Snapshot()["prod-a"].Up {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if !sc.Health.Snapshot()["prod-a"].Up {
		t.Fatal("Health.Snapshot()[prod-a].Up = false, want true after probe bypassed open breaker")
	}

	// Because runProbes called breaker.Reset(), the investigation tool now succeeds.
	out, err := podStatus.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("pod_status after probe reset: unexpected error: %v", err)
	}
	if !strings.Contains(out, "healthy-pod") {
		t.Fatalf("pod_status output = %q, want healthy-pod", out)
	}
	if podHits.Load() != 1 {
		t.Fatalf("podHits = %d after probe reset, want 1", podHits.Load())
	}
}

func TestBuildServedClustersUsesEntryEngineForExecutor(t *testing.T) {
	t.Parallel()

	var gitopsNode yaml.Node
	if err := yaml.Unmarshal([]byte("enabled: true\n"), &gitopsNode); err != nil {
		t.Fatalf("unmarshal gitops source node: %v", err)
	}
	watchFalse := false

	unwatchedSrv := httptest.NewTLSServer(http.NotFoundHandler())
	unwatchedCA := tlsServerCertPEM(unwatchedSrv)
	unwatchedSrv.Close()

	cfg := &config.Config{
		GitOps:  config.GitOps{Engine: "flux"},
		Sources: map[string]yaml.Node{"gitops": gitopsNode},
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "platform",
					Environment: "production",
					Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
					GitOps:      config.ClusterGitOps{Engine: "argocd"},
					Actions:     config.ClusterActions{Enabled: true},
				},
				{
					Name:        "unwatched",
					Environment: "staging",
					Server:      "https://127.0.0.1:1",
					CAData:      unwatchedCA,
					Auth: config.ClusterAuth{
						Type:      config.ClusterAuthBearerTokenFile,
						TokenFile: writeTokenFile(t, "tok"),
					},
					GitOps: config.ClusterGitOps{Watch: &watchFalse},
				},
			},
		},
	}

	sources := clusters.Sources{
		InCluster: func() (*rest.Config, error) {
			return &rest.Config{Host: "https://127.0.0.1:1"}, nil
		},
	}

	sc, err := buildServedClustersWith(context.Background(), cfg, sources, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClustersWith() error: %v", err)
	}

	if sc.ActionsCluster != "platform" {
		t.Fatalf("ActionsCluster = %q, want %q", sc.ActionsCluster, "platform")
	}
	if !sc.ActionsAllowed("platform") {
		t.Fatal("ActionsAllowed(platform) = false, want true")
	}
	if sc.ActionsAllowed("unwatched") || sc.ActionsAllowed("") {
		t.Fatal("ActionsAllowed() returned true for non-actions cluster")
	}
	if _, ok := sc.Executor.(*argoexec.Executor); !ok {
		t.Fatalf("Executor = %T, want *argocd.Executor (per-entry gitops.engine override)", sc.Executor)
	}

	// Verify per-entry engine also applies to the GitOps watch provider and probe permissions.
	if _, ok := sc.WatchGitOps["platform"].(*argocd.Provider); !ok {
		t.Fatalf("WatchGitOps[platform] = %T, want *argocd.Provider", sc.WatchGitOps["platform"])
	}
	if _, exists := sc.WatchGitOps["unwatched"]; exists {
		t.Fatal("WatchGitOps[unwatched] should not exist when entry.gitops.watch=false")
	}
	if len(sc.WatchEntries) != 1 || sc.WatchEntries[0].Name != "platform" {
		t.Fatalf("WatchEntries = %+v, want single entry platform", sc.WatchEntries)
	}

	// Followers must not emit runlore_cluster_watch_up until MarkWatchesActive is called on leader.
	if sc.Health.Snapshot()["platform"].Watched {
		t.Fatal("Health.Snapshot()[platform].Watched = true before MarkWatchesActive")
	}
	sc.MarkWatchesActive()
	if !sc.Health.Snapshot()["platform"].Watched {
		t.Fatal("Health.Snapshot()[platform].Watched = false after MarkWatchesActive")
	}
	if sc.Health.Snapshot()["unwatched"].Watched {
		t.Fatal("Health.Snapshot()[unwatched].Watched = true for unwatched cluster")
	}

	var sawArgoPerm bool
	for _, p := range sc.ProbePerms["platform"] {
		if p.Group == "argoproj.io" && p.Resource == "applications" {
			sawArgoPerm = true
		}
	}
	if !sawArgoPerm {
		t.Fatalf("ProbePerms[platform] = %v, want argoproj.io applications watch permission", sc.ProbePerms["platform"])
	}
}

func TestProbeLoopSetsHealth(t *testing.T) {
	t.Parallel()

	health := clusters.NewHealth([]string{"a", "b"})
	breakerA := clusters.NewBreaker("a", time.Now)
	breakerB := clusters.NewBreaker("b", time.Now)

	var (
		mu      sync.Mutex
		pass    int
		results = map[string]clusters.ProbeResult{
			"a": {Cluster: "a", Reachable: true, Version: "v1.35.0"},
			"b": {Cluster: "b", Reachable: false, Err: errors.New("dial timeout")},
		}
	)
	passDone := make(chan int, 16)
	var perPassMu sync.Mutex
	seenInPass := 0

	var logBuf syncedBuffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	sc := &servedClusters{
		Health:   health,
		Breakers: map[string]*clusters.Breaker{"a": breakerA, "b": breakerB},
		ProbeClients: map[string]kubernetes.Interface{
			"a": nil,
			"b": nil,
		},
		ProbePerms: map[string][]clusters.Permission{
			"a": {{Verb: "list", Resource: "pods"}},
			"b": {{Verb: "list", Resource: "pods"}},
		},
		ProbeFn: func(_ context.Context, _ kubernetes.Interface, cluster string, _ []clusters.Permission) clusters.ProbeResult {
			mu.Lock()
			res := results[cluster]
			mu.Unlock()

			perPassMu.Lock()
			seenInPass++
			if seenInPass == 2 {
				pass++
				cur := pass
				seenInPass = 0
				perPassMu.Unlock()
				select {
				case passDone <- cur:
				default:
				}
			} else {
				perPassMu.Unlock()
			}
			return res
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProbes(ctx, sc, 25*time.Millisecond, log)
	}()

	waitPass := func(target int) {
		t.Helper()
		timeout := time.NewTimer(5 * time.Second)
		defer timeout.Stop()
		for {
			select {
			case p := <-passDone:
				if p >= target {
					return
				}
			case <-timeout.C:
				t.Fatalf("timed out waiting for probe pass %d", target)
			}
		}
	}

	// Pass 1: a=up, b=down.
	waitPass(1)
	// Wait briefly for goroutines to finish SetProbe + log after ProbeFn returned.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := health.Snapshot()
		if snap["a"].Up && !snap["b"].Up && strings.Count(logBuf.String(), `msg="cluster state"`) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	snap := health.Snapshot()
	if !snap["a"].Up || snap["b"].Up {
		t.Fatalf("after pass 1: snapshot = %+v, want a.Up=true b.Up=false", snap)
	}
	if got := strings.Count(logBuf.String(), `msg="cluster state"`); got != 2 {
		t.Fatalf("after pass 1: state log count = %d, want 2\nlogs:\n%s", got, logBuf.String())
	}

	// Pass 2: unchanged state must NOT emit any additional state logs.
	waitPass(2)
	time.Sleep(15 * time.Millisecond)
	if got := strings.Count(logBuf.String(), `msg="cluster state"`); got != 2 {
		t.Fatalf("after unchanged pass 2: state log count = %d, want still 2\nlogs:\n%s", got, logBuf.String())
	}

	// Pass 3: a gains a missing permission, b recovers -> both must log state transitions.
	mu.Lock()
	results["a"] = clusters.ProbeResult{
		Cluster:   "a",
		Reachable: true,
		Version:   "v1.35.0",
		Missing:   []clusters.Permission{{Verb: "list", Resource: "pods"}},
	}
	results["b"] = clusters.ProbeResult{
		Cluster:   "b",
		Reachable: true,
		Version:   "v1.35.0",
	}
	mu.Unlock()

	waitPass(4)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap = health.Snapshot()
		if snap["a"].Up && snap["b"].Up && strings.Count(logBuf.String(), `msg="cluster state"`) == 4 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	<-done

	snap = health.Snapshot()
	if !snap["a"].Up || !snap["b"].Up {
		t.Fatalf("after recovery: snapshot = %+v, want both Up=true", snap)
	}
	logs := logBuf.String()
	if got := strings.Count(logs, `msg="cluster state"`); got != 4 {
		t.Fatalf("final state log count = %d, want 4\nlogs:\n%s", got, logs)
	}
	if !strings.Contains(logs, "list pods") {
		t.Fatalf("expected missing permission 'list pods' in logs:\n%s", logs)
	}
}

func TestBuildServedClustersSingleCluster(t *testing.T) {
	t.Setenv("KUBECONFIG", writeLoopbackKubeconfig(t))

	cfg := &config.Config{
		GitOps: config.GitOps{Engine: "flux"},
	}

	sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters(single-cluster) error: %v", err)
	}
	if sc.Health != nil {
		t.Fatalf("single-cluster Health = %+v, want nil", sc.Health)
	}
	if _, ok := sc.Scopes.For(""); !ok {
		t.Fatal("single-cluster mode must populate empty-key scope")
	}
	if sc.WatchGitOps[""] == nil {
		t.Fatal("single-cluster mode with kubeconfig must populate WatchGitOps[\"\"]")
	}
	if sc.Executor == nil {
		t.Fatal("single-cluster mode with kubeconfig must populate Executor")
	}
	if sc.ActionsAllowed("") {
		t.Fatal("ActionsAllowed(\"\") = true, want false when ActionsCluster is empty")
	}
	// MarkWatchesActive is a safe no-op in single-cluster mode.
	sc.MarkWatchesActive()

	// Verify Watch=true overrides disabled top-level sources.gitops.
	watchTrue := true
	cfgMulti := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "opt-in",
					Environment: "dev",
					Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
					GitOps:      config.ClusterGitOps{Watch: &watchTrue},
				},
			},
		},
	}
	scMulti, err := buildServedClustersWith(context.Background(), cfgMulti, clusters.Sources{
		InCluster: func() (*rest.Config, error) {
			return &rest.Config{Host: "https://127.0.0.1:1"}, nil
		},
	}, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClustersWith(watch opt-in) error: %v", err)
	}
	if scMulti.WatchGitOps["opt-in"] == nil {
		t.Fatal("expected WatchGitOps[opt-in] when entry.gitops.watch=true")
	}
	if fmt.Sprint(scMulti.WatchEntries[0].Name) != "opt-in" {
		t.Fatalf("WatchEntries = %+v, want opt-in", scMulti.WatchEntries)
	}
}

func probePodLogNamespaces(perms []clusters.Permission) []string {
	var out []string
	for _, p := range perms {
		if p.Resource == "pods" && p.Subresource == "log" {
			out = append(out, p.Namespace)
		}
	}
	return out
}

func newSSARTestServer(t *testing.T, allowPodLogNS map[string]bool) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu       sync.Mutex
		probedNS []string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"35","gitVersion":"v1.35.0"}`))
		case "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var req authorizationv1.SelfSubjectAccessReview
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			allowed := true
			if ra := req.Spec.ResourceAttributes; ra != nil && ra.Resource == "pods" && ra.Subresource == "log" {
				mu.Lock()
				probedNS = append(probedNS, ra.Namespace)
				mu.Unlock()
				allowed = allowPodLogNS[ra.Namespace]
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(authorizationv1.SelfSubjectAccessReview{
				TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectAccessReview"},
				Status:   authorizationv1.SubjectAccessReviewStatus{Allowed: allowed},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(probedNS)
	}
}

func TestBuildServedClustersPerClusterProbeLogNamespaces(t *testing.T) {
	t.Parallel()

	t.Run("global populated with per-cluster inherit override and disable", func(t *testing.T) {
		t.Parallel()

		hubSrv, hubProbed := newSSARTestServer(t, map[string]bool{"flux-system": true})
		spokeASrv, spokeAProbed := newSSARTestServer(t, map[string]bool{"payments": true, "orders": true})
		spokeBSrv, spokeBProbed := newSSARTestServer(t, map[string]bool{})

		cfg := &config.Config{
			GitOps:        config.GitOps{Engine: "flux"},
			Investigation: config.Investigation{PodLogNamespaces: []string{"flux-system"}},
			Clusters: config.Clusters{
				Registry: []config.ClusterEntry{
					{
						Name:        "hub",
						Environment: "production",
						Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
					},
					{
						Name:             "spoke-a",
						Environment:      "production",
						Server:           spokeASrv.URL,
						CAData:           tlsServerCertPEM(spokeASrv),
						Auth:             config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-a")},
						PodLogNamespaces: []string{"payments", "orders"},
					},
					{
						Name:             "spoke-b",
						Environment:      "staging",
						Server:           spokeBSrv.URL,
						CAData:           tlsServerCertPEM(spokeBSrv),
						Auth:             config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-b")},
						PodLogNamespaces: []string{},
					},
				},
			},
		}

		sources := clusters.Sources{
			InCluster: func() (*rest.Config, error) {
				return &rest.Config{
					Host:            hubSrv.URL,
					TLSClientConfig: rest.TLSClientConfig{CAData: []byte(tlsServerCertPEM(hubSrv))},
				}, nil
			},
		}

		sc, err := buildServedClustersWith(context.Background(), cfg, sources, nil, discardLog())
		if err != nil {
			t.Fatalf("buildServedClustersWith() error: %v", err)
		}

		if got := probePodLogNamespaces(sc.ProbePerms["hub"]); !slices.Equal(got, []string{"flux-system"}) {
			t.Errorf("ProbePerms[hub] pods/log namespaces = %v, want [flux-system]", got)
		}
		if got := probePodLogNamespaces(sc.ProbePerms["spoke-a"]); !slices.Equal(got, []string{"payments", "orders"}) {
			t.Errorf("ProbePerms[spoke-a] pods/log namespaces = %v, want [payments orders]", got)
		}
		if got := probePodLogNamespaces(sc.ProbePerms["spoke-b"]); len(got) != 0 {
			t.Errorf("ProbePerms[spoke-b] pods/log namespaces = %v, want empty", got)
		}

		var logBuf syncedBuffer
		log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		pctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runProbes(pctx, sc, time.Hour, log)
		}()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap := sc.Health.Snapshot()
			if snap["hub"].Up && snap["spoke-a"].Up && snap["spoke-b"].Up &&
				strings.Count(logBuf.String(), `msg="cluster state"`) == 3 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		<-done

		snap := sc.Health.Snapshot()
		for _, name := range []string{"hub", "spoke-a", "spoke-b"} {
			if !snap[name].Up {
				t.Errorf("Health.Snapshot()[%s].Up = false, want true", name)
			}
		}
		if logs := logBuf.String(); strings.Contains(logs, "pods/log") {
			t.Errorf("probe logs reported missing pods/log permission:\n%s", logs)
		}

		if got := hubProbed(); !slices.Equal(got, []string{"flux-system"}) {
			t.Errorf("hub SSAR pods/log namespaces = %v, want [flux-system]", got)
		}
		if got := spokeAProbed(); !slices.Equal(got, []string{"payments", "orders"}) {
			t.Errorf("spoke-a SSAR pods/log namespaces = %v, want [payments orders]", got)
		}
		if got := spokeBProbed(); len(got) != 0 {
			t.Errorf("spoke-b SSAR pods/log namespaces = %v, want none", got)
		}
	})

	t.Run("global explicit empty disables pods/log unless cluster overrides", func(t *testing.T) {
		t.Parallel()

		tmpSrv := httptest.NewTLSServer(http.NotFoundHandler())
		caPEM := tlsServerCertPEM(tmpSrv)
		tmpSrv.Close()

		cfg := &config.Config{
			GitOps:        config.GitOps{Engine: "flux"},
			Investigation: config.Investigation{PodLogNamespaces: []string{}},
			Clusters: config.Clusters{
				Registry: []config.ClusterEntry{
					{
						Name:        "inherit-disabled",
						Environment: "production",
						Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
					},
					{
						Name:             "opt-in-spoke",
						Environment:      "production",
						Server:           "https://127.0.0.1:1",
						CAData:           caPEM,
						Auth:             config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok")},
						PodLogNamespaces: []string{"payments"},
					},
				},
			},
		}

		sources := clusters.Sources{
			InCluster: func() (*rest.Config, error) {
				return &rest.Config{Host: "https://127.0.0.1:1"}, nil
			},
		}

		sc, err := buildServedClustersWith(context.Background(), cfg, sources, nil, discardLog())
		if err != nil {
			t.Fatalf("buildServedClustersWith() error: %v", err)
		}

		if got := probePodLogNamespaces(sc.ProbePerms["inherit-disabled"]); len(got) != 0 {
			t.Errorf("ProbePerms[inherit-disabled] pods/log namespaces = %v, want empty", got)
		}
		if got := probePodLogNamespaces(sc.ProbePerms["opt-in-spoke"]); !slices.Equal(got, []string{"payments"}) {
			t.Errorf("ProbePerms[opt-in-spoke] pods/log namespaces = %v, want [payments]", got)
		}
	})

	t.Run("global omitted falls back to engine default unless cluster disables", func(t *testing.T) {
		t.Parallel()

		tmpSrv := httptest.NewTLSServer(http.NotFoundHandler())
		caPEM := tlsServerCertPEM(tmpSrv)
		tmpSrv.Close()

		cfg := &config.Config{
			GitOps: config.GitOps{Engine: "flux"},
			Clusters: config.Clusters{
				Registry: []config.ClusterEntry{
					{
						Name:        "flux-default",
						Environment: "production",
						Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
					},
					{
						Name:        "argo-default",
						Environment: "production",
						Server:      "https://127.0.0.1:1",
						CAData:      caPEM,
						Auth:        config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-argo")},
						GitOps:      config.ClusterGitOps{Engine: "argocd"},
					},
					{
						Name:             "disabled-spoke",
						Environment:      "staging",
						Server:           "https://127.0.0.1:1",
						CAData:           caPEM,
						Auth:             config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-dis")},
						PodLogNamespaces: []string{},
					},
				},
			},
		}

		sources := clusters.Sources{
			InCluster: func() (*rest.Config, error) {
				return &rest.Config{Host: "https://127.0.0.1:1"}, nil
			},
		}

		sc, err := buildServedClustersWith(context.Background(), cfg, sources, nil, discardLog())
		if err != nil {
			t.Fatalf("buildServedClustersWith() error: %v", err)
		}

		if got := probePodLogNamespaces(sc.ProbePerms["flux-default"]); !slices.Equal(got, []string{"flux-system"}) {
			t.Errorf("ProbePerms[flux-default] pods/log namespaces = %v, want [flux-system]", got)
		}
		if got := probePodLogNamespaces(sc.ProbePerms["argo-default"]); !slices.Equal(got, []string{"argocd"}) {
			t.Errorf("ProbePerms[argo-default] pods/log namespaces = %v, want [argocd]", got)
		}
		if got := probePodLogNamespaces(sc.ProbePerms["disabled-spoke"]); len(got) != 0 {
			t.Errorf("ProbePerms[disabled-spoke] pods/log namespaces = %v, want empty", got)
		}
	})
}
