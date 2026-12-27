// SPDX-License-Identifier: Apache-2.0

package investigate_test

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers/gitops/flux"
)

func fluxStatus(t *testing.T, args string, objs ...runtime.Object) string {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
			{Version: "v1", Resource: "events"}:                                               "EventList",
		}, objs...)
	tool := investigate.GitOpsStatusTool{Inspector: flux.New(flux.NewDynamicReader(client), nil), Engine: "flux"}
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
