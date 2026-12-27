// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Smana/runlore/internal/providers"
)

// TestEventsWarnOnlyOrdersByOwnTimestamp guards against a filtered-slice /
// original-index mismatch: when warnOnly drops a Normal event, the surviving
// Warning events must still be returned most-recent-first by THEIR OWN
// timestamps — not ordered by whichever original-list entry happened to land at
// their post-filter index.
func TestEventsWarnOnlyOrdersByOwnTimestamp(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := func(name, reason, etype string, ageSec int) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Type:           etype,
			Reason:         reason,
			LastTimestamp:  metav1.NewTime(base.Add(time.Duration(ageSec) * time.Second)),
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p1"},
		}
	}
	// List order (a, b, c): a NEW Normal event that warnOnly drops, then an OLD
	// warning, then a NEW warning. The dropped Normal sits at the original index
	// the buggy comparator reads for the first surviving warning.
	r := New(fake.NewSimpleClientset(
		ev("a-normal", "NormalEvt", corev1.EventTypeNormal, 100),
		ev("b-warn-old", "WarnOld", corev1.EventTypeWarning, 10),
		ev("c-warn-new", "WarnNew", corev1.EventTypeWarning, 50),
	))

	out, err := r.Events(context.Background(), "apps", "", true)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("warnOnly should return 2 warnings (Normal filtered), got %d: %+v", len(out), out)
	}
	if out[0].Reason != "WarnNew" || out[1].Reason != "WarnOld" {
		t.Fatalf("warnings not most-recent-first by own timestamp: got [%s, %s], want [WarnNew, WarnOld]",
			out[0].Reason, out[1].Reason)
	}
}

// K2 (v0.9): kube_events fetched a single un-windowed page and only sorted
// newest-first AFTER fetching — in a busy namespace the newest events can live on
// a page never fetched. EventsSince must window by time (since_minutes), drop
// events older than the window, and return the newest in-window events first.
func TestEventsSinceWindowsAndOrders(t *testing.T) {
	now := time.Now()
	ev := func(name, reason string, ago time.Duration) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Type:           corev1.EventTypeWarning,
			Reason:         reason,
			LastTimestamp:  metav1.NewTime(now.Add(-ago)),
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p1"},
		}
	}
	r := New(fake.NewSimpleClientset(
		ev("old", "TooOld", 90*time.Minute), // outside a 30m window
		ev("mid", "InWindowOld", 20*time.Minute),
		ev("new", "InWindowNew", 2*time.Minute),
	))

	out, err := r.EventsSince(context.Background(), "apps", "", true, 30)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("since_minutes=30 must drop the 90m-old event, got %d: %+v", len(out), out)
	}
	if out[0].Reason != "InWindowNew" || out[1].Reason != "InWindowOld" {
		t.Fatalf("in-window events must be newest-first: got [%s, %s]", out[0].Reason, out[1].Reason)
	}
	for _, e := range out {
		if e.Reason == "TooOld" {
			t.Fatalf("out-of-window event leaked: %+v", out)
		}
	}
}

// A zero window must be equivalent to the un-windowed Events call (safe default:
// a test-cluster run must not regress today's behavior).
func TestEventsSinceZeroWindowEqualsEvents(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := func(name string, ageSec int) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Type:           corev1.EventTypeWarning,
			Reason:         name,
			LastTimestamp:  metav1.NewTime(base.Add(time.Duration(ageSec) * time.Second)),
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p1"},
		}
	}
	r := New(fake.NewSimpleClientset(ev("a", 10), ev("b", 50)))
	since, err := r.EventsSince(context.Background(), "apps", "", true, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	plain, err := r.Events(context.Background(), "apps", "", true)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(since) != len(plain) || len(since) != 2 {
		t.Fatalf("zero window must match Events: since=%d plain=%d", len(since), len(plain))
	}
	if since[0].Reason != plain[0].Reason || since[1].Reason != plain[1].Reason {
		t.Fatalf("zero window ordering diverged from Events: %+v vs %+v", since, plain)
	}
}

// Without a window, a Warning on the second page used to be invisible.
func TestEventsReadsEveryPageWithoutAWindow(t *testing.T) {
	cs := fake.NewSimpleClientset()
	calls := 0
	cs.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		l := &corev1.EventList{Items: []corev1.Event{{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("e%d", calls), Namespace: "apps"},
			Type:       corev1.EventTypeWarning, Reason: fmt.Sprintf("Page%d", calls),
			LastTimestamp: metav1.NewTime(time.Now()),
		}}}
		if calls == 1 {
			l.Continue = "next"
		}
		return true, l, nil
	})

	out, err := New(cs).EventsSince(context.Background(), "apps", "", true, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("want both pages, got %d events: %+v", len(out), out)
	}
}

// A server that never stops paging must not unbound the fetch.
func TestEventsStopsAtThePageCap(t *testing.T) {
	cs := fake.NewSimpleClientset()
	calls := 0
	cs.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		return true, &corev1.EventList{ListMeta: metav1.ListMeta{Continue: "more"}}, nil
	})

	if _, err := New(cs).Events(context.Background(), "apps", "", true); !errors.Is(err, providers.ErrEventsCapped) {
		t.Fatalf("Events: %v", err)
	}
	if calls != eventMaxPages {
		t.Fatalf("list calls = %d, want the cap %d", calls, eventMaxPages)
	}
}

// Normal events must be filtered out by the API server, or they fill the pages
// and push the Warnings past the page cap.
func TestEventsSelectsOnTheAPIServer(t *testing.T) {
	tests := []struct {
		name     string
		object   string
		warnOnly bool
		want     string
	}{
		{name: "everything", want: ""},
		{name: "one object", object: "p1", want: "involvedObject.name=p1"},
		{name: "warnings", warnOnly: true, want: "type=Warning"},
		{name: "warnings of one object", object: "p1", warnOnly: true, want: "involvedObject.name=p1,type=Warning"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			var got []string
			cs.PrependReactor("list", "events", func(a k8stesting.Action) (bool, runtime.Object, error) {
				got = append(got, a.(k8stesting.ListAction).GetListRestrictions().Fields.String())
				return true, &corev1.EventList{}, nil
			})

			if _, err := New(cs).Events(context.Background(), "apps", tc.object, tc.warnOnly); err != nil {
				t.Fatalf("Events: %v", err)
			}
			if strings.Join(got, ";") != tc.want {
				t.Fatalf("field selector = %q, want %q", got, tc.want)
			}
		})
	}
}

// events.k8s.io reports a repeating event through its series: LastTimestamp stays
// empty and EventTime is the FIRST sighting, so a live fault read as old and a
// window dropped it.
func TestEventsSinceUsesTheSeries(t *testing.T) {
	first, last := time.Now().Add(-3*time.Hour), time.Now().Add(-time.Minute).Truncate(time.Second)
	r := New(fake.NewSimpleClientset(&corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "apps"},
		Type:       corev1.EventTypeWarning,
		EventTime:  metav1.NewMicroTime(first),
		Series:     &corev1.EventSeries{Count: 9, LastObservedTime: metav1.NewMicroTime(last)},
	}))

	out, err := r.EventsSince(context.Background(), "apps", "", true, 30)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("an event still repeating is inside the window, got %d events", len(out))
	}
	if !out[0].LastSeen.Equal(last) {
		t.Errorf("LastSeen = %s, want the series' last observation %s", out[0].LastSeen, last)
	}
	if out[0].Count != 9 {
		t.Errorf("Count = %d, want the series' 9", out[0].Count)
	}
}
