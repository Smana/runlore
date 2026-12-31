// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Smana/runlore/internal/providers"
)

// fakeWorkloadLogs records the PodLogs call (incl. the previous flag) and returns
// canned lines. called reports whether the cluster was queried at all — the
// namespace-allowlist guard must reject out-of-allowlist requests BEFORE fetching.
type fakeWorkloadLogs struct {
	lines       providers.LogResult
	called      bool
	gotNS       string
	gotSelector string
	gotSince    int
	gotPrevious bool
}

func (f *fakeWorkloadLogs) PodLogs(_ context.Context, q providers.PodLogQuery) (providers.LogResult, error) {
	f.called = true
	f.gotNS, f.gotSelector, f.gotSince, f.gotPrevious = q.Namespace, q.LabelSelector, q.SinceMinutes, q.Previous
	return f.lines, nil
}

func TestPodLogsToolPreviousContainer(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{
		{Message: "web-abc: panic: runtime error: invalid memory address or nil pointer dereference"},
	}}
	tool := PodLogsTool{Logs: f, IncidentNamespace: "apps"}
	if tool.Name() != "pod_logs" {
		t.Fatalf("name=%q", tool.Name())
	}
	out, err := tool.Call(context.Background(), `{"namespace":"apps","selector":"app=web","since_minutes":15,"previous":true}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	// The crash output of a CrashLoopBackOff lives in the PREVIOUS container; the
	// tool must thread previous=true and the scoping through to the reader.
	if f.gotNS != "apps" || f.gotSelector != "app=web" || f.gotSince != 15 || !f.gotPrevious {
		t.Fatalf("unexpected query: ns=%q selector=%q since=%d previous=%v", f.gotNS, f.gotSelector, f.gotSince, f.gotPrevious)
	}
	if !strings.Contains(out, "panic: runtime error") {
		t.Fatalf("crash output not surfaced:\n%s", out)
	}
}

func TestPodLogsToolDefaultsCurrentContainer(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "web-abc: serving on :8080"}}}
	tool := PodLogsTool{Logs: f, IncidentNamespace: "apps"}
	if _, err := tool.Call(context.Background(), `{"namespace":"apps"}`); err != nil {
		t.Fatalf("Call: %v", err)
	}
	// previous defaults to false (current container), since defaults to 30m.
	if f.gotPrevious {
		t.Fatalf("previous should default to false")
	}
	if f.gotSince != 30 {
		t.Fatalf("since default = %d, want 30", f.gotSince)
	}
}

func TestPodLogsToolRequiresNamespace(t *testing.T) {
	tool := PodLogsTool{Logs: &fakeWorkloadLogs{}}
	if _, err := tool.Call(context.Background(), `{"selector":"app=web"}`); err == nil {
		t.Fatal("want an error when namespace is missing")
	}
}

func TestPodLogsToolEmpty(t *testing.T) {
	tool := PodLogsTool{Logs: &fakeWorkloadLogs{}, IncidentNamespace: "apps"}
	out, err := tool.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !strings.Contains(out, "no log lines") {
		t.Fatalf("want a no-lines note, got: %q", out)
	}
}

// The pod_logs tool streams raw pod logs (which carry secrets/PII) to the external
// LLM, so the model must not be able to pull logs from arbitrary namespaces.
// When AllowedNamespaces is nil (omitted), only the incident's own namespace is
// permitted; when non-nil, strictly AllowedNamespaces is permitted ([] disables
// pod_logs completely).

func TestPodLogsToolAllowsIncidentNamespace(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "web-abc: serving on :8080"}}}
	// No configured allowlist: only the incident's own namespace is permitted.
	tool := PodLogsTool{Logs: f, IncidentNamespace: "apps"}
	if _, err := tool.Call(context.Background(), `{"namespace":"apps","selector":"app=web"}`); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !f.called || f.gotNS != "apps" {
		t.Fatalf("incident namespace should be fetched: called=%v ns=%q", f.called, f.gotNS)
	}
}

func TestPodLogsToolAllowsConfiguredNamespace(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "kustomize-controller: reconciled"}}}
	// flux-system is not the incident namespace but is on the configured allowlist.
	tool := PodLogsTool{Logs: f, IncidentNamespace: "apps", AllowedNamespaces: []string{"flux-system"}}
	if _, err := tool.Call(context.Background(), `{"namespace":"flux-system","selector":"app=kustomize-controller"}`); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !f.called || f.gotNS != "flux-system" {
		t.Fatalf("allowlisted namespace should be fetched: called=%v ns=%q", f.called, f.gotNS)
	}
}

func TestPodLogsToolRejectsOutOfAllowlistNamespace(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "secret: SHOULD-NOT-LEAK"}}}
	tool := PodLogsTool{Logs: f, IncidentNamespace: "apps", AllowedNamespaces: []string{"flux-system"}}
	// kube-system is neither the incident namespace nor on the allowlist.
	out, err := tool.Call(context.Background(), `{"namespace":"kube-system"}`)
	if err != nil {
		t.Fatalf("the guard must return a non-fatal error string to the model, not a Go error: %v", err)
	}
	// Must not have queried the cluster — the guard runs BEFORE fetching.
	if f.called {
		t.Fatal("out-of-allowlist namespace must not reach the cluster log source")
	}
	// The message must be explanatory: name the rejected namespace and tell the
	// model where the allowed set comes from.
	if !strings.Contains(out, `namespace "kube-system" is not permitted for pod_logs`) {
		t.Fatalf("expected an explanatory rejection naming the namespace, got: %q", out)
	}
	if !strings.Contains(out, "pod_log_namespaces") {
		t.Fatalf("rejection should point at the pod_log_namespaces allowlist, got: %q", out)
	}
}

// fakeForbiddenLogs returns the RBAC denial the Kubernetes API produces when
// pods/log is not granted for the requested namespace.
type fakeForbiddenLogs struct{}

func (fakeForbiddenLogs) Query(context.Context, string, providers.TimeWindow) (providers.LogResult, error) {
	return nil, nil
}

func (fakeForbiddenLogs) PodLogs(_ context.Context, q providers.PodLogQuery) (providers.LogResult, error) {
	return nil, apierrors.NewForbidden(
		schema.GroupResource{Resource: "pods/log"}, "",
		errors.New(`User "system:serviceaccount:runlore:runlore" cannot get resource "pods/log" in API group "" in the namespace "`+q.Namespace+`"`))
}

// TestPodLogsForbiddenNamesTheLever pins the RBAC-denial message.
//
// The app layer always permits the INCIDENT's own namespace, while pods/log RBAC is
// granted only over the controller-log namespaces — deliberately, since pod logs
// carry secrets and are streamed to an external model. So a denial here is the
// normal, configured outcome for any incident outside those namespaces.
//
// Returning the raw Kubernetes error left the model to invent a reason: a real
// investigation reported "the runlore serviceaccount lacks pods/log RBAC in the
// tooling namespace", which reads to an operator like a misconfiguration to chase
// rather than a policy with a named lever. It must name the lever, and it must not
// fail the tool call — an expected denial is not an error.
func TestPodLogsForbiddenNamesTheLever(t *testing.T) {
	tool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "tooling"}
	out, err := tool.Call(context.Background(), `{"namespace":"tooling","selector":"app=harbor"}`)
	if err != nil {
		t.Fatalf("an expected RBAC denial must not fail the tool call: %v", err)
	}
	for _, want := range []string{"tooling", "rbac.controllerLogNamespaces", "deliberate"} {
		if !strings.Contains(out, want) {
			t.Errorf("denial message must contain %q so the operator can act on it:\n%s", want, out)
		}
	}
	// It must not read as a defect in RunLore.
	if strings.Contains(strings.ToLower(out), "lacks") {
		t.Errorf("message frames a deliberate boundary as a missing grant:\n%s", out)
	}
	// It must point at what DOES work, so the investigation recovers.
	if !strings.Contains(out, "kube_events") && !strings.Contains(out, "query_logs") {
		t.Errorf("message must name a usable alternative:\n%s", out)
	}
}

func TestPodLogsToolStrictAllowlistRejectsIncidentNamespace(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "should not be fetched"}}}
	tool := PodLogsTool{
		Logs:              f,
		IncidentNamespace: "payments",
		AllowedNamespaces: []string{"flux-system"},
	}

	// Non-nil AllowedNamespaces is strict: IncidentNamespace is NOT implicitly allowed.
	ctx := WithGaps(t.Context())
	out, err := tool.Call(ctx, `{"namespace":"payments"}`)
	if err != nil {
		t.Fatalf("Call: unexpected error: %v", err)
	}
	if f.called {
		t.Fatal("strict allowlist must refuse incident namespace before making any K8s API call")
	}
	for _, want := range []string{`namespace "payments" is not permitted for pod_logs`, "flux-system", "pod_log_namespaces"} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal must mention %q, got: %q", want, out)
		}
	}
	if gaps := gapsFrom(ctx); len(gaps) != 1 {
		t.Fatalf("expected 1 recorded pod_logs denied gap, got %+v", gaps)
	}

	// Allowed namespace in the allowlist still succeeds.
	f.lines = providers.LogResult{{Message: "kustomize-controller: reconciled"}}
	out, err = tool.Call(ctx, `{"namespace":"flux-system"}`)
	if err != nil {
		t.Fatalf("Call(flux-system): %v", err)
	}
	if !f.called || f.gotNS != "flux-system" {
		t.Fatalf("expected flux-system to be fetched, called=%v ns=%q", f.called, f.gotNS)
	}
	if !strings.Contains(out, "reconciled") {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestPodLogsToolDescriptionAdvertisesAllowedNamespaces(t *testing.T) {
	cases := []struct {
		name      string
		allowed   []string
		wantSub   []string
		forbidSub []string
	}{
		{
			name:    "single allowed namespace",
			allowed: []string{"flux-system"},
			wantSub: []string{"Allowed namespaces: flux-system.", "query_logs"},
		},
		{
			name:    "multiple allowed namespaces",
			allowed: []string{"flux-system", "argocd"},
			wantSub: []string{"Allowed namespaces: flux-system, argocd.", "query_logs"},
		},
		{
			name:      "nil fallback omits allowlist notice",
			allowed:   nil,
			forbidSub: []string{"Allowed namespaces:"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desc := PodLogsTool{AllowedNamespaces: tc.allowed}.Description()
			for _, sub := range tc.wantSub {
				if !strings.Contains(desc, sub) {
					t.Errorf("Description() = %q, want substring %q", desc, sub)
				}
			}
			for _, sub := range tc.forbidSub {
				if strings.Contains(desc, sub) {
					t.Errorf("Description() = %q, must not contain %q", desc, sub)
				}
			}
		})
	}
}

func TestPodLogsToolEmptyAllowlistDeniesAllAndOmittedFromLoop(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "should not be fetched"}}}
	tool := PodLogsTool{
		Logs:              f,
		IncidentNamespace: "payments",
		AllowedNamespaces: []string{}, // non-nil empty: disabled
	}

	// Direct Call must make zero K8s API calls even for the incident namespace.
	for _, ns := range []string{"payments", "flux-system"} {
		out, err := tool.Call(t.Context(), `{"namespace":"`+ns+`"}`)
		if err != nil {
			t.Fatalf("Call(%q): unexpected error: %v", ns, err)
		}
		if f.called {
			t.Fatalf("empty allowlist must make zero K8s API calls for %q", ns)
		}
		if !strings.Contains(out, "not permitted") {
			t.Fatalf("Call(%q) = %q, want refusal", ns, out)
		}
	}

	// Loop must omit pod_logs from the advertised tool specs completely.
	var gotSpecs []providers.ToolSpec
	model := &funcModel{complete: func(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
		gotSpecs = req.Tools
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{call(submitFindingsName, `{"verdict":"no_action","root_causes":[{"summary":"ok","confidence":0.9,"evidence":["checked"]}]}`)},
		}, nil
	}}
	li := &LoopInvestigator{
		Model: model,
		Tools: []Tool{
			PodLogsTool{Logs: f, AllowedNamespaces: []string{}},
			echoTool{name: "pod_status"},
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	req := Request{
		Title:    "PaymentsAlert",
		Workload: providers.Workload{Kind: "Deployment", Name: "checkout", Namespace: "payments"},
	}
	if err := li.Investigate(t.Context(), req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	for _, s := range gotSpecs {
		if s.Name == "pod_logs" {
			t.Fatalf("pod_logs must be omitted from tool specs when AllowedNamespaces is non-nil empty, got specs: %+v", gotSpecs)
		}
	}
}

func TestPodLogsToolNonEmptyAllowlistExposedInLoopWithAdvertisedNamespaces(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "should not be fetched"}}}
	var gotSpecs []providers.ToolSpec
	step := 0
	model := &funcModel{complete: func(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
		step++
		if step == 1 {
			gotSpecs = req.Tools
			// Even if the model ignores the description and calls pod_logs on the
			// incident namespace, the app layer refuses with 0 K8s API calls.
			return providers.CompletionResponse{
				ToolCalls: []providers.ToolCall{call("pod_logs", `{"namespace":"payments"}`)},
			}, nil
		}
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{call(submitFindingsName, `{"verdict":"no_action","root_causes":[{"summary":"ok","confidence":0.9,"evidence":["checked"]}]}`)},
		}, nil
	}}
	li := &LoopInvestigator{
		Model: model,
		Tools: []Tool{
			PodLogsTool{Logs: f, AllowedNamespaces: []string{"flux-system"}},
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	req := Request{
		Title:    "PaymentsAlert",
		Workload: providers.Workload{Kind: "Deployment", Name: "checkout", Namespace: "payments"},
	}
	if err := li.Investigate(t.Context(), req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if f.called {
		t.Fatal("pod_logs call for payments must not hit K8s API when allowlist is [flux-system]")
	}
	var podLogsSpec *providers.ToolSpec
	for i := range gotSpecs {
		if gotSpecs[i].Name == "pod_logs" {
			podLogsSpec = &gotSpecs[i]
			break
		}
	}
	if podLogsSpec == nil {
		t.Fatalf("pod_logs must remain registered when allowlist is [flux-system] so model can inspect controller logs")
	}
	if !strings.Contains(podLogsSpec.Description, "flux-system") {
		t.Fatalf("pod_logs tool spec description must advertise allowed namespace flux-system, got: %q", podLogsSpec.Description)
	}
}

func TestPodLogsToolNilAllowlistFallbackAndExposedInLoop(t *testing.T) {
	f := &fakeWorkloadLogs{lines: providers.LogResult{{Message: "checkout: listening"}}}
	tool := PodLogsTool{Logs: f, IncidentNamespace: "payments"} // AllowedNamespaces == nil

	// Incident namespace allowed.
	if _, err := tool.Call(t.Context(), `{"namespace":"payments"}`); err != nil {
		t.Fatalf("Call(payments): %v", err)
	}
	if !f.called || f.gotNS != "payments" {
		t.Fatalf("nil allowlist must permit incident namespace: called=%v ns=%q", f.called, f.gotNS)
	}

	// Other namespace refused with 0 K8s calls.
	f.called = false
	out, err := tool.Call(t.Context(), `{"namespace":"other"}`)
	if err != nil {
		t.Fatalf("Call(other): %v", err)
	}
	if f.called {
		t.Fatal("nil allowlist must refuse non-incident namespace without K8s call")
	}
	if !strings.Contains(out, "not permitted") {
		t.Fatalf("Call(other) = %q, want refusal", out)
	}
}
