// SPDX-License-Identifier: Apache-2.0

package argocd

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestTrimForCacheKeepsApplicationFields(t *testing.T) {
	t.Run("single_source", func(t *testing.T) {
		app := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":      "harbor",
				"namespace": "argocd",
				"annotations": map[string]any{
					lastAppliedAnnotation:          strings.Repeat("x", 8192),
					"argocd.argoproj.io/sync-wave": "1",
				},
				"managedFields": []any{
					map[string]any{"manager": "argocd-application-controller", "operation": "Update"},
				},
			},
			"spec": map[string]any{
				"source": map[string]any{
					"repoURL": "https://github.com/org/repo",
					"path":    "apps/harbor",
					"helm": map[string]any{
						"releaseName": "harbor",
						"values":      strings.Repeat("h", 200*1024),
					},
				},
				"destination": map[string]any{"namespace": "harbor"},
				"values":      map[string]any{"giant": strings.Repeat("v", 200*1024)},
			},
			"status": map[string]any{
				"sync":           map[string]any{"revision": "newsha", "status": "Synced"},
				"health":         map[string]any{"status": "Degraded"},
				"operationState": map[string]any{"phase": "Failed", "message": "sync failed"},
				"history": []any{
					map[string]any{"revision": "oldsha", "deployedAt": "2026-12-29T10:00:00Z"},
					map[string]any{"revision": "newsha", "deployedAt": "2026-12-30T10:00:00Z"},
				},
			},
		}}

		before := applicationFromUnstructured(app)
		got, err := trimForCache(app)
		if err != nil {
			t.Fatalf("trimForCache: %v", err)
		}
		trimmed, ok := got.(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("got %T, want *unstructured.Unstructured", got)
		}
		after := applicationFromUnstructured(trimmed)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("converter output changed after trim:\nbefore: %+v\nafter:  %+v", before, after)
		}

		assertAppStripped(t, trimmed)
		if wave := trimmed.GetAnnotations()["argocd.argoproj.io/sync-wave"]; wave != "1" {
			t.Fatalf("unrelated annotation lost: got %q, want %q", wave, "1")
		}
		if rel, _, _ := unstructured.NestedString(trimmed.Object, "spec", "source", "helm", "releaseName"); rel != "harbor" {
			t.Fatalf("sibling helm.releaseName lost: got %q, want %q", rel, "harbor")
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(app.Object, "metadata", "managedFields"); !found {
			t.Fatal("input object's managedFields was mutated")
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "values"); !found {
			t.Fatal("input object's spec.values was mutated")
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "source", "helm", "values"); !found {
			t.Fatal("input object's spec.source.helm.values was mutated")
		}
	})

	t.Run("multi_source", func(t *testing.T) {
		app := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":      "multi",
				"namespace": "argocd",
				"annotations": map[string]any{
					lastAppliedAnnotation: "{}",
				},
				"managedFields": []any{map[string]any{"manager": "argocd"}},
			},
			"spec": map[string]any{
				"destination": map[string]any{"namespace": "payments"},
				"sources": []any{
					map[string]any{
						"repoURL": "https://github.com/org/manifests",
						"path":    "apps/multi",
						"helm": map[string]any{
							"valueFiles": []any{"$values/values.yaml"},
							"values":     strings.Repeat("m", 64*1024),
						},
					},
					map[string]any{
						"repoURL": "https://github.com/org/values",
						"ref":     "values",
						"helm": map[string]any{
							"values": "only-inline-values",
						},
					},
				},
				"values": map[string]any{"blob": strings.Repeat("b", 1024)},
			},
			"status": map[string]any{
				"sync":   map[string]any{"revisions": []any{"newsha", "valsha"}, "status": "Synced"},
				"health": map[string]any{"status": "Healthy"},
				"history": []any{
					map[string]any{"revisions": []any{"oldsha", "oldval"}},
					map[string]any{"revisions": []any{"newsha", "valsha"}},
				},
			},
		}}

		before := applicationFromUnstructured(app)
		got, err := trimForCache(app)
		if err != nil {
			t.Fatalf("trimForCache: %v", err)
		}
		trimmed := got.(*unstructured.Unstructured)
		if after := applicationFromUnstructured(trimmed); !reflect.DeepEqual(before, after) {
			t.Fatalf("multi-source converter output changed:\nbefore: %+v\nafter:  %+v", before, after)
		}
		assertAppStripped(t, trimmed)
		// Preserve sibling helm fields on source[0], drop now-empty helm map on source[1], and leave input unmutated.
		trimmedSources, _, _ := unstructured.NestedSlice(trimmed.Object, "spec", "sources")
		src0 := trimmedSources[0].(map[string]any)
		if vf, found, _ := unstructured.NestedSlice(src0, "helm", "valueFiles"); !found || len(vf) != 1 {
			t.Fatalf("sources[0].helm.valueFiles lost: got %v (found=%v)", vf, found)
		}
		src1 := trimmedSources[1].(map[string]any)
		if _, found := src1["helm"]; found {
			t.Fatal("empty sources[1].helm map was not removed")
		}
		origSources, _, _ := unstructured.NestedSlice(app.Object, "spec", "sources")
		origSrc0 := origSources[0].(map[string]any)
		if _, found, _ := unstructured.NestedFieldNoCopy(origSrc0, "helm", "values"); !found {
			t.Fatal("input object's spec.sources[0].helm.values was mutated")
		}
	})

	t.Run("deleted_final_state_unknown", func(t *testing.T) {
		app := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":      "harbor",
				"namespace": "argocd",
				"annotations": map[string]any{
					lastAppliedAnnotation: "{}",
				},
				"managedFields": []any{map[string]any{"manager": "argocd"}},
			},
			"spec": map[string]any{
				"source": map[string]any{
					"repoURL": "https://github.com/org/repo",
					"path":    "apps/harbor",
					"helm":    map[string]any{"values": "inline: drop"},
				},
				"destination": map[string]any{"namespace": "harbor"},
				"values":      map[string]any{"big": "drop"},
			},
		}}
		before := applicationFromUnstructured(app)
		tombstone := cache.DeletedFinalStateUnknown{Key: "argocd/harbor", Obj: app}

		got, err := trimForCache(tombstone)
		if err != nil {
			t.Fatalf("trimForCache(tombstone): %v", err)
		}
		gotTombstone, ok := got.(cache.DeletedFinalStateUnknown)
		if !ok {
			t.Fatalf("got %T, want cache.DeletedFinalStateUnknown", got)
		}
		trimmed := gotTombstone.Obj.(*unstructured.Unstructured)
		assertAppStripped(t, trimmed)
		if after := applicationFromUnstructured(trimmed); !reflect.DeepEqual(before, after) {
			t.Fatalf("tombstone converter output changed: %+v != %+v", before, after)
		}
	})
}

func assertAppStripped(t *testing.T, u *unstructured.Unstructured) {
	t.Helper()
	if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, "metadata", "managedFields"); found {
		t.Error("metadata.managedFields was not stripped")
	}
	if _, has := u.GetAnnotations()[lastAppliedAnnotation]; has {
		t.Errorf("annotation %s was not stripped", lastAppliedAnnotation)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "values"); found {
		t.Error("spec.values was not stripped")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "source", "helm", "values"); found {
		t.Error("spec.source.helm.values was not stripped")
	}
	if sources, found, _ := unstructured.NestedSlice(u.Object, "spec", "sources"); found {
		for i, item := range sources {
			src, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if _, hasValues, _ := unstructured.NestedFieldNoCopy(src, "helm", "values"); hasValues {
				t.Errorf("spec.sources[%d].helm.values was not stripped", i)
			}
		}
	}
}

func TestWatchStateReportsErrors(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		applicationGVR: "ApplicationList",
	}

	t.Run("error_then_recovery", func(t *testing.T) {
		degraded := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata":   map[string]any{"name": "checkout", "namespace": "argocd"},
			"spec":       map[string]any{"source": map[string]any{"repoURL": "https://github.com/org/repo", "path": "apps/checkout"}},
			"status":     map[string]any{"health": map[string]any{"status": "Degraded"}},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, degraded)

		var failList atomic.Bool
		failList.Store(true)
		client.PrependReactor("list", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failList.Load() {
				return true, nil, errors.New("apiserver unreachable")
			}
			return false, nil, nil
		})

		states := make(chan bool, 32)
		r := NewDynamicReaderWithWatchState(client, func(up bool) {
			select {
			case states <- up:
			default:
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		evCh, err := r.WatchApplications(ctx)
		if err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

		waitForWatchState(t, states, false, 5*time.Second)

		failList.Store(false)

		select {
		case ev := <-evCh:
			if ev.Application.Name != "checkout" || ev.Application.HealthStatus != "Degraded" {
				t.Fatalf("unexpected event: %+v", ev.Application)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Application event after recovery")
		}
		waitForWatchState(t, states, true, 5*time.Second)
	})

	t.Run("zero_objects_transitions_to_up_via_has_synced", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		states := make(chan bool, 16)
		r := NewDynamicReaderWithWatchState(client, func(up bool) {
			select {
			case states <- up:
			default:
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := r.WatchApplications(ctx); err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

		waitForWatchState(t, states, true, 5*time.Second)
	})

	t.Run("resync_noop_update_does_not_flip_watch_up", func(t *testing.T) {
		appRV1 := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":            "checkout",
				"namespace":       "argocd",
				"resourceVersion": "1",
			},
			"spec":   map[string]any{"source": map[string]any{"repoURL": "https://github.com/org/repo", "path": "apps/checkout"}},
			"status": map[string]any{"health": map[string]any{"status": "Healthy"}, "operationState": map[string]any{"message": "initial"}},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, appRV1)

		watch1 := watch.NewFake()
		watch2 := watch.NewFake()
		defer watch1.Stop()
		defer watch2.Stop()

		watch2Started := make(chan struct{})
		var watchCalls atomic.Int32
		client.PrependWatchReactor("applications", func(k8stesting.Action) (bool, watch.Interface, error) {
			switch watchCalls.Add(1) {
			case 1:
				return true, watch1, nil
			case 2:
				return true, nil, errors.New("apiserver watch error")
			default:
				select {
				case <-watch2Started:
				default:
					close(watch2Started)
				}
				return true, watch2, nil
			}
		})

		var mu sync.Mutex
		var history []bool
		notify := make(chan struct{}, 64)
		r := NewDynamicReaderWithWatchState(client, func(up bool) {
			mu.Lock()
			history = append(history, up)
			mu.Unlock()
			select {
			case notify <- struct{}{}:
			default:
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		evCh, err := r.WatchApplications(ctx)
		if err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

		select {
		case ev := <-evCh:
			if ev.Application.Message != "initial" {
				t.Fatalf("unexpected initial event: %+v", ev.Application)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial Application event")
		}
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// Stop watch1 so the next watch attempt fails and triggers WatchErrorHandler -> WatchState(false).
		watch1.Stop()
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		mu.Lock()
		mark := len(history)
		mu.Unlock()

		select {
		case <-watch2Started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for watch2 reconnect")
		}

		// Same ResourceVersion ("1") must NOT flip WatchState back to true.
		sameRV := appRV1.DeepCopy()
		_ = unstructured.SetNestedField(sameRV.Object, "same-rv-noop", "status", "operationState", "message")
		watch2.Modify(sameRV)

		waitForAppEvent(t, evCh, "same-rv-noop", 5*time.Second)

		mu.Lock()
		afterMark := append([]bool(nil), history[mark:]...)
		mu.Unlock()
		for _, up := range afterMark {
			if up {
				t.Fatalf("same-ResourceVersion update falsely flipped WatchState to true: %v", afterMark)
			}
		}

		// Changed ResourceVersion ("2") MUST flip WatchState back to true.
		newRV := appRV1.DeepCopy()
		newRV.SetResourceVersion("2")
		_ = unstructured.SetNestedField(newRV.Object, "new-rv-update", "status", "operationState", "message")
		watch2.Modify(newRV)

		waitForAppEvent(t, evCh, "new-rv-update", 5*time.Second)
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})
}

func waitForAppEvent(t *testing.T, ch <-chan ApplicationEvent, wantMsg string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if ev.Application.Message == wantMsg {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Application event with message %q", wantMsg)
		}
	}
}

func waitUntilState(t *testing.T, notify <-chan struct{}, timeout time.Duration, pred func() bool) {
	t.Helper()
	if pred() {
		return
	}
	deadline := time.After(timeout)
	for {
		select {
		case <-notify:
			if pred() {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for expected watch state")
		}
	}
}

func waitForWatchState(t *testing.T, ch <-chan bool, want bool, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for WatchState(%v)", want)
		}
	}
}
