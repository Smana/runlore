// SPDX-License-Identifier: Apache-2.0

package argocd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestApplicationFromUnstructured(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "harbor", "namespace": "argocd"},
		"spec": map[string]any{
			"source":      map[string]any{"repoURL": "https://github.com/org/repo", "path": "apps/harbor"},
			"destination": map[string]any{"namespace": "harbor"},
		},
		"status": map[string]any{
			"sync":           map[string]any{"revision": "newsha", "status": "Synced"},
			"health":         map[string]any{"status": "Degraded"},
			"operationState": map[string]any{"phase": "Succeeded", "message": "boom"},
			"history": []any{
				map[string]any{"revision": "oldsha", "deployedAt": "2026-06-30T10:00:00Z"},
				map[string]any{"revision": "newsha", "deployedAt": "2026-07-01T14:02:00Z"},
			},
		},
	}}
	a := applicationFromUnstructured(u)
	if a.Sources[0].RepoURL != "https://github.com/org/repo" || a.Sources[0].Path != "apps/harbor" || a.Sources[0].Revision != "newsha" ||
		a.Sources[0].PrevRevision != "oldsha" || a.HealthStatus != "Degraded" || a.SyncStatus != "Synced" || a.Message != "boom" ||
		a.OperationPhase != "Succeeded" {
		t.Fatalf("unexpected application: %+v", a)
	}
	if a.DestNamespace != "harbor" {
		t.Fatalf("destination namespace not parsed: %q", a.DestNamespace)
	}
	if !a.DeployedAt.Equal(time.Date(2026, 7, 1, 14, 2, 0, 0, time.UTC)) {
		t.Fatalf("deployedAt not parsed from latest history: %v", a.DeployedAt)
	}
}

// TestApplicationFromUnstructuredMultiSource verifies that a multi-source app
// (spec.sources[] / status.sync.revisions[], no singular spec.source) is mapped
// with every source and its own revision instead of being silently dropped.
func TestApplicationFromUnstructuredMultiSource(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "multi", "namespace": "argocd"},
		"spec": map[string]any{"sources": []any{
			map[string]any{"repoURL": "https://github.com/org/manifests", "path": "apps/multi"},
			map[string]any{"repoURL": "https://github.com/org/values", "ref": "values"},
		}},
		"status": map[string]any{
			"sync":   map[string]any{"revisions": []any{"newsha", "valsha"}, "status": "Synced"},
			"health": map[string]any{"status": "Healthy"},
			"history": []any{
				map[string]any{"revisions": []any{"oldsha", "oldval"}},
				map[string]any{"revisions": []any{"newsha", "valsha"}},
			},
		},
	}}
	a := applicationFromUnstructured(u)
	if a.Sources[0].RepoURL != "https://github.com/org/manifests" || a.Sources[0].Path != "apps/multi" || a.Sources[0].Revision != "newsha" {
		t.Fatalf("multi-source first source/revision not mapped: %+v", a)
	}
	if a.Sources[0].PrevRevision != "oldsha" {
		t.Fatalf("multi-source prev revision not mapped from history[-2].revisions[0]: %+v", a)
	}
	if len(a.Sources) != 2 || a.Sources[1].Revision != "valsha" || a.Sources[1].PrevRevision != "oldval" {
		t.Fatalf("second source not mapped: %+v", a)
	}
}

// TestListEventsRendering proves G2: ListEvents leads each line with the event's
// lastTimestamp (RFC3339, UTC) and appends "(xN)" when count>1 — mirroring
// kube_events — while omitting both when the API left them unset.
func TestListEventsRendering(t *testing.T) {
	mkEvent := func(name string, extra map[string]any) *unstructured.Unstructured {
		o := map[string]any{
			"apiVersion":     "v1",
			"kind":           "Event",
			"metadata":       map[string]any{"name": name, "namespace": "argocd"},
			"involvedObject": map[string]any{"kind": "Application", "name": "harbor"},
			"type":           "Warning",
			"reason":         "SyncFailed",
			"message":        "sync error",
		}
		for k, v := range extra {
			o[k] = v
		}
		return &unstructured.Unstructured{Object: o}
	}
	repeated := mkEvent("e1", map[string]any{
		"lastTimestamp": "2026-07-01T14:05:00Z",
		"count":         int64(3),
	})
	sparse := mkEvent("e2", nil)

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{eventsGVR: "EventList"}, repeated, sparse)
	r := NewDynamicReader(client)

	lines, err := r.ListEvents(context.Background(), "argocd", "harbor", "Application")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("want 2 event lines, got %d: %v", len(lines), lines)
	}
	var gotRepeated, gotSparse bool
	for _, l := range lines {
		switch {
		case strings.Contains(l, "(x3)"):
			gotRepeated = true
			if want := "2026-07-01T14:05:00Z Warning SyncFailed(x3) sync error"; l != want {
				t.Fatalf("repeated event line = %q, want %q", l, want)
			}
		default:
			gotSparse = true
			if want := "Warning SyncFailed sync error"; l != want {
				t.Fatalf("sparse event line = %q, want %q", l, want)
			}
		}
	}
	if !gotRepeated || !gotSparse {
		t.Fatalf("missing expected lines: %v", lines)
	}
}

// TestSendEventBoundedNoDrop proves the bounded send does not silently drop an
// event when the channel is momentarily full: a consumer that drains slightly
// later still receives it (the old non-blocking `default:` branch dropped it).
func TestSendEventBoundedNoDrop(t *testing.T) {
	out := make(chan ApplicationEvent) // unbuffered: send blocks until drained
	ev := ApplicationEvent{Application: application{Name: "x", Namespace: "ns"}}

	done := make(chan struct{})
	go func() {
		sendEvent(context.Background(), out, ev) // must block, not drop
		close(done)
	}()

	// Consumer drains after a short delay; the bounded send (5s) must wait for it.
	time.Sleep(50 * time.Millisecond)
	select {
	case got := <-out:
		if got.Application.Name != "x" {
			t.Fatalf("unexpected event: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event was dropped or send did not block for the consumer")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sendEvent did not return after the consumer drained")
	}
}

// TestSendEventCtxCancel proves a cancelled ctx unblocks the send promptly even
// when no consumer ever drains (so a wedged consumer can't pin the informer).
func TestSendEventCtxCancel(t *testing.T) {
	out := make(chan ApplicationEvent) // no consumer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sendEvent(ctx, out, ApplicationEvent{})
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sendEvent did not return on ctx cancel")
	}
}

func TestDynamicReaderWatch(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{applicationGVR: "ApplicationList"}
	degraded := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "bad", "namespace": "apps"},
		"spec":       map[string]any{"source": map[string]any{"repoURL": "u", "path": "p"}},
		"status":     map[string]any{"health": map[string]any{"status": "Degraded"}},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, degraded)
	r := NewDynamicReader(client)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := r.WatchApplications(ctx)
	if err != nil {
		t.Fatalf("WatchApplications: %v", err)
	}
	select {
	case ev := <-ch:
		if ev.Application.Name != "bad" || ev.Application.HealthStatus != "Degraded" {
			t.Fatalf("unexpected event: %+v", ev.Application)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for informer event")
	}
}

// TestGetApplicationNeverClaimsFluxSystem pins the scopes this reader actually searches.
//
// Argo CD has no flux-system convention and appNode/GetApplication never look there, yet
// the reply built on this lookup said "searched the given namespace, flux-system, and
// all namespaces" on every engine — and the fix's own test asserted that string with
// Engine:"argocd". Reporting the scopes from the provider is what makes the sentence
// true by construction.
func TestGetApplicationNeverClaimsFluxSystem(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{applicationGVR: "ApplicationList"}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "argoproj.io", Resource: "applications"},
		"", errors.New("no permission"))

	for _, tc := range []struct {
		name       string
		listErr    error
		wantReason providers.LookupReason
		wantScopes []string
	}{
		{"absent", nil, providers.LookupAbsent, []string{"apps", providers.AllNamespaces}},
		{"cluster-wide search denied", forbidden, providers.LookupDenied, []string{"apps"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)
			if tc.listErr != nil {
				client.PrependReactor("list", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.listErr
				})
			}
			_, err := NewDynamicReader(client).GetApplication(context.Background(), "apps", "api")
			lk, ok := providers.LookupOf(err)
			if !ok {
				t.Fatalf("no Lookup attached: %v", err)
			}
			if lk.Reason != tc.wantReason {
				t.Errorf("Reason = %q, want %q", lk.Reason, tc.wantReason)
			}
			if !slices.Equal(lk.Scopes, tc.wantScopes) {
				t.Errorf("Scopes = %v, want %v", lk.Scopes, tc.wantScopes)
			}
			if slices.Contains(lk.Scopes, "flux-system") {
				t.Error("the Argo CD reader reported searching flux-system, which it never does")
			}
		})
	}
}

func TestListFailures(t *testing.T) {
	healthy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "ok-app", "namespace": "argocd"},
		"spec":       map[string]any{"destination": map[string]any{"namespace": "apps"}},
		"status": map[string]any{
			"health": map[string]any{"status": "Healthy"},
			"sync":   map[string]any{"status": "Synced"},
		},
	}}
	degraded := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "checkout", "namespace": "argocd"},
		"spec":       map[string]any{"destination": map[string]any{"namespace": "apps"}},
		"status": map[string]any{
			"health":         map[string]any{"status": "Degraded"},
			"sync":           map[string]any{"status": "Synced"},
			"operationState": map[string]any{"message": "deployment degraded"},
		},
	}}
	outOfSync := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "payments", "namespace": "argocd"},
		"spec":       map[string]any{"destination": map[string]any{"namespace": "billing"}},
		"status": map[string]any{
			"health": map[string]any{"status": "Healthy"},
			"sync":   map[string]any{"status": "OutOfSync"},
		},
	}}

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{applicationGVR: "ApplicationList"},
		healthy, degraded, outOfSync,
	)
	p := New(NewDynamicReader(client), nil)

	all, err := p.ListFailures(context.Background(), "")
	if err != nil {
		t.Fatalf("ListFailures(all): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("ListFailures(all) = %d items (%+v), want 2", len(all), all)
	}

	appsOnly, err := p.ListFailures(context.Background(), "apps")
	if err != nil {
		t.Fatalf("ListFailures(apps): %v", err)
	}
	if len(appsOnly) != 1 || appsOnly[0].Workload.Name != "checkout" || appsOnly[0].Reason != "Degraded" {
		t.Fatalf("ListFailures(apps) = %+v, want only Degraded checkout", appsOnly)
	}
}
