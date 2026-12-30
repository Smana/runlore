// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/Smana/runlore/internal/config"
	argoexec "github.com/Smana/runlore/internal/executor/argocd"
	fluxexec "github.com/Smana/runlore/internal/executor/flux"
	"github.com/Smana/runlore/internal/providers/gitops/argocd"
	"github.com/Smana/runlore/internal/providers/gitops/flux"
)

// TestBuildExecutorFollowsGitopsEngine pins the M3 wiring: the action executor
// must track gitops.engine exactly as BuildGitOps does, or approve-rung actions
// fail with "unsupported target kind" on one of the engines.
func TestBuildExecutorFollowsGitopsEngine(t *testing.T) {
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())

	cfg := &config.Config{}
	if _, ok := BuildExecutor(cfg, dc).(*fluxexec.Executor); !ok {
		t.Fatalf("default engine: got %T, want *flux.Executor", BuildExecutor(cfg, dc))
	}

	cfg.GitOps.Engine = "argocd"
	if _, ok := BuildExecutor(cfg, dc).(*argoexec.Executor); !ok {
		t.Fatalf("argocd engine: got %T, want *argocd.Executor", BuildExecutor(cfg, dc))
	}
}

func TestBuildExecutorForEngine(t *testing.T) {
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())

	cases := []struct {
		name      string
		engine    string
		nilClient bool
		wantArgo  bool
		wantNil   bool
	}{
		{name: "empty defaults to flux", engine: ""},
		{name: "flux", engine: "flux"},
		{name: "argocd", engine: "argocd", wantArgo: true},
		{name: "nil client with flux returns nil", engine: "flux", nilClient: true, wantNil: true},
		{name: "nil client with argocd returns nil", engine: "argocd", nilClient: true, wantNil: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var client *dynamicfake.FakeDynamicClient
			var exec any
			if tc.nilClient {
				exec = BuildExecutorForEngine(tc.engine, nil)
			} else {
				client = dc
				exec = BuildExecutorForEngine(tc.engine, client)
			}
			if tc.wantNil {
				if exec != nil {
					t.Fatalf("got %T, want nil", exec)
				}
				return
			}
			if tc.wantArgo {
				if _, ok := exec.(*argoexec.Executor); !ok {
					t.Fatalf("got %T, want *argocd.Executor", exec)
				}
				return
			}
			if _, ok := exec.(*fluxexec.Executor); !ok {
				t.Fatalf("got %T, want *flux.Executor", exec)
			}
		})
	}
}

func TestBuildGitOpsForEngineWithWatchState(t *testing.T) {
	listKinds := map[schema.GroupVersionResource]string{
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
		{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}:        "HelmReleaseList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}:             "ApplicationList",
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cases := []struct {
		name     string
		engine   string
		wantArgo bool
	}{
		{name: "empty defaults to flux", engine: ""},
		{name: "flux", engine: "flux"},
		{name: "argocd", engine: "argocd", wantArgo: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
			stateCh := make(chan bool, 8)
			gp := BuildGitOpsForEngineWithWatchState(&config.Config{}, tc.engine, dc, func(up bool) {
				select {
				case stateCh <- up:
				default:
				}
			}, log)

			if tc.wantArgo {
				if _, ok := gp.(*argocd.Provider); !ok {
					t.Fatalf("got %T, want *argocd.Provider", gp)
				}
			} else {
				if _, ok := gp.(*flux.Provider); !ok {
					t.Fatalf("got %T, want *flux.Provider", gp)
				}
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			events, err := gp.WatchFailures(ctx)
			if err != nil {
				t.Fatalf("WatchFailures: %v", err)
			}
			defer func() {
				cancel()
				for ev := range events {
					_ = ev
				}
			}()

			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case up := <-stateCh:
					if up {
						return
					}
				case <-deadline.C:
					t.Fatal("timed out waiting for watch state callback to report healthy")
				}
			}
		})
	}
}
