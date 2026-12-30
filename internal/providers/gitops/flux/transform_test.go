// SPDX-License-Identifier: Apache-2.0

package flux

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestTrimForCacheKeepsWhatTheConverterReads(t *testing.T) {
	t.Run("kustomization", func(t *testing.T) {
		ks := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":      "apps",
				"namespace": "flux-system",
				"annotations": map[string]any{
					lastAppliedAnnotation:         strings.Repeat("x", 4096),
					"reconcile.fluxcd.io/keep-me": "yes",
				},
				"managedFields": []any{
					map[string]any{"manager": "kustomize-controller", "operation": "Apply"},
				},
			},
			"spec": map[string]any{
				"path":            "./apps/prod",
				"targetNamespace": "apps",
				"sourceRef": map[string]any{
					"kind":      "GitRepository",
					"name":      "fleet-infra",
					"namespace": "flux-system",
				},
				"values": map[string]any{"extra": "ignored"},
			},
			"status": map[string]any{
				"lastAppliedRevision": "main@sha1:abc1234",
				"conditions": []any{
					map[string]any{
						"type":               "Ready",
						"status":             "False",
						"reason":             "ReconciliationFailed",
						"message":            "kustomize build failed",
						"lastTransitionTime": "2026-12-30T10:00:00Z",
					},
				},
			},
		}}

		before := kustomizationFromUnstructured(ks)
		got, err := trimForCache(ks)
		if err != nil {
			t.Fatalf("trimForCache: %v", err)
		}
		trimmed, ok := got.(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("got %T, want *unstructured.Unstructured", got)
		}
		after := kustomizationFromUnstructured(trimmed)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("converter output changed after trim:\nbefore: %+v\nafter:  %+v", before, after)
		}

		assertStripped(t, trimmed)
		if gotAnn := trimmed.GetAnnotations()["reconcile.fluxcd.io/keep-me"]; gotAnn != "yes" {
			t.Fatalf("unrelated annotation lost: got %q, want %q", gotAnn, "yes")
		}
		// Original object must remain unmutated.
		if _, found, _ := unstructured.NestedFieldNoCopy(ks.Object, "metadata", "managedFields"); !found {
			t.Fatal("input object's managedFields was mutated")
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(ks.Object, "spec", "values"); !found {
			t.Fatal("input object's spec.values was mutated")
		}
	})

	t.Run("helmrelease_200kb_values", func(t *testing.T) {
		hr := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      "harbor",
				"namespace": "tooling",
				"annotations": map[string]any{
					lastAppliedAnnotation: strings.Repeat("y", 8192),
				},
				"managedFields": []any{
					map[string]any{"manager": "helm-controller", "operation": "Apply"},
				},
			},
			"spec": map[string]any{
				"targetNamespace": "harbor",
				"values": map[string]any{
					"giantBlob": strings.Repeat("v", 200*1024),
				},
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":               "Ready",
						"status":             "False",
						"reason":             "UpgradeFailed",
						"message":            "timed out waiting for condition",
						"lastTransitionTime": "2026-12-30T10:05:00Z",
					},
				},
			},
		}}

		before := helmReleaseFromUnstructured(hr)
		got, err := trimForCache(hr)
		if err != nil {
			t.Fatalf("trimForCache: %v", err)
		}
		trimmed, ok := got.(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("got %T, want *unstructured.Unstructured", got)
		}
		after := helmReleaseFromUnstructured(trimmed)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("converter output changed after trim:\nbefore: %+v\nafter:  %+v", before, after)
		}
		assertStripped(t, trimmed)

		// Idempotency check.
		gotAgain, err := trimForCache(trimmed)
		if err != nil {
			t.Fatalf("second trimForCache: %v", err)
		}
		if afterAgain := helmReleaseFromUnstructured(gotAgain.(*unstructured.Unstructured)); !reflect.DeepEqual(before, afterAgain) {
			t.Fatalf("idempotent trim changed converter output: %+v != %+v", before, afterAgain)
		}
	})

	t.Run("deleted_final_state_unknown", func(t *testing.T) {
		hr := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      "harbor",
				"namespace": "tooling",
				"annotations": map[string]any{
					lastAppliedAnnotation: "{}",
				},
				"managedFields": []any{map[string]any{"manager": "helm-controller"}},
			},
			"spec": map[string]any{
				"targetNamespace": "harbor",
				"values":          map[string]any{"big": strings.Repeat("z", 1024)},
			},
		}}
		before := helmReleaseFromUnstructured(hr)
		tombstone := cache.DeletedFinalStateUnknown{Key: "tooling/harbor", Obj: hr}

		got, err := trimForCache(tombstone)
		if err != nil {
			t.Fatalf("trimForCache(tombstone): %v", err)
		}
		gotTombstone, ok := got.(cache.DeletedFinalStateUnknown)
		if !ok {
			t.Fatalf("got %T, want cache.DeletedFinalStateUnknown", got)
		}
		if gotTombstone.Key != tombstone.Key {
			t.Fatalf("tombstone key = %q, want %q", gotTombstone.Key, tombstone.Key)
		}
		trimmed, ok := gotTombstone.Obj.(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("tombstone Obj = %T, want *unstructured.Unstructured", gotTombstone.Obj)
		}
		assertStripped(t, trimmed)
		if after := helmReleaseFromUnstructured(trimmed); !reflect.DeepEqual(before, after) {
			t.Fatalf("tombstone converter output changed: %+v != %+v", before, after)
		}
	})

	t.Run("non_unstructured_passthrough", func(t *testing.T) {
		got, err := trimForCache("plain")
		if err != nil || got != "plain" {
			t.Fatalf("got (%v, %v), want (plain, nil)", got, err)
		}
	})
}

func assertStripped(t *testing.T, u *unstructured.Unstructured) {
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
}

func TestWatchStateReportsErrors(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		kustomizationGVR: "KustomizationList",
		helmReleaseGVR:   "HelmReleaseList",
	}

	t.Run("error_then_recovery", func(t *testing.T) {
		ks := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata":   map[string]any{"name": "apps", "namespace": "flux-system"},
			"status": map[string]any{"conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "BuildFailed", "message": "boom"},
			}},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, ks)

		var failList atomic.Bool
		failList.Store(true)
		listErrored := make(chan struct{}, 1)
		client.PrependReactor("list", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failList.Load() {
				select {
				case listErrored <- struct{}{}:
				default:
				}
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

		evCh, err := r.WatchKustomizations(ctx)
		if err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}

		select {
		case <-listErrored:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial list error")
		}
		waitForState(t, states, false, 5*time.Second)

		// Recover the API server; the reflector retry should deliver the object and flip WatchState to true.
		failList.Store(false)

		select {
		case ev := <-evCh:
			if ev.Kustomization.Name != "apps" {
				t.Fatalf("unexpected event: %+v", ev.Kustomization)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Kustomization event after recovery")
		}
		waitForState(t, states, true, 5*time.Second)
	})

	t.Run("dual_informer_logical_and", func(t *testing.T) {
		ks1 := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata":   map[string]any{"name": "ks-1", "namespace": "flux-system"},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, ks1)

		var failHR atomic.Bool
		failHR.Store(true)
		hrErrored := make(chan struct{}, 1)
		client.PrependReactor("list", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failHR.Load() {
				select {
				case hrErrored <- struct{}{}:
				default:
				}
				return true, nil, errors.New("helmreleases unreachable")
			}
			return false, nil, nil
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

		ksCh, err := r.WatchKustomizations(ctx)
		if err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}
		if _, err := r.WatchHelmReleases(ctx); err != nil {
			t.Fatalf("WatchHelmReleases: %v", err)
		}

		// Wait for ks-1 to arrive AND for HR list error to have been reported.
		select {
		case ev := <-ksCh:
			if ev.Kustomization.Name != "ks-1" {
				t.Fatalf("unexpected ks event: %+v", ev.Kustomization)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ks-1")
		}
		select {
		case <-hrErrored:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for HelmRelease list error")
		}

		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		// Record index after HR has failed; subsequent healthy KS events must NOT flip WatchState to true.
		mu.Lock()
		mark := len(history)
		mu.Unlock()

		ks2 := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata":   map[string]any{"name": "ks-2", "namespace": "flux-system"},
		}}
		if _, err := client.Resource(kustomizationGVR).Namespace("flux-system").Create(ctx, ks2, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create ks-2: %v", err)
		}
		select {
		case ev := <-ksCh:
			if ev.Kustomization.Name != "ks-2" {
				t.Fatalf("unexpected ks event: %+v", ev.Kustomization)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ks-2")
		}

		mu.Lock()
		afterMark := append([]bool(nil), history[mark:]...)
		last := history[len(history)-1]
		mu.Unlock()
		if last {
			t.Fatalf("healthy KS overwrote failing HR state: history after HR error = %v", afterMark)
		}
		for _, up := range afterMark {
			if up {
				t.Fatalf("reported up=true while HR informer was failing: %v", afterMark)
			}
		}

		// Once HR recovers (even with 0 HelmReleases), WatchState must transition to true via HasSynced.
		failHR.Store(false)
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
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

		if _, err := r.WatchKustomizations(ctx); err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}
		if _, err := r.WatchHelmReleases(ctx); err != nil {
			t.Fatalf("WatchHelmReleases: %v", err)
		}

		waitForState(t, states, true, 5*time.Second)
	})

	t.Run("resync_noop_update_does_not_flip_watch_up", func(t *testing.T) {
		ksRV1 := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":            "apps",
				"namespace":       "flux-system",
				"resourceVersion": "1",
			},
			"status": map[string]any{"conditions": []any{
				map[string]any{"type": "Ready", "status": "True", "reason": "ReconciliationSucceeded", "message": "initial"},
			}},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, ksRV1)

		watch1 := watch.NewFake()
		watch2 := watch.NewFake()
		defer watch1.Stop()
		defer watch2.Stop()

		watch2Started := make(chan struct{})
		var watchCalls atomic.Int32
		client.PrependWatchReactor("kustomizations", func(k8stesting.Action) (bool, watch.Interface, error) {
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

		evCh, err := r.WatchKustomizations(ctx)
		if err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}

		// Wait for initial add and WatchState(true).
		select {
		case ev := <-evCh:
			if ev.Kustomization.ReadyMessage != "initial" {
				t.Fatalf("unexpected initial event: %+v", ev.Kustomization)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial Kustomization event")
		}
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// Stop watch1 so the next watch attempt fails and triggers WatchErrorHandler -> WatchState(false).
		watch1.Stop()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		mu.Lock()
		mark := len(history)
		mu.Unlock()

		// Wait for reflector reconnect to subscribe to watch2.
		select {
		case <-watch2Started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for watch2 reconnect")
		}

		// Deliver an Update with identical ResourceVersion ("1") — must NOT flip WatchState to true.
		sameRV := ksRV1.DeepCopy()
		_ = unstructured.SetNestedSlice(sameRV.Object, []any{
			map[string]any{"type": "Ready", "status": "True", "reason": "ReconciliationSucceeded", "message": "same-rv-noop"},
		}, "status", "conditions")
		watch2.Modify(sameRV)

		waitForKSEvent(t, evCh, "same-rv-noop", 5*time.Second)

		mu.Lock()
		afterMark := append([]bool(nil), history[mark:]...)
		mu.Unlock()
		for _, up := range afterMark {
			if up {
				t.Fatalf("same-ResourceVersion update falsely flipped WatchState to true: %v", afterMark)
			}
		}

		// Deliver an Update with a changed ResourceVersion ("2") — MUST flip WatchState to true.
		newRV := ksRV1.DeepCopy()
		newRV.SetResourceVersion("2")
		_ = unstructured.SetNestedSlice(newRV.Object, []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "BuildFailed", "message": "new-rv-update"},
		}, "status", "conditions")
		watch2.Modify(newRV)

		waitForKSEvent(t, evCh, "new-rv-update", 5*time.Second)
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("register_second_slot_resets_watch_up_until_synced", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		allowHRList := make(chan struct{})
		var closeOnce sync.Once
		unblockHR := func() { closeOnce.Do(func() { close(allowHRList) }) }
		defer unblockHR()

		client.PrependReactor("list", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
			<-allowHRList
			return false, nil, nil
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

		// 1. Start Kustomizations watch and let it sync -> WatchState becomes true.
		if _, err := r.WatchKustomizations(ctx); err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// 2. Register HelmReleases while its list is blocked -> WatchState must reset to false immediately.
		if _, err := r.WatchHelmReleases(ctx); err != nil {
			t.Fatalf("WatchHelmReleases: %v", err)
		}
		mu.Lock()
		lastAfterRegister := history[len(history)-1]
		mu.Unlock()
		if lastAfterRegister {
			t.Fatalf("registering helmreleases after kustomizations synced did not reset WatchState to false: history=%v", history)
		}

		// 3. Unblock HelmReleases list -> once it syncs, combined WatchState becomes true again.
		unblockHR()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})
}

func TestOneClusterWatchFailureLeavesOthers(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		kustomizationGVR: "KustomizationList",
	}

	badClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)
	badClient.PrependReactor("list", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("cluster-a unreachable")
	})

	goodObj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata":   map[string]any{"name": "payments", "namespace": "flux-system"},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "BuildFailed", "message": "bad manifest"},
		}},
	}}
	goodClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, goodObj)

	badStates := make(chan bool, 16)
	goodStates := make(chan bool, 16)

	badReader := NewDynamicReaderWithWatchState(badClient, func(up bool) {
		select {
		case badStates <- up:
		default:
		}
	})
	goodReader := NewDynamicReaderWithWatchState(goodClient, func(up bool) {
		select {
		case goodStates <- up:
		default:
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := badReader.WatchKustomizations(ctx); err != nil {
		t.Fatalf("bad WatchKustomizations: %v", err)
	}
	goodCh, err := goodReader.WatchKustomizations(ctx)
	if err != nil {
		t.Fatalf("good WatchKustomizations: %v", err)
	}

	select {
	case ev := <-goodCh:
		if ev.Kustomization.Name != "payments" || ev.Kustomization.ReadyReason != "BuildFailed" {
			t.Fatalf("unexpected good cluster event: %+v", ev.Kustomization)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("good cluster watch did not deliver event within 2s while bad cluster failed")
	}

	waitForState(t, goodStates, true, 2*time.Second)
	waitForState(t, badStates, false, 2*time.Second)
}

func waitForState(t *testing.T, ch <-chan bool, want bool, timeout time.Duration) {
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

func waitForKSEvent(t *testing.T, ch <-chan KustomizationEvent, wantMsg string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if ev.Kustomization.ReadyMessage == wantMsg {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Kustomization event with message %q", wantMsg)
		}
	}
}

func waitUntil(t *testing.T, notify <-chan struct{}, timeout time.Duration, pred func() bool) {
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
