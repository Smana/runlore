// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/telemetry"
)

// TestMultiClusterWatchUpMetricsE2E verifies end-to-end that scraping /metrics
// reports runlore_cluster_watch_up{cluster="..."} accurately across multiple
// registry clusters:
//   - flux-no-helm: Flux Kustomizations healthy (WatchList bookmark) + HelmReleases 404 -> 1
//   - argo-forbidden: Argo CD List 200 + Watch 403 Forbidden -> 0
//   - argo-healthy: Argo CD standard List + Watch (0 objects, WatchList rejected) -> 1
//   - unwatched: gitops.watch=false -> no runlore_cluster_watch_up series emitted
//   - after leadership demotion (MarkWatchesInactive), no runlore_cluster_watch_up series
//     is emitted even if a late watch callback arrives.
func TestMultiClusterWatchUpMetricsE2E(t *testing.T) {
	t.Cleanup(func() { otel.SetMeterProvider(noop.NewMeterProvider()) })

	metricsHandler, shutdown, err := telemetry.Setup(context.Background())
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	// Cluster 1: Flux with Kustomizations supporting WatchList (0 objects + initial-events-end bookmark),
	// and HelmReleases CRD not installed (404 NotFound).
	fluxSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/kustomize.toolkit.fluxcd.io/v1/kustomizations":
			if r.URL.Query().Get("watch") == "true" {
				w.WriteHeader(http.StatusOK)
				if r.URL.Query().Get("sendInitialEvents") == "true" {
					_, _ = fmt.Fprintln(w, `{"type":"BOOKMARK","object":{"apiVersion":"kustomize.toolkit.fluxcd.io/v1","kind":"Kustomization","metadata":{"resourceVersion":"1","annotations":{"k8s.io/initial-events-end":"true"}}}}`)
				}
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"kustomize.toolkit.fluxcd.io/v1","kind":"KustomizationList","metadata":{"resourceVersion":"1"},"items":[]}`))
		case "/apis/helm.toolkit.fluxcd.io/v2/helmreleases":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"the server could not find the requested resource","reason":"NotFound","code":404}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fluxSrv.Close()

	// Cluster 2: Argo CD where List returns 200 OK (with 1 app) but Watch returns 403 Forbidden.
	argoForbiddenSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/apis/argoproj.io/v1alpha1/applications" {
			if r.URL.Query().Get("watch") == "true" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"applications.argoproj.io is forbidden: watch denied","reason":"Forbidden","code":403}`))
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"ApplicationList","metadata":{"resourceVersion":"1"},"items":[{"apiVersion":"argoproj.io/v1alpha1","kind":"Application","metadata":{"name":"web","namespace":"argocd","resourceVersion":"1"}}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer argoForbiddenSrv.Close()

	// Cluster 3: Argo CD rejecting WatchList (400) and succeeding on standard List + Watch (0 objects).
	argoHealthySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/apis/argoproj.io/v1alpha1/applications" {
			if r.URL.Query().Get("watch") == "true" {
				if r.URL.Query().Get("sendInitialEvents") == "true" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"sendInitialEvents is forbidden for watch","reason":"BadRequest","code":400}`))
					return
				}
				w.WriteHeader(http.StatusOK)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"ApplicationList","metadata":{"resourceVersion":"1"},"items":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer argoHealthySrv.Close()

	// Cluster 4: Unwatched cluster.
	unwatchedSrv := httptest.NewTLSServer(http.NotFoundHandler())
	defer unwatchedSrv.Close()

	var gitopsNode yaml.Node
	if err := yaml.Unmarshal([]byte("enabled: true\n"), &gitopsNode); err != nil {
		t.Fatalf("unmarshal gitops source node: %v", err)
	}
	watchFalse := false

	cfg := &config.Config{
		GitOps:  config.GitOps{Engine: "flux"},
		Sources: map[string]yaml.Node{"gitops": gitopsNode},
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{
					Name:        "flux-no-helm",
					Environment: "production",
					Server:      fluxSrv.URL,
					CAData:      tlsServerCertPEM(fluxSrv),
					Auth:        config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-flux")},
					GitOps:      config.ClusterGitOps{Engine: "flux"},
				},
				{
					Name:        "argo-forbidden",
					Environment: "production",
					Server:      argoForbiddenSrv.URL,
					CAData:      tlsServerCertPEM(argoForbiddenSrv),
					Auth:        config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-argo-403")},
					GitOps:      config.ClusterGitOps{Engine: "argocd"},
				},
				{
					Name:        "argo-healthy",
					Environment: "staging",
					Server:      argoHealthySrv.URL,
					CAData:      tlsServerCertPEM(argoHealthySrv),
					Auth:        config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-argo-ok")},
					GitOps:      config.ClusterGitOps{Engine: "argocd"},
				},
				{
					Name:        "unwatched",
					Environment: "dev",
					Server:      unwatchedSrv.URL,
					CAData:      tlsServerCertPEM(unwatchedSrv),
					Auth:        config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-unwatched")},
					GitOps:      config.ClusterGitOps{Watch: &watchFalse},
				},
			},
		},
	}

	sc, err := buildServedClusters(context.Background(), cfg, nil, discardLog())
	if err != nil {
		t.Fatalf("buildServedClusters: %v", err)
	}
	if err := telemetry.RegisterClusterGauges(sc.Health.Snapshot); err != nil {
		t.Fatalf("RegisterClusterGauges: %v", err)
	}

	scrape := func() string {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()
		metricsHandler.ServeHTTP(rec, req)
		return rec.Body.String()
	}

	// Standby follower: before MarkWatchesActive, no runlore_cluster_watch_up series should be emitted.
	if body := scrape(); strings.Contains(body, "runlore_cluster_watch_up{") {
		t.Fatalf("standby follower emitted runlore_cluster_watch_up before MarkWatchesActive:\n%s", body)
	}

	// Elected leader: start all watched cluster watchers bound to the active leadership epoch.
	watchCtx, cancelWatches := context.WithCancel(context.Background())
	defer cancelWatches()

	epoch1 := sc.MarkWatchesActive()
	for _, entry := range sc.WatchEntries {
		gp := sc.WatchProviderForEpoch(entry.Name, epoch1)
		if gp == nil {
			t.Fatalf("missing WatchProviderForEpoch for %q", entry.Name)
		}
		if _, err := gp.WatchFailures(watchCtx); err != nil {
			t.Fatalf("WatchFailures(%q): %v", entry.Name, err)
		}
	}

	// Poll /metrics until both healthy clusters report 1 while argo-forbidden stays 0.
	deadline := time.Now().Add(5 * time.Second)
	var body string
	for time.Now().Before(deadline) {
		body = scrape()
		if metricHasClusterValue(body, "runlore_cluster_watch_up", "flux-no-helm", "1") &&
			metricHasClusterValue(body, "runlore_cluster_watch_up", "argo-healthy", "1") &&
			metricHasClusterValue(body, "runlore_cluster_watch_up", "argo-forbidden", "0") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if !metricHasClusterValue(body, "runlore_cluster_watch_up", "flux-no-helm", "1") {
		t.Errorf("want runlore_cluster_watch_up{cluster=\"flux-no-helm\"} == 1\n%s", body)
	}
	if !metricHasClusterValue(body, "runlore_cluster_watch_up", "argo-healthy", "1") {
		t.Errorf("want runlore_cluster_watch_up{cluster=\"argo-healthy\"} == 1\n%s", body)
	}
	if !metricHasClusterValue(body, "runlore_cluster_watch_up", "argo-forbidden", "0") {
		t.Errorf("want runlore_cluster_watch_up{cluster=\"argo-forbidden\"} == 0\n%s", body)
	}
	if metricHasCluster(body, "runlore_cluster_watch_up", "unwatched") {
		t.Errorf("unwatched cluster must not emit runlore_cluster_watch_up\n%s", body)
	}

	// Leadership loss: stop watches, clear watched state for epoch1, and simulate late callbacks.
	cancelWatches()
	sc.MarkWatchesInactiveForEpoch(epoch1)
	sc.Health.SetWatchForEpoch(epoch1, "flux-no-helm", true)
	sc.Health.SetWatch("flux-no-helm", true)

	body = scrape()
	if strings.Contains(body, "runlore_cluster_watch_up{") {
		t.Errorf("demoted standby still emitted runlore_cluster_watch_up after MarkWatchesInactiveForEpoch:\n%s", body)
	}

	// Re-election: term 2 begins; stale term 1 cleanup and late term 1 callbacks must not affect term 2.
	epoch2 := sc.MarkWatchesActive()
	sc.MarkWatchesInactiveForEpoch(epoch1)
	sc.Health.SetWatchForEpoch(epoch1, "flux-no-helm", true)
	body = scrape()
	if !metricHasClusterValue(body, "runlore_cluster_watch_up", "flux-no-helm", "0") {
		t.Errorf("term 2 initial state corrupted by stale term 1 callback/cleanup:\n%s", body)
	}
	sc.MarkWatchesInactiveForEpoch(epoch2)
}

func metricHasClusterValue(body, metricName, cluster, wantVal string) bool {
	prefix := metricName + "{"
	clusterLabel := fmt.Sprintf(`cluster=%q`, cluster)
	suffix := "} " + wantVal
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) && strings.Contains(line, clusterLabel) && strings.HasSuffix(line, suffix) {
			return true
		}
	}
	return false
}

func metricHasCluster(body, metricName, cluster string) bool {
	prefix := metricName + "{"
	clusterLabel := fmt.Sprintf(`cluster=%q`, cluster)
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) && strings.Contains(line, clusterLabel) {
			return true
		}
	}
	return false
}
