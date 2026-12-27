// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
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
	"github.com/Smana/runlore/internal/providers/cluster"
)

func clusterEvent(name, etype, reason, kind, object, source string, at time.Time) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "apps"},
		Type:           etype,
		Reason:         reason,
		Message:        "message of " + name,
		LastTimestamp:  metav1.NewTime(at),
		Source:         corev1.EventSource{Component: source},
		InvolvedObject: corev1.ObjectReference{Kind: kind, Name: object},
	}
}

func TestEventsNoiseDoesNotHideFailure(t *testing.T) {
	now := time.Now()
	var objs []runtime.Object
	for i := range 60 {
		objs = append(objs, clusterEvent(fmt.Sprintf("policy-%02d", i), corev1.EventTypeWarning, "PolicyViolation",
			"Deployment", fmt.Sprintf("web-%d", i%12), "kyverno-scan", now.Add(-time.Duration(i)*time.Second)))
	}
	objs = append(objs, clusterEvent("crash", corev1.EventTypeWarning, "BackOff", "Pod", "api-0", "kubelet", now.Add(-time.Hour)))
	tool := KubeEventsTool{Kube: cluster.New(fake.NewSimpleClientset(objs...))}

	out, err := tool.Call(t.Context(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.Contains(lines[0], "BackOff") || !strings.Contains(lines[0], "Pod/api-0") {
		t.Fatalf("the failure must come first:\n%s", out)
	}
	if len(lines) != 2 || !strings.Contains(lines[1], "60 events, 12 objects") {
		t.Fatalf("want one line for the policy reports:\n%s", out)
	}
	if newest := now.UTC().Format(time.RFC3339); !strings.Contains(lines[1], newest) ||
		!strings.Contains(lines[1], "message of policy-00") {
		t.Fatalf("a group must show its newest time and one example:\n%s", out)
	}
}

func TestEventsObjectListsAll(t *testing.T) {
	now := time.Now()
	var objs []runtime.Object
	for i := range 3 {
		objs = append(objs, clusterEvent(fmt.Sprintf("e%d", i), corev1.EventTypeWarning, "BackOff", "Pod", "api-0",
			"kubelet", now.Add(-time.Duration(i)*time.Minute)))
	}
	tool := KubeEventsTool{Kube: cluster.New(fake.NewSimpleClientset(objs...))}

	out, err := tool.Call(t.Context(), `{"namespace":"apps","object":"api-0"}`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if !strings.Contains(out, fmt.Sprintf("message of e%d", i)) {
			t.Fatalf("object must list events one by one:\n%s", out)
		}
	}
	if !strings.Contains(tool.Description(), "object") || !strings.Contains(tool.Description(), "one by one") {
		t.Fatalf("the description must say how to list events one by one: %s", tool.Description())
	}
}

func TestEventsPageCap(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{
			ListMeta: metav1.ListMeta{Continue: "more"},
			Items:    []corev1.Event{*clusterEvent("e", corev1.EventTypeWarning, "BackOff", "Pod", "api-0", "kubelet", time.Now())},
		}, nil
	})
	kube := cluster.New(client)
	for name, tool := range map[string]Tool{
		"kube_events":       KubeEventsTool{Kube: kube},
		"incident_timeline": IncidentTimelineTool{Kube: kube},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := WithGaps(t.Context())
			out, err := tool.Call(ctx, `{"namespace":"apps"}`)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "not all events were read") || !strings.Contains(out, "BackOff") {
				t.Errorf("the output must keep what was read and say the rest was not:\n%s", out)
			}
			if gaps := gapsFrom(ctx); len(gaps) != 1 {
				t.Errorf("gaps = %+v, want one", gaps)
			}
		})
	}
}

func TestEventGroupsCutIsAGap(t *testing.T) {
	var events []providers.KubeEvent
	for i := range maxToolRows + 3 {
		events = append(events, providers.KubeEvent{Type: "Warning", Reason: fmt.Sprintf("R%02d", i), Object: "Pod/a"})
	}
	ctx := WithGaps(t.Context())
	out, err := KubeEventsTool{Kube: fakeKube{events: events}}.Call(ctx, `{"namespace":"apps"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "3 more groups") || len(gapsFrom(ctx)) != 1 {
		t.Fatalf("a cut list must say so and record a gap: %+v\n%s", gapsFrom(ctx), out)
	}
}

// Leaving out only what is healthy or routine leaves no question open.
func TestHarmlessCutIsNotAGap(t *testing.T) {
	var events []providers.KubeEvent
	var pods []providers.PodStatus
	for i := range maxToolRows + 3 {
		events = append(events, providers.KubeEvent{Type: "Normal", Reason: fmt.Sprintf("R%02d", i), Object: "Pod/a"})
		pods = append(pods, providers.PodStatus{Name: fmt.Sprintf("p%02d", i), Phase: "Running", Healthy: true})
	}
	for name, call := range map[string]func(context.Context) (string, error){
		"events": func(ctx context.Context) (string, error) {
			return KubeEventsTool{Kube: fakeKube{events: events}}.Call(ctx, `{"namespace":"apps","all_types":true}`)
		},
		"pods": func(ctx context.Context) (string, error) {
			return PodStatusTool{Kube: fakeKube{pods: pods}}.Call(ctx, `{"namespace":"apps"}`)
		},
	} {
		ctx := WithGaps(t.Context())
		out, err := call(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "3 more") || len(gapsFrom(ctx)) != 0 {
			t.Errorf("%s: the cut must be said but is no gap: %+v\n%s", name, gapsFrom(ctx), out)
		}
	}
	pods[maxToolRows].Healthy = false
	ctx := WithGaps(t.Context())
	if _, err := (PodStatusTool{Kube: fakeKube{pods: pods}}).Call(ctx, `{"namespace":"apps"}`); err != nil {
		t.Fatal(err)
	}
	if len(gapsFrom(ctx)) != 1 {
		t.Errorf("an unhealthy pod left out is a gap: %+v", gapsFrom(ctx))
	}
}

func TestEventGroupOrder(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 1, 1, 0, m, 0, 0, time.UTC) }
	groups := groupEvents([]providers.KubeEvent{
		{Type: "Normal", Reason: "Pulled", Object: "Pod/a", LastSeen: at(9)},
		{Type: "Warning", Reason: "PolicyViolation", Object: "Pod/a", LastSeen: at(8)},
		{Type: "Warning", Reason: "SomethingNew", Object: "Pod/a", LastSeen: at(7)},
		{Type: "Warning", Reason: "FailedScheduling", Object: "Pod/a", LastSeen: at(6)},
		{Type: "Warning", Reason: "FailedMount", Object: "Pod/a", LastSeen: at(5)},
	})
	var got []string
	for _, g := range groups {
		got = append(got, g.reason)
	}
	if want := "FailedScheduling FailedMount SomethingNew PolicyViolation Pulled"; strings.Join(got, " ") != want {
		t.Fatalf("order = %v, want %s", got, want)
	}
}

// Events read in part can show a fault, but never that there is none.
func TestCulpritCheckOnCappedEvents(t *testing.T) {
	for name, tc := range map[string]struct {
		reason  string
		signs   int
		wantErr bool
	}{
		"a fault among what was read": {reason: "BackOff", signs: 1},
		"nothing among what was read": {reason: "Pulled", wantErr: true},
	} {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
			etype := corev1.EventTypeWarning
			object := "web"
			if tc.wantErr {
				object = "unrelated"
			}
			return true, &corev1.EventList{ListMeta: metav1.ListMeta{Continue: "more"}, Items: []corev1.Event{
				*clusterEvent("e", etype, tc.reason, "Deployment", object, "kubelet", time.Now())}}, nil
		})
		signs, err := KubeCulprit{Kube: cluster.New(client)}.Signs(t.Context(), "apps/web")
		if (err != nil) != tc.wantErr || (len(signs) > 0) != (tc.signs > 0) {
			t.Errorf("%s: signs = %v, err = %v", name, signs, err)
		}
	}
}
