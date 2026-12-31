// SPDX-License-Identifier: Apache-2.0

package flux

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

func TestFluxWatchReliability(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		kustomizationGVR: "KustomizationList",
		helmReleaseGVR:   "HelmReleaseList",
	}

	t.Run("quiet_zero_object_cluster_recovers_after_watch_error", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		w1 := watch.NewFake()
		w2 := watch.NewFake()
		defer w1.Stop()
		defer w2.Stop()

		var calls atomic.Int32
		client.PrependWatchReactor("kustomizations", func(k8stesting.Action) (bool, watch.Interface, error) {
			switch calls.Add(1) {
			case 1:
				return true, w1, nil
			case 2:
				return true, nil, errors.New("watch disconnected")
			default:
				return true, w2, nil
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

		if _, err := r.WatchKustomizations(ctx); err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}

		// Initial 0-object watch becomes healthy.
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// Drop w1 -> watch call 2 fails -> flips to false.
		w1.Stop()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		// Watch call 3 opens w2 with 0 objects and 0 events -> must recover to true.
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("retriable_watch_error_flips_down_and_recovers", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		w1 := watch.NewFake()
		w2 := watch.NewFake()
		defer w1.Stop()
		defer w2.Stop()

		allowReconnect := make(chan struct{})
		var closeOnce sync.Once
		unblockReconnect := func() { closeOnce.Do(func() { close(allowReconnect) }) }
		defer unblockReconnect()

		var calls atomic.Int32
		client.PrependWatchReactor("kustomizations", func(k8stesting.Action) (bool, watch.Interface, error) {
			n := calls.Add(1)
			if n == 1 {
				return true, w1, nil
			}
			select {
			case <-allowReconnect:
				return true, w2, nil
			default:
				// HTTP 500 is retried internally by Reflector.watch() without calling WatchErrorHandler.
				return true, nil, apierrors.NewInternalError(errors.New("apiserver temporary 500"))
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

		if _, err := r.WatchKustomizations(ctx); err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}

		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// Close w1 so Reflector retries Watch and hits retriable HTTP 500.
		w1.Stop()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		// Allow Watch to succeed again -> must recover to true even with 0 objects.
		unblockReconnect()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("stream_error_event_flips_down_and_recovers", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		w1 := watch.NewFake()
		w2 := watch.NewFake()
		defer w1.Stop()
		defer w2.Stop()

		allowReconnect := make(chan struct{})
		var closeOnce sync.Once
		unblockReconnect := func() { closeOnce.Do(func() { close(allowReconnect) }) }
		defer unblockReconnect()

		var calls atomic.Int32
		client.PrependWatchReactor("kustomizations", func(k8stesting.Action) (bool, watch.Interface, error) {
			if calls.Add(1) == 1 {
				return true, w1, nil
			}
			<-allowReconnect
			return true, w2, nil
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

		if _, err := r.WatchKustomizations(ctx); err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}

		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// Inject an in-stream Error event (e.g. apiserver 500 on watch stream).
		w1.Error(&metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    http.StatusInternalServerError,
			Reason:  metav1.StatusReasonInternalError,
			Message: "etcd leader changed",
		})

		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		unblockReconnect()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("list_allowed_watch_forbidden_stays_down", func(t *testing.T) {
		ks := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata":   map[string]any{"name": "apps", "namespace": "flux-system"},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, ks)

		watchDenied := make(chan struct{}, 4)
		client.PrependWatchReactor("kustomizations", func(k8stesting.Action) (bool, watch.Interface, error) {
			select {
			case watchDenied <- struct{}{}:
			default:
			}
			return true, nil, apierrors.NewForbidden(
				kustomizationGVR.GroupResource(),
				"",
				errors.New("watch denied by RBAC"),
			)
		})

		var mu sync.Mutex
		var sawTrue bool
		var history []bool
		r := NewDynamicReaderWithWatchState(client, func(up bool) {
			mu.Lock()
			history = append(history, up)
			if up {
				sawTrue = true
			}
			mu.Unlock()
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		evCh, err := r.WatchKustomizations(ctx)
		if err != nil {
			t.Fatalf("WatchKustomizations: %v", err)
		}

		// Wait for List to deliver the object AND Watch to fail with 403.
		select {
		case <-evCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial list event")
		}
		select {
		case <-watchDenied:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 403 watch attempt")
		}
		// Give any delayed sync goroutine a moment to settle.
		time.Sleep(100 * time.Millisecond)

		mu.Lock()
		gotTrue := sawTrue
		hist := append([]bool(nil), history...)
		mu.Unlock()
		if gotTrue {
			t.Fatalf("list-only RBAC (watch 403) falsely reported WatchState(true): history=%v", hist)
		}
	})

	t.Run("optional_crd_helmreleases_404_reports_up", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)
		notFoundErr := apierrors.NewNotFound(helmReleaseGVR.GroupResource(), "")
		client.PrependReactor("list", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, notFoundErr
		})
		client.PrependWatchReactor("helmreleases", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, nil, notFoundErr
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
		p := New(r, nil)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := p.WatchFailures(ctx); err != nil {
			t.Fatalf("WatchFailures: %v", err)
		}

		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("optional_crd_nomatch_error_reports_up", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)
		noMatchErr := &meta.NoResourceMatchError{PartialResource: helmReleaseGVR}
		client.PrependReactor("list", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, noMatchErr
		})
		client.PrependWatchReactor("helmreleases", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, nil, noMatchErr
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
		p := New(r, nil)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := p.WatchFailures(ctx); err != nil {
			t.Fatalf("WatchFailures: %v", err)
		}

		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("both_crds_404_reports_down", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		ks404 := make(chan struct{}, 4)
		hr404 := make(chan struct{}, 4)
		client.PrependReactor("list", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
			select {
			case ks404 <- struct{}{}:
			default:
			}
			return true, nil, apierrors.NewNotFound(kustomizationGVR.GroupResource(), "")
		})
		client.PrependReactor("list", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
			select {
			case hr404 <- struct{}{}:
			default:
			}
			return true, nil, apierrors.NewNotFound(helmReleaseGVR.GroupResource(), "")
		})

		var mu sync.Mutex
		var sawTrue bool
		var history []bool
		r := NewDynamicReaderWithWatchState(client, func(up bool) {
			mu.Lock()
			history = append(history, up)
			if up {
				sawTrue = true
			}
			mu.Unlock()
		})
		p := New(r, nil)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := p.WatchFailures(ctx); err != nil {
			t.Fatalf("WatchFailures: %v", err)
		}

		select {
		case <-ks404:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for kustomizations 404")
		}
		select {
		case <-hr404:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for helmreleases 404")
		}
		time.Sleep(100 * time.Millisecond)

		mu.Lock()
		gotTrue := sawTrue
		hist := append([]bool(nil), history...)
		mu.Unlock()
		if gotTrue {
			t.Fatalf("both CRDs 404 falsely reported WatchState(true): history=%v", hist)
		}
		if len(hist) == 0 || hist[len(hist)-1] {
			t.Fatalf("expected WatchState(false) when both CRDs 404, got history=%v", hist)
		}
	})

	t.Run("kustomizations_down_and_helmreleases_404_reports_down", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		ksFailed := make(chan struct{}, 4)
		hr404 := make(chan struct{}, 4)
		client.PrependReactor("list", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
			select {
			case ksFailed <- struct{}{}:
			default:
			}
			return true, nil, apierrors.NewInternalError(errors.New("kustomizations 500"))
		})
		client.PrependReactor("list", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
			select {
			case hr404 <- struct{}{}:
			default:
			}
			return true, nil, apierrors.NewNotFound(helmReleaseGVR.GroupResource(), "")
		})

		var mu sync.Mutex
		var sawTrue bool
		var history []bool
		r := NewDynamicReaderWithWatchState(client, func(up bool) {
			mu.Lock()
			history = append(history, up)
			if up {
				sawTrue = true
			}
			mu.Unlock()
		})
		p := New(r, nil)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := p.WatchFailures(ctx); err != nil {
			t.Fatalf("WatchFailures: %v", err)
		}

		select {
		case <-ksFailed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for kustomizations 500")
		}
		select {
		case <-hr404:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for helmreleases 404")
		}
		time.Sleep(100 * time.Millisecond)

		mu.Lock()
		gotTrue := sawTrue
		hist := append([]bool(nil), history...)
		mu.Unlock()
		if gotTrue {
			t.Fatalf("kustomizations down + helmreleases 404 falsely reported WatchState(true): history=%v", hist)
		}
	})

	t.Run("no_startup_flicker_while_second_crd_pending", func(t *testing.T) {
		ksWatchStarted := make(chan struct{})
		var ksOnce sync.Once
		allowHR := make(chan struct{})
		var hrOnce sync.Once
		unblockHR := func() { hrOnce.Do(func() { close(allowHR) }) }
		defer unblockHR()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					ksOnce.Do(func() { close(ksWatchStarted) })
					<-r.Context().Done()
					return
				}
				_, _ = w.Write([]byte(`{"apiVersion":"kustomize.toolkit.fluxcd.io/v1","kind":"KustomizationList","metadata":{"resourceVersion":"1"},"items":[]}`))
			case "/apis/helm.toolkit.fluxcd.io/v2/helmreleases":
				select {
				case <-allowHR:
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"the server could not find the requested resource","reason":"NotFound","code":404}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dc, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
		if err != nil {
			t.Fatalf("dynamic.NewForConfig: %v", err)
		}

		var mu sync.Mutex
		var history []bool
		notify := make(chan struct{}, 64)
		r := NewDynamicReaderWithWatchState(dc, func(up bool) {
			mu.Lock()
			history = append(history, up)
			mu.Unlock()
			select {
			case notify <- struct{}{}:
			default:
			}
		})
		p := New(r, nil)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := p.WatchFailures(ctx); err != nil {
			t.Fatalf("WatchFailures: %v", err)
		}

		// Wait for Kustomizations watch to open while HelmReleases is still blocked.
		select {
		case <-ksWatchStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for kustomizations watch")
		}
		time.Sleep(50 * time.Millisecond)

		mu.Lock()
		beforeHR := append([]bool(nil), history...)
		mu.Unlock()
		for _, up := range beforeHR {
			if up {
				t.Fatalf("startup flicker: reported up=true while helmreleases slot was still pending: history=%v", beforeHR)
			}
		}

		// Unblock HelmReleases -> 404 NotFound -> combined state transitions cleanly to true.
		unblockHR()
		waitUntil(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("stopped_observing_watch_ignores_buffered_events", func(t *testing.T) {
		bookmark := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"resourceVersion": "1",
				"annotations":     map[string]any{metav1.InitialEventsAnnotationKey: "true"},
			},
		}}
		for range 64 {
			inner := &stopRaceWatch{
				ch: make(chan watch.Event, 1),
				onStop: func(ch chan watch.Event) {
					ch <- watch.Event{Type: watch.Bookmark, Object: bookmark}
					close(ch)
				},
			}
			var fired atomic.Bool
			w := newObservingWatch(context.Background(), inner, true, func() {
				fired.Store(true)
			}, nil)
			w.Stop()
			for ev := range w.ResultChan() {
				_ = ev
			}
			if fired.Load() {
				t.Fatal("observingWatch fired onUp after Stop()")
			}
		}
	})
}

type stopRaceWatch struct {
	ch     chan watch.Event
	onStop func(chan watch.Event)
	once   sync.Once
}

func (w *stopRaceWatch) Stop() {
	w.once.Do(func() {
		if w.onStop != nil {
			w.onStop(w.ch)
		}
	})
}

func (w *stopRaceWatch) ResultChan() <-chan watch.Event {
	return w.ch
}
