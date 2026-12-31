// SPDX-License-Identifier: Apache-2.0

package argocd

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestArgoCDWatchReliability(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		applicationGVR: "ApplicationList",
	}

	t.Run("quiet_zero_object_cluster_recovers_after_watch_error", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)

		w1 := watch.NewFake()
		w2 := watch.NewFake()
		defer w1.Stop()
		defer w2.Stop()

		var calls atomic.Int32
		client.PrependWatchReactor("applications", func(k8stesting.Action) (bool, watch.Interface, error) {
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

		if _, err := r.WatchApplications(ctx); err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

		// Initial 0-object watch becomes healthy.
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		// Drop w1 -> watch call 2 fails -> flips to false.
		w1.Stop()
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		// Watch call 3 opens w2 with 0 objects and 0 events -> must recover to true.
		waitUntilState(t, notify, 5*time.Second, func() bool {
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
		client.PrependWatchReactor("applications", func(k8stesting.Action) (bool, watch.Interface, error) {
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

		if _, err := r.WatchApplications(ctx); err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		w1.Stop()
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		unblockReconnect()
		waitUntilState(t, notify, 5*time.Second, func() bool {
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
		client.PrependWatchReactor("applications", func(k8stesting.Action) (bool, watch.Interface, error) {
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

		if _, err := r.WatchApplications(ctx); err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})

		w1.Error(&metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    http.StatusInternalServerError,
			Reason:  metav1.StatusReasonInternalError,
			Message: "etcd leader changed",
		})

		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && !history[len(history)-1]
		})

		unblockReconnect()
		waitUntilState(t, notify, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(history) > 0 && history[len(history)-1]
		})
	})

	t.Run("list_allowed_watch_forbidden_stays_down", func(t *testing.T) {
		app := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata":   map[string]any{"name": "checkout", "namespace": "argocd"},
			"spec":       map[string]any{"source": map[string]any{"repoURL": "https://github.com/org/repo", "path": "apps/checkout"}},
		}}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, app)

		watchDenied := make(chan struct{}, 4)
		client.PrependWatchReactor("applications", func(k8stesting.Action) (bool, watch.Interface, error) {
			select {
			case watchDenied <- struct{}{}:
			default:
			}
			return true, nil, apierrors.NewForbidden(
				applicationGVR.GroupResource(),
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

		evCh, err := r.WatchApplications(ctx)
		if err != nil {
			t.Fatalf("WatchApplications: %v", err)
		}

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
		time.Sleep(100 * time.Millisecond)

		mu.Lock()
		gotTrue := sawTrue
		hist := append([]bool(nil), history...)
		mu.Unlock()
		if gotTrue {
			t.Fatalf("list-only RBAC (watch 403) falsely reported WatchState(true): history=%v", hist)
		}
	})

	t.Run("stopped_observing_watch_ignores_buffered_events", func(t *testing.T) {
		bookmark := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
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
