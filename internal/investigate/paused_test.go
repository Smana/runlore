// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/providers/cluster"
)

type servedDiscovery []*metav1.APIResourceList

func (d servedDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) { return d, nil }

var pausedGVRs = map[string]schema.GroupVersionResource{
	"Deployment":    {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet":   {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"App":           {Group: "cloud.ogenki.io", Version: "v1alpha1", Resource: "apps"},
	"Kustomization": {Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"},
	"HelmRelease":   {Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"},
}

// k8sObj builds one served object; meta is merged into its metadata.
func k8sObj(kind, ns, name string, meta map[string]any, spec map[string]any) *unstructured.Unstructured {
	m := map[string]any{"name": name, "namespace": ns}
	for k, v := range meta {
		m[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": pausedGVRs[kind].GroupVersion().String(), "kind": kind, "metadata": m, "spec": spec,
	}}
}

// stateTool is resource_spec over a fake cluster; denied names a resource whose reads are refused.
func stateTool(denied string, gets *int, objs ...*unstructured.Unstructured) ResourceSpecTool {
	lists := servedDiscovery{}
	listKinds := map[schema.GroupVersionResource]string{}
	for kind, gvr := range pausedGVRs {
		lists = append(lists, &metav1.APIResourceList{GroupVersion: gvr.GroupVersion().String(),
			APIResources: []metav1.APIResource{{Name: gvr.Resource, Kind: kind, Namespaced: true}}})
		listKinds[gvr] = kind + "List"
	}
	ros := make([]runtime.Object, len(objs))
	for i, o := range objs {
		ros[i] = o
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, ros...)
	client.PrependReactor("get", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if gets != nil {
			*gets++
		}
		if a.GetResource().Resource == denied {
			return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "x", fmt.Errorf("rbac"))
		}
		return false, nil, nil
	})
	return ResourceSpecTool{Reader: cluster.NewSpecReader(client, lists)}
}

// stalePodKube has a Warning event from a pod that no longer exists.
func stalePodKube() *cluster.Reader {
	return cluster.New(fake.NewSimpleClientset(&corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "apps"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "podinfo-7d9f8b6c5d-abcde"},
		Type:           "Warning", Reason: "Unhealthy", Message: "readiness probe failed: HTTP 503",
	}))
}

type captureReviewer struct{ review string }

func (c *captureReviewer) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	c.review = req.Messages[0].Content
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "1", Name: submitVerdictsName,
		Args: `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.9,"reason":"ok"}]}`}}}, nil
}

// reviewOfRecall runs a recall of an entry blaming apps/podinfo and returns what the reviewer was sent.
func reviewOfRecall(t *testing.T, spec ResourceSpecTool) (string, providers.Investigation) {
	t.Helper()
	kube := stalePodKube()
	model := &captureReviewer{}
	var got providers.Investigation
	li := &LoopInvestigator{
		Tools:      []Tool{PodStatusTool{Kube: kube}, KubeEventsTool{Kube: kube}, spec},
		Verify:     true,
		Model:      model,
		OnComplete: func(inv providers.Investigation) { got = inv },
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Recall: &Recall{MinScore: 2.0, Catalog: fakeScored{hits: []catalog.ScoredEntry{
			{Entry: catalog.Entry{Title: "Podinfo down", Description: "App paused or Flux suspended",
				Path: "podinfo.md", Resource: "apps/podinfo"}, Score: 5.0}}}},
	}
	req := Request{Title: "PodinfoUnavailable", Workload: providers.Workload{Namespace: "apps", Name: "podinfo"}}
	if err := li.Investigate(context.Background(), req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if model.review == "" {
		t.Fatal("the reviewer was not asked")
	}
	return model.review, got
}

func ownedByApp() map[string]any {
	return map[string]any{"ownerReferences": []any{map[string]any{
		"apiVersion": "cloud.ogenki.io/v1alpha1", "kind": "App", "name": "podinfo", "uid": "u", "controller": true,
	}}}
}

func fluxLabelled() map[string]any {
	return map[string]any{"labels": map[string]any{
		"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system",
	}}
}

func TestRecalledPausedCause(t *testing.T) {
	deploy := func(meta map[string]any, replicas int64) *unstructured.Unstructured {
		return k8sObj("Deployment", "apps", "podinfo", meta, map[string]any{"replicas": replicas})
	}
	tests := []struct {
		name string
		objs []*unstructured.Unstructured
		want []string
	}{
		{"paused Crossplane object", []*unstructured.Unstructured{
			deploy(ownedByApp(), 1),
			k8sObj("App", "apps", "podinfo", map[string]any{"annotations": map[string]any{"crossplane.io/paused": "true"}}, map[string]any{}),
		}, []string{`App apps/podinfo: spec.suspend: not set; crossplane.io/paused: "true"`}},
		{"suspended Flux object", []*unstructured.Unstructured{
			deploy(fluxLabelled(), 1),
			k8sObj("Kustomization", "flux-system", "apps", nil, map[string]any{"suspend": true}),
		}, []string{`Kustomization flux-system/apps: spec.suspend: true`}},
		{"Deployment scaled to 0", []*unstructured.Unstructured{deploy(nil, 0)},
			[]string{`Deployment apps/podinfo: spec.suspend: not set; crossplane.io/paused: not set; spec.replicas: 0`}},
		{"composite behind a suspended Kustomization", []*unstructured.Unstructured{
			deploy(ownedByApp(), 0),
			k8sObj("App", "apps", "podinfo", fluxLabelled(), map[string]any{}),
			k8sObj("Kustomization", "flux-system", "apps", nil, map[string]any{"suspend": true}),
		}, []string{`App apps/podinfo:`, `Kustomization flux-system/apps: spec.suspend: true`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			review, got := reviewOfRecall(t, stateTool("", nil, tt.objs...))
			for _, want := range tt.want {
				if !strings.Contains(review, "[resource_spec] "+want) {
					t.Errorf("review lacks %q:\n%s", want, review)
				}
			}
			if !strings.Contains(review, "readiness probe failed") || !strings.Contains(review, "[pod gone]") {
				t.Errorf("the stale event must be kept and marked:\n%s", review)
			}
			if len(got.RootCauses) != 1 {
				t.Errorf("delivered causes = %d, want the recalled one", len(got.RootCauses))
			}
		})
	}
}

func TestRecalledCauseNotPaused(t *testing.T) {
	review, _ := reviewOfRecall(t, stateTool("", nil,
		k8sObj("Deployment", "apps", "podinfo", fluxLabelled(), map[string]any{"replicas": int64(2)}),
		k8sObj("Kustomization", "flux-system", "apps", nil, map[string]any{})))
	for _, want := range []string{
		"[resource_spec] Deployment apps/podinfo: spec.suspend: not set; crossplane.io/paused: not set; spec.replicas: 2",
		"[resource_spec] Kustomization flux-system/apps: spec.suspend: not set; crossplane.io/paused: not set",
	} {
		if !strings.Contains(review, want) {
			t.Errorf("review lacks %q:\n%s", want, review)
		}
	}
}

func TestPausedStateUnreadable(t *testing.T) {
	review, got := reviewOfRecall(t, stateTool("apps", nil,
		k8sObj("Deployment", "apps", "podinfo", ownedByApp(), map[string]any{"replicas": int64(1)})))
	if !strings.Contains(review, "paused state of App apps/podinfo") || !strings.Contains(review, "access denied") {
		t.Errorf("the reviewer must see the gap:\n%s", review)
	}
	if strings.Contains(review, "[resource_spec] App") {
		t.Errorf("an unread object must have no state:\n%s", review)
	}
	if !strings.Contains(strings.Join(got.Unchecked, "\n"), "paused state of App apps/podinfo") {
		t.Errorf("the gap must be on the delivered finding: %v", got.Unchecked)
	}
}

func TestPausedStateEntryObjectNotFound(t *testing.T) {
	review, _ := reviewOfRecall(t, stateTool("", nil))
	if !strings.Contains(review, "paused state of apps/podinfo") {
		t.Errorf("an entry object that was not found must be a gap:\n%s", review)
	}
}

// An entry can name the object with its kind, which is the only way to reach one that
// does not own the workload.
func TestEntryNamesAnObjectWithItsKind(t *testing.T) {
	paused := k8sObj("App", "infra", "bucket", map[string]any{"annotations": map[string]any{"crossplane.io/paused": "true"}}, map[string]any{})
	for ref, want := range map[string]string{
		"app.cloud.ogenki.io://infra/bucket": `crossplane.io/paused: "true"`,
		"app://infra/bucket":                 `crossplane.io/paused: "true"`,
		"app://*":                            "",
		"arn:aws:iam::1:role/x":              "",
	} {
		li := &LoopInvestigator{Tools: []Tool{stateTool("", nil, paused)}}
		inv := recalledInv()
		inv.RecalledResources = []string{ref}
		ctx := WithGaps(context.Background())
		_, transcript := li.confirmRecall(ctx, Request{Workload: providers.Workload{Namespace: "apps"}}, inv)
		if want == "" {
			if len(transcript) > 0 || len(gapsFrom(ctx)) > 0 {
				t.Errorf("%s names no object: transcript %v, gaps %v", ref, transcript, gapsFrom(ctx))
			}
			continue
		}
		if len(transcript) != 2 || !strings.Contains(transcript[1].Content, want) {
			t.Errorf("%s: transcript = %+v, want %q", ref, transcript, want)
		}
	}
}

// hungSpecTool answers only when its context ends.
type hungSpecTool struct{ ResourceSpecTool }

func (hungSpecTool) Call(ctx context.Context, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestConfirmGivesUpOnASlowCluster(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{hungSpecTool{}}, ToolTimeout: 20 * time.Millisecond}
	ctx := WithGaps(context.Background())
	start := time.Now()
	li.confirmRecall(ctx, Request{Workload: providers.Workload{Namespace: "apps", Name: "web"}}, recalledInv())
	if took := time.Since(start); took > 300*time.Millisecond {
		t.Fatalf("took %s: the limit must cover all the reads together", took)
	}
	if gaps := strings.Join(renderGaps(gapsFrom(ctx)), "\n"); !strings.Contains(gaps, "StatefulSet apps/web") {
		t.Errorf("what was not read must be a gap: %q", gaps)
	}
}

func TestConfirmStaysBounded(t *testing.T) {
	gets := 0
	var many []string
	for i := range 30 {
		many = append(many, fmt.Sprintf("apps/dep-%d", i))
	}
	li := &LoopInvestigator{Tools: []Tool{stateTool("", &gets)}}
	inv := recalledInv()
	inv.RecalledResources = many
	ctx := WithGaps(context.Background())
	li.confirmRecall(ctx, Request{Workload: providers.Workload{Namespace: "apps", Name: "web"}}, inv)
	if gets == 0 || gets > maxStateReads {
		t.Fatalf("reads = %d, want 1..%d", gets, maxStateReads)
	}
	if cut := renderGaps(gapsFrom(ctx)); !strings.Contains(strings.Join(cut, "\n"), "read limit") {
		t.Errorf("objects left unread must be a gap: %v", cut)
	}
}

func TestPodStatusMarksTerminatingPod(t *testing.T) {
	now := metav1.Now()
	kube := cluster.New(fake.NewSimpleClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "apps", DeletionTimestamp: &now, Finalizers: []string{"x"}}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e1", Namespace: "apps"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "web-1"}, Type: "Warning", Reason: "Unhealthy", Message: "503"},
	))
	out, err := PodStatusTool{Kube: kube}.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil || !strings.Contains(out, "terminating") {
		t.Fatalf("pod_status = %q, %v", out, err)
	}
	for _, args := range []string{`{"namespace":"apps"}`, `{"namespace":"apps","object":"web-1"}`} {
		out, err = KubeEventsTool{Kube: kube}.Call(context.Background(), args)
		if err != nil || !strings.Contains(out, "[pod terminating]") {
			t.Fatalf("kube_events %s = %q, %v", args, out, err)
		}
	}
}
