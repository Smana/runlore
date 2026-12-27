// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

type fakeKube struct {
	pods   []providers.PodStatus
	events []providers.KubeEvent
}

func (f fakeKube) PodStatuses(context.Context, string, string) ([]providers.PodStatus, error) {
	return f.pods, nil
}
func (f fakeKube) Events(context.Context, string, string, bool) ([]providers.KubeEvent, error) {
	return f.events, nil
}

func TestPodStatusTool(t *testing.T) {
	tool := PodStatusTool{Kube: fakeKube{pods: []providers.PodStatus{
		{Name: "harbor-registry-x", Phase: "Pending", Ready: "1/2", Reasons: []string{
			"registry: CreateContainerConfigError: couldn't find key username in Secret tooling/xplane-harbor-access-key",
		}},
	}}}
	out, err := tool.Call(context.Background(), `{"namespace":"tooling"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	// The exact root cause (the missing key) must reach the model.
	if !strings.Contains(out, "CreateContainerConfigError") || !strings.Contains(out, "couldn't find key username") {
		t.Fatalf("pod_status must surface the container reason + message, got:\n%s", out)
	}
	empty, _ := PodStatusTool{Kube: fakeKube{}}.Call(context.Background(), `{"namespace":"x"}`)
	if !strings.Contains(empty, "no pods") {
		t.Fatalf("expected empty message, got %q", empty)
	}
}

// B8 (CORE-707): pod_status output must carry podIP/nodeName so the model can bridge
// a network_drops IP back to a pod. Absent IPs (unscheduled pod) add no noise.
func TestPodStatusToolShowsIPs(t *testing.T) {
	tool := PodStatusTool{Kube: fakeKube{pods: []providers.PodStatus{
		{Name: "web-0", Phase: "Running", Ready: "1/1", PodIP: "10.42.3.7", NodeName: "ip-10-0-1-23", HostIP: "10.0.1.23"},
		{Name: "pending-0", Phase: "Pending", Ready: "0/1"},
	}}}
	out, err := tool.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !strings.Contains(out, "ip=10.42.3.7") || !strings.Contains(out, "node=ip-10-0-1-23") || !strings.Contains(out, "hostIP=10.0.1.23") {
		t.Fatalf("pod_status must surface podIP/node/hostIP for a scheduled pod, got:\n%s", out)
	}
	// A pod without an IP (unscheduled) must not render an empty ip=/node=.
	if strings.Contains(out, "ip= ") || strings.Contains(out, "node= ") {
		t.Fatalf("absent IPs must add no noise, got:\n%s", out)
	}
}

// selectorKube returns matched pods only for a specific selector, and allPods for
// the empty (whole-namespace) selector — modelling a workload whose real labels
// don't match a guessed `app=<name>` selector.
type selectorKube struct {
	matchSelector string
	matched       []providers.PodStatus
	allPods       []providers.PodStatus
}

func (f selectorKube) PodStatuses(_ context.Context, _ string, selector string) ([]providers.PodStatus, error) {
	if selector == "" {
		return f.allPods, nil
	}
	if selector == f.matchSelector {
		return f.matched, nil
	}
	return nil, nil
}
func (f selectorKube) Events(context.Context, string, string, bool) ([]providers.KubeEvent, error) {
	return nil, nil
}

// A guessed label selector that matches nothing must NOT read as an empty
// namespace: that false negative produced confident-but-wrong "workload not
// deployed" RCAs. pod_status falls back to the whole namespace so the real
// (e.g. CrashLoopBackOff) pods still reach the model.
func TestPodStatusToolSelectorFallback(t *testing.T) {
	tool := PodStatusTool{Kube: selectorKube{
		matchSelector: "app.kubernetes.io/name=image-gallery",
		allPods: []providers.PodStatus{
			{Name: "xplane-image-gallery-xwdk7", Phase: "Running", Ready: "0/1", Reasons: []string{
				"image-gallery: CrashLoopBackOff: back-off restarting failed container",
			}},
		},
	}}
	out, err := tool.Call(context.Background(), `{"namespace":"apps","selector":"app=xplane-image-gallery"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if strings.Contains(out, "no pods in namespace") {
		t.Fatalf("a non-matching selector must not read as an empty namespace, got:\n%s", out)
	}
	if !strings.Contains(out, "xplane-image-gallery-xwdk7") || !strings.Contains(out, "CrashLoopBackOff") {
		t.Fatalf("fallback must surface the real namespace pods, got:\n%s", out)
	}
	if !strings.Contains(out, "app=xplane-image-gallery") {
		t.Fatalf("fallback should note the selector that matched nothing, got:\n%s", out)
	}
}

func TestKubeEventsTool(t *testing.T) {
	lastSeen := time.Date(2026, 7, 1, 14, 3, 5, 0, time.UTC)
	tool := KubeEventsTool{Kube: fakeKube{events: []providers.KubeEvent{
		{Type: "Warning", Reason: "FailedScheduling", Object: "Pod/valkey-0", Count: 13, LastSeen: lastSeen,
			Message: "0/9 nodes are available: 4 Insufficient cpu, 2 Insufficient memory."},
	}}}
	out, err := tool.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !strings.Contains(out, "FailedScheduling") || !strings.Contains(out, "Insufficient cpu") || !strings.Contains(out, "13 events") {
		t.Fatalf("kube_events must surface reason + message + count, got:\n%s", out)
	}
	// The last-seen timestamp is what lets the model correlate an event to a
	// change/deploy time ("first BackOff at 14:03").
	if !strings.Contains(out, "2026-07-01T14:03:05Z") {
		t.Fatalf("kube_events must surface the event's last-seen time, got:\n%s", out)
	}
}

// K1 (v0.9): pod_status must render a time anchor — the restart count and the pod's
// age — compactly (e.g. "restarts=7 age=15m"). A pod with no restarts and no
// known age adds no noise.
func TestPodStatusToolShowsRestartsAndAge(t *testing.T) {
	tool := PodStatusTool{Kube: fakeKube{pods: []providers.PodStatus{
		{Name: "mem-hog", Phase: "Running", Ready: "0/1", Restarts: 7,
			CreatedAt: time.Now().Add(-15 * time.Minute)},
		{Name: "fresh", Phase: "Running", Ready: "1/1"},
	}}}
	out, err := tool.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !strings.Contains(out, "restarts=7") {
		t.Fatalf("pod_status must surface the restart count, got:\n%s", out)
	}
	if !strings.Contains(out, "age=") {
		t.Fatalf("pod_status must surface the pod age as a time anchor, got:\n%s", out)
	}
	// A pod with zero restarts and no age must not render restarts=0 noise.
	lines := strings.Split(out, "\n")
	for _, l := range lines {
		if strings.HasPrefix(l, "fresh ") && strings.Contains(l, "restarts=") {
			t.Fatalf("a pod with no restarts must not render restarts=, got line:\n%s", l)
		}
	}
}

// windowKube implements the EventWindower extension so we can assert the tool
// threads since_minutes through to it.
type windowKube struct {
	fakeKube
	gotSince int
}

func (f *windowKube) EventsSince(_ context.Context, _, _ string, _ bool, sinceMinutes int) ([]providers.KubeEvent, error) {
	f.gotSince = sinceMinutes
	return f.events, nil
}

// K2 (v0.9): kube_events exposes a since_minutes time window and threads it to a
// windowing reader when one is available.
func TestKubeEventsToolPassesSinceMinutes(t *testing.T) {
	wk := &windowKube{fakeKube: fakeKube{events: []providers.KubeEvent{
		{Type: "Warning", Reason: "BackOff", Object: "Pod/x", Message: "restarting"},
	}}}
	tool := KubeEventsTool{Kube: wk}
	if _, err := tool.Call(context.Background(), `{"namespace":"apps","since_minutes":45}`); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if wk.gotSince != 45 {
		t.Fatalf("since_minutes not threaded to the windowing reader: got %d, want 45", wk.gotSince)
	}
}

// A reader that is NOT a windower (the plain fakeKube) must still work — the tool
// falls back to the un-windowed Events call. Guards the safe default.
func TestKubeEventsToolNonWindowerFallback(t *testing.T) {
	tool := KubeEventsTool{Kube: fakeKube{events: []providers.KubeEvent{
		{Type: "Warning", Reason: "BackOff", Object: "Pod/x", Message: "restarting"},
	}}}
	out, err := tool.Call(context.Background(), `{"namespace":"apps","since_minutes":45}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !strings.Contains(out, "BackOff") {
		t.Fatalf("non-windower reader must still return events, got:\n%s", out)
	}
}

// A zero LastSeen (older API objects, fakes) must not render a bogus epoch time.
func TestKubeEventsToolZeroTimeOmitted(t *testing.T) {
	tool := KubeEventsTool{Kube: fakeKube{events: []providers.KubeEvent{
		{Type: "Warning", Reason: "BackOff", Object: "Pod/x", Message: "restarting"},
	}}}
	out, err := tool.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if strings.Contains(out, "0001-01-01") {
		t.Fatalf("kube_events must omit a zero timestamp, got:\n%s", out)
	}
}

// Several workloads can fail in one namespace, so a group's mark names the pods that left.
func TestKubeEventsNamesThePodsThatLeft(t *testing.T) {
	var events []providers.KubeEvent
	for _, p := range []string{"api-1", "web-1", "web-2", "web-3", "web-4"} {
		events = append(events, providers.KubeEvent{Type: "Warning", Reason: "Unhealthy", Object: "Pod/" + p, Message: "probe failed", Count: 1})
	}
	for want, living := range map[string][]string{
		"[1 of 5 pods gone or terminating: web-2]":                  {"api-1", "web-1", "web-3", "web-4"},
		"[4 of 5 pods gone or terminating: web-1, web-2, web-3, …]": {"api-1"},
		"[all pods gone or terminating]":                            nil,
	} {
		var pods []providers.PodStatus
		for _, p := range living {
			pods = append(pods, providers.PodStatus{Name: p})
		}
		out, err := KubeEventsTool{Kube: fakeKube{events: events, pods: pods}}.Call(context.Background(), `{"namespace":"apps"}`)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("want %q (err %v) in:\n%s", want, err, out)
		}
	}
}
