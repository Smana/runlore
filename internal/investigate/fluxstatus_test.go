// SPDX-License-Identifier: Apache-2.0

package investigate_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers/gitops/flux"
)

func fluxStatus(t *testing.T, args string, objs ...runtime.Object) string {
	t.Helper()
	tool := investigate.GitOpsStatusTool{Inspector: fluxInspector("none", objs...), Engine: "flux"}
	out, err := tool.Call(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func readyKustomization(ns string, mutate func(o map[string]any)) *unstructured.Unstructured {
	o := map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata":   map[string]any{"name": "web", "namespace": ns, "generation": int64(3)},
		"spec":       map[string]any{"sourceRef": map[string]any{"kind": "GitRepository", "name": "repo"}},
		"status": map[string]any{"observedGeneration": int64(3),
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}
	if mutate != nil {
		mutate(o)
	}
	return &unstructured.Unstructured{Object: o}
}

const askWeb = `{"kind":"Kustomization","name":"web","namespace":"shop"}`

func TestFluxSuspended(t *testing.T) {
	out := fluxStatus(t, askWeb, readyKustomization("shop", func(o map[string]any) {
		o["spec"].(map[string]any)["suspend"] = true
	}))
	if !strings.Contains(out, "suspended") {
		t.Fatalf("a suspended object looks healthy:\n%s", out)
	}
	if healthy := fluxStatus(t, askWeb, readyKustomization("shop", nil)); strings.Contains(healthy, "suspended") ||
		strings.Contains(healthy, "not applied") {
		t.Fatalf("healthy object:\n%s", healthy)
	}
}

// fluxInspector serves the given objects and refuses to list the denied resource.
func fluxInspector(denied string, objs ...runtime.Object) *flux.Provider {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
			{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}:   "GitRepositoryList",
			{Version: "v1", Resource: "events"}:                                               "EventList",
		}, objs...)
	client.PrependReactor("list", denied, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: denied}, "", errors.New("no access"))
	})
	return flux.New(flux.NewDynamicReader(client), nil)
}

func TestFluxUnreadEventsAreSaid(t *testing.T) {
	ctx := investigate.WithGaps(context.Background())
	out, err := investigate.GitOpsStatusTool{Inspector: fluxInspector("events", readyKustomization("shop", nil)), Engine: "flux"}.Call(ctx, askWeb)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "events: not read") {
		t.Errorf("unread events look like no events:\n%s", out)
	}
	if g := investigate.GapsFrom(ctx); len(g) != 1 || !strings.Contains(g[0].What, "events of Kustomization shop/web") {
		t.Errorf("gaps = %+v", g)
	}
}

func TestDeniedGitOpsLookupIsAGap(t *testing.T) {
	in := fluxInspector("kustomizations")
	for name, tool := range map[string]investigate.Tool{
		"status": investigate.GitOpsStatusTool{Inspector: in, Engine: "flux"},
		"tree":   investigate.GitOpsTreeTool{Inspector: in, Engine: "flux"},
	} {
		ctx := investigate.WithGaps(context.Background())
		if _, err := tool.Call(ctx, askWeb); err != nil {
			t.Fatal(err)
		}
		if g := investigate.GapsFrom(ctx); len(g) != 1 || !strings.Contains(g[0].What, "Kustomization shop/web") {
			t.Errorf("%s: gaps = %+v", name, g)
		}
	}
	ctx := investigate.WithGaps(context.Background())
	if _, err := (investigate.GitOpsStatusTool{Inspector: fluxInspector("none"), Engine: "flux"}).Call(ctx, askWeb); err != nil {
		t.Fatal(err)
	}
	if g := investigate.GapsFrom(ctx); len(g) != 0 {
		t.Errorf("an absent object is not a gap: %+v", g)
	}
}

func TestFluxTreeShowsSuspended(t *testing.T) {
	out, err := investigate.GitOpsTreeTool{Engine: "flux", Inspector: fluxInspector("none", readyKustomization("shop", func(o map[string]any) {
		o["spec"].(map[string]any)["suspend"] = true
	}))}.Call(context.Background(), askWeb)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Kustomization shop/web (Ready=True, suspended)") {
		t.Fatalf("a suspended object looks healthy:\n%s", out)
	}
}

func TestFluxGenerationLag(t *testing.T) {
	out := fluxStatus(t, askWeb, readyKustomization("shop", func(o map[string]any) {
		o["metadata"].(map[string]any)["generation"] = int64(7)
	}))
	if !strings.Contains(out, "generation 7") || !strings.Contains(out, "observed 3") {
		t.Fatalf("generation lag not said:\n%s", out)
	}
}

func TestFluxFallbackNamespace(t *testing.T) {
	event := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Event",
		"metadata":       map[string]any{"name": "web.1", "namespace": "flux-system"},
		"involvedObject": map[string]any{"name": "web", "kind": "Kustomization"},
		"type":           "Warning", "reason": "BuildFailed", "message": "boom",
	}}
	out := fluxStatus(t, askWeb, readyKustomization("flux-system", nil), event)
	for _, want := range []string{"Kustomization flux-system/web", "GitRepository/flux-system/repo", "BuildFailed"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
