// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/providers/cluster"
)

// ownedDeployment is pod → ReplicaSet → Deployment "web" with the given metadata.
func ownedDeployment(labels, annotations map[string]string) []runtime.Object {
	ctrl := true
	ref := func(kind, name string) []metav1.OwnerReference {
		return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: &ctrl}}
	}
	return []runtime.Object{
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "apps", OwnerReferences: ref("ReplicaSet", "web-rs")}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "web-rs", Namespace: "apps", OwnerReferences: ref("Deployment", "web")}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps", Labels: labels, Annotations: annotations}},
	}
}

var fluxLabels = map[string]string{
	"kustomize.toolkit.fluxcd.io/name":      "web",
	"kustomize.toolkit.fluxcd.io/namespace": "flux-system",
}

func ownership(t *testing.T, objs []runtime.Object, inspector providers.GitOpsInspector) (string, []Gap) {
	t.Helper()
	ctx := WithGaps(t.Context())
	tool := WorkloadOwnershipTool{Kube: cluster.New(fake.NewSimpleClientset(objs...)), Inspector: inspector}
	out, err := tool.Call(ctx, `{"namespace":"apps"}`)
	if err != nil {
		t.Fatal(err)
	}
	return out, gapsFrom(ctx)
}

// inspector answers every status read with one result.
type inspector struct {
	status providers.ResourceStatus
	err    error
}

func (i inspector) ResourceStatus(context.Context, providers.Workload) (providers.ResourceStatus, error) {
	return i.status, i.err
}

func (inspector) DependencyTree(context.Context, providers.Workload) (providers.DepNode, error) {
	return providers.DepNode{}, nil
}

var errDenied = apierrors.NewForbidden(schema.GroupResource{Resource: "applications"}, "x", errors.New("no"))

func TestOwnershipStatusForbidden(t *testing.T) {
	out, gaps := ownership(t, ownedDeployment(fluxLabels, nil), inspector{err: errDenied})
	if !strings.Contains(out, "drift: not assessed") || strings.Contains(out, "none detected") || strings.Contains(out, "no drift found") {
		t.Fatalf("an unread status must be not assessed:\n%s", out)
	}
	if len(gaps) != 1 {
		t.Fatalf("gaps = %+v, want one", gaps)
	}
}

func TestOwnershipNotReady(t *testing.T) {
	for _, reason := range []string{"BuildFailed", "ReconciliationFailed", "HealthCheckFailed"} {
		out, _ := ownership(t, ownedDeployment(fluxLabels, nil),
			inspector{status: providers.ResourceStatus{Ready: "False", Reason: reason}})
		if !strings.Contains(out, "owner not Ready: "+reason) || strings.Contains(out, "DRIFTED") ||
			strings.Contains(out, "no drift found") {
			t.Errorf("%s: want owner not Ready and no drift verdict:\n%s", reason, out)
		}
	}
}

// A Ready that no longer describes the live object says nothing about drift.
func TestOwnershipStaleReady(t *testing.T) {
	for name, status := range map[string]providers.ResourceStatus{
		"suspended":  {Ready: "True", Suspended: true},
		"generation": {Ready: "True", Generation: 7, ObservedGeneration: 3},
	} {
		out, _ := ownership(t, ownedDeployment(fluxLabels, nil), inspector{status: status})
		if strings.Contains(out, "no drift found") || !strings.Contains(out, "not assessed") || !strings.Contains(out, name) {
			t.Errorf("%s: drift claimed from a stale Ready:\n%s", name, out)
		}
	}
}

func TestOwnershipNoBaseline(t *testing.T) {
	out, gaps := ownership(t, ownedDeployment(fluxLabels, nil),
		inspector{status: providers.ResourceStatus{Ready: "True"}})
	if !strings.Contains(out, "no drift found") || !strings.Contains(out, "reports Ready") ||
		!strings.Contains(out, "not compared") || strings.Contains(out, "matches its last-applied") {
		t.Fatalf("without a baseline only the owner's report may be claimed:\n%s", out)
	}
	if len(gaps) != 0 {
		t.Fatalf("gaps = %+v, want none", gaps)
	}
}

func TestOwnershipUnknownStatus(t *testing.T) {
	out, _ := ownership(t, ownedDeployment(fluxLabels, nil),
		inspector{status: providers.ResourceStatus{Ready: "Unknown", Reason: "Progressing"}})
	if !strings.Contains(out, "drift: not assessed") {
		t.Fatalf("a reconciling owner has no verdict:\n%s", out)
	}
}

func TestOwnershipGenericLabel(t *testing.T) {
	labels := map[string]string{"app.kubernetes.io/instance": "x"}
	tests := []struct {
		name      string
		inspector inspector
		gaps      int
	}{
		{name: "no such Application", inspector: inspector{status: providers.ResourceStatus{
			NotFound: true, Lookup: providers.Lookup{Reason: providers.LookupAbsent}}}},
		{name: "no Argo CD to ask", inspector: inspector{
			err: &providers.LookupError{Lookup: providers.Lookup{Reason: providers.LookupUnresolvable}, Err: errors.New("no mapping")}}},
		{name: "read denied", inspector: inspector{err: errDenied}, gaps: 1},
		{name: "search denied", inspector: inspector{status: providers.ResourceStatus{
			NotFound: true, Lookup: providers.Lookup{Reason: providers.LookupDenied}}}, gaps: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, gaps := ownership(t, ownedDeployment(labels, nil), tt.inspector)
			if !strings.Contains(out, "owner unresolved") || strings.Contains(out, "managed by") {
				t.Errorf("an unconfirmed label must not name an owner:\n%s", out)
			}
			if len(gaps) != tt.gaps {
				t.Errorf("gaps = %+v, want %d", gaps, tt.gaps)
			}
		})
	}
	t.Run("the Application exists", func(t *testing.T) {
		out, _ := ownership(t, ownedDeployment(labels, nil),
			inspector{status: providers.ResourceStatus{Ready: "True", Refs: map[string]string{"sync": "Synced"}}})
		if !strings.Contains(out, "managed by Application apps/x") || !strings.Contains(out, "Synced") {
			t.Errorf("a confirmed Application is the owner:\n%s", out)
		}
	})
}

func TestOwnershipArgoTrackingID(t *testing.T) {
	labels := map[string]string{"app.kubernetes.io/instance": "release-x"}
	synced := inspector{status: providers.ResourceStatus{Ready: "True", Refs: map[string]string{"sync": "Synced"}}}
	for annotation, want := range map[string]string{
		"shop:apps/Deployment:apps/web":        "Application apps/shop ",
		"argocd_shop:apps/Deployment:apps/web": "Application argocd/shop ",
		// An annotation copied from another object names nothing, as in Argo CD.
		"other:apps/Deployment:apps/api": "Application apps/release-x ",
	} {
		out, _ := ownership(t, ownedDeployment(labels, map[string]string{"argocd.argoproj.io/tracking-id": annotation}), synced)
		if !strings.Contains(out, want) {
			t.Errorf("%s: want %q in:\n%s", annotation, want, out)
		}
	}
}

func TestOwnershipWalkStopped(t *testing.T) {
	objs := ownedDeployment(fluxLabels, nil)
	out, gaps := ownership(t, objs[:1], nil) // the ReplicaSet cannot be read
	if strings.Contains(out, "bare pod") || !strings.Contains(out, "could not be read") || len(gaps) != 1 {
		t.Fatalf("a broken walk is not a bare pod: %+v\n%s", gaps, out)
	}
}

func podStatusOutput(t *testing.T, pods ...runtime.Object) string {
	t.Helper()
	out, err := PodStatusTool{Kube: cluster.New(fake.NewSimpleClientset(pods...))}.Call(t.Context(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPodStatusEvicted(t *testing.T) {
	out := podStatusOutput(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted", Message: "The node was low on resource: memory."},
	})
	if !strings.Contains(out, "Evicted: The node was low on resource: memory.") {
		t.Fatalf("eviction reason missing:\n%s", out)
	}
}

func TestPodStatusUnschedulable(t *testing.T) {
	out := podStatusOutput(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
			Message: "0/3 nodes are available: 3 Insufficient cpu.",
		}}},
	})
	if !strings.Contains(out, "Unschedulable: 0/3 nodes are available: 3 Insufficient cpu.") {
		t.Fatalf("scheduling reason missing:\n%s", out)
	}
}

func TestPodStatusCompleted(t *testing.T) {
	out := podStatusOutput(t,
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "a-job", Namespace: "apps"},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
				Name: "c", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}},
			}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "z-broken", Namespace: "apps"},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		})
	if !strings.HasPrefix(out, "z-broken") {
		t.Fatalf("a completed pod must not rank with the failures:\n%s", out)
	}
}

// apiServer serves one pod and its container logs, as the kubelet would.
func apiServer(t *testing.T, pod corev1.Pod, logs func(w http.ResponseWriter, container string)) *cluster.Reader {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			logs(w, r.URL.Query().Get("container"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(corev1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{pod}})
	}))
	t.Cleanup(srv.Close)
	client, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return cluster.New(client)
}

func refuse(w http.ResponseWriter, code int, reason metav1.StatusReason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status: metav1.StatusFailure, Reason: reason, Message: message, Code: int32(code)})
}

var onePod = corev1.Pod{
	ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"},
	Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
}

func podLogsOutput(t *testing.T, reader *cluster.Reader, args string) (string, []Gap) {
	t.Helper()
	ctx := WithGaps(t.Context())
	out, err := PodLogsTool{Logs: reader, IncidentNamespace: "apps"}.Call(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	return out, gapsFrom(ctx)
}

func TestPodLogsInitContainer(t *testing.T) {
	pod := onePod
	pod.Spec.InitContainers = []corev1.Container{{Name: "migrate"}}
	pod.Status = corev1.PodStatus{
		Phase:      corev1.PodPending,
		Conditions: []corev1.PodCondition{{Type: corev1.PodInitialized, Status: corev1.ConditionFalse}},
	}
	reader := apiServer(t, pod, func(w http.ResponseWriter, c string) {
		if c == "app" {
			refuse(w, 400, metav1.StatusReasonBadRequest, `container "app" in pod "web" is waiting to start: PodInitializing`)
			return
		}
		_, _ = fmt.Fprintln(w, "migration failed")
	})
	out, gaps := podLogsOutput(t, reader, `{"namespace":"apps"}`)
	if !strings.HasPrefix(out, "web/migrate: migration failed") {
		t.Fatalf("the init container's log must come first:\n%s", out)
	}
	if len(gaps) != 0 {
		t.Fatalf("a container that has not started has no log, which is no gap: %+v", gaps)
	}
}

func TestPodLogsForbidden(t *testing.T) {
	reader := apiServer(t, onePod, func(w http.ResponseWriter, _ string) {
		refuse(w, 403, metav1.StatusReasonForbidden, `pods "web" is forbidden`)
	})
	out, gaps := podLogsOutput(t, reader, `{"namespace":"apps"}`)
	if !strings.Contains(out, "rbac.controllerLogNamespaces") {
		t.Fatalf("want the RBAC explanation:\n%s", out)
	}
	if len(gaps) != 1 {
		t.Fatalf("gaps = %+v, want one", gaps)
	}
}

func TestPodLogsNamespaceNotPermittedIsAGap(t *testing.T) {
	_, gaps := podLogsOutput(t, nil, `{"namespace":"other"}`)
	if len(gaps) != 1 {
		t.Fatalf("gaps = %+v, want one", gaps)
	}
}

func TestPodLogsUnreadContainerIsAGap(t *testing.T) {
	reader := apiServer(t, onePod, func(w http.ResponseWriter, _ string) {
		refuse(w, 500, metav1.StatusReasonInternalError, "kubelet unreachable")
	})
	out, gaps := podLogsOutput(t, reader, `{"namespace":"apps"}`)
	if !strings.Contains(out, "log stream failed") || len(gaps) != 1 {
		t.Fatalf("an unread log must be shown and be a gap: %+v\n%s", gaps, out)
	}
}

func TestPodLogsKeepsTheCrash(t *testing.T) {
	reader := apiServer(t, onePod, func(w http.ResponseWriter, _ string) {
		for i := range 90 {
			_, _ = fmt.Fprintf(w, "2026-12-27T10:%02d:%02dZ step %c%c\n", i/60, i%60, 'a'+i/26, 'a'+i%26)
		}
		_, _ = fmt.Fprint(w, "2026-12-27T10:05:00Z panic: nil map\n")
	})
	out, gaps := podLogsOutput(t, reader, `{"namespace":"apps"}`)
	if !strings.Contains(out, "panic: nil map") || strings.Contains(out, "step aa") || !strings.Contains(out, "41 older") {
		t.Fatalf("the end of the log must be kept:\n%s", out)
	}
	if strings.Index(out, "step dl") > strings.Index(out, "panic") {
		t.Fatalf("lines must stay in order:\n%s", out)
	}
	if len(gaps) != 1 {
		t.Fatalf("gaps = %+v, want one", gaps)
	}
}

func TestNewestLogLinesKeepWhatStillHappens(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 12, 27, 10, 0, s, 0, time.UTC) }
	lines := providers.LogResult{
		{Message: "web/init: log stream failed", Gap: "log of web/init unread"}, // no time: it must stay
		{Time: at(0), Message: "retrying"},                                      // first seen early, still going on
	}
	for i := range maxToolRows + 5 {
		lines = append(lines, providers.LogLine{Time: at(1 + i%50), Message: fmt.Sprintf("step %c%c", 'a'+i/26, 'a'+i%26)})
	}
	lines = append(lines, providers.LogLine{Time: at(59), Message: "retrying"})
	var b strings.Builder
	renderNewestLogLines(t.Context(), &b, lines, "pod_logs", "logs")
	for _, want := range []string{"log stream failed", "retrying (x2", "7 older"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}

func TestPodLogsLongLine(t *testing.T) {
	reader := apiServer(t, onePod, func(w http.ResponseWriter, _ string) {
		_, _ = fmt.Fprintf(w, "%s\npanic: x\n", strings.Repeat("a", 2<<20))
	})
	out, gaps := podLogsOutput(t, reader, `{"namespace":"apps"}`)
	if !strings.Contains(out, "panic: x") || !strings.Contains(out, "line cut") || len(out) > 20_000 {
		t.Fatalf("want the long line cut and the rest read, got %d bytes ending %q", len(out), out[max(0, len(out)-200):])
	}
	if len(gaps) != 1 {
		t.Fatalf("gaps = %+v, want one", gaps)
	}
}
