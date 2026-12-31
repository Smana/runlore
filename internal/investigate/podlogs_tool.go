// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Smana/runlore/internal/providers"
)

// PodLogsTool reads recent logs from a workload's pods over the Kubernetes API,
// optionally the PREVIOUS (last-terminated) container — the crash output of a
// CrashLoopBackOff pod that the freshly-restarted container no longer has. This is
// the general workload-log reader (controller_logs is Flux-controller-only).
//
// Because pod logs carry secrets/PII and are streamed to the external LLM, the
// model is constrained at the application layer rather than trusting Kubernetes
// RBAC alone. A request for any disallowed namespace is rejected before the
// cluster is queried:
//   - AllowedNamespaces == nil (omitted): only IncidentNamespace is permitted.
//   - AllowedNamespaces != nil and non-empty: strictly those namespaces are
//     permitted (IncidentNamespace is NOT implicitly added).
//   - AllowedNamespaces != nil and empty ([]string{}): no namespace is permitted
//     and pod_logs is omitted from the loop's exposed tool specs.
type PodLogsTool struct {
	Logs providers.LogReader

	// IncidentNamespace is the namespace of the workload under investigation;
	// permitted when AllowedNamespaces is nil. Set per-investigation by the loop
	// from req.Workload.Namespace.
	IncidentNamespace string

	// AllowedNamespaces is the operator-configured allowlist of namespaces
	// pod_logs may read (config.investigation.pod_log_namespaces).
	//   - nil (omitted): fall back to IncidentNamespace only.
	//   - non-nil, non-empty: strictly permit only the listed namespaces.
	//   - non-nil, empty ([]string{}): disable pod_logs completely.
	AllowedNamespaces []string
}

// withIncidentNamespace returns a copy of the tool bound to this investigation's
// incident namespace. It implements incidentScoped so the loop can scope the shared
// tool per request without mutating it.
func (t PodLogsTool) withIncidentNamespace(ns string) Tool {
	t.IncidentNamespace = ns // t is a value receiver: mutating the copy is safe
	return t
}

// disabled reports whether the tool has an explicit empty allowlist and can never
// permit any namespace, so scopeTools / clusterToolsForEngine omit it from the
// advertised tool specs.
func (t PodLogsTool) disabled() bool {
	return t.AllowedNamespaces != nil && len(t.AllowedNamespaces) == 0
}

// namespaceAllowed reports whether ns is permitted by the configured allowlist:
//   - AllowedNamespaces != nil: strict membership in AllowedNamespaces only
//     (IncidentNamespace is NOT implicitly permitted).
//   - AllowedNamespaces == nil: IncidentNamespace only (an empty incident
//     namespace permits nothing).
func (t PodLogsTool) namespaceAllowed(ns string) bool {
	if ns == "" {
		return false
	}
	if t.AllowedNamespaces != nil {
		return slices.Contains(t.AllowedNamespaces, ns)
	}
	return ns == t.IncidentNamespace
}

// allowedSummary describes the active allowlist for non-fatal refusal messages.
func (t PodLogsTool) allowedSummary() string {
	switch {
	case t.AllowedNamespaces == nil:
		if t.IncidentNamespace != "" {
			return fmt.Sprintf("incident namespace %q only; widen via investigation.pod_log_namespaces", t.IncidentNamespace)
		}
		return "incident namespace only; configure investigation.pod_log_namespaces"
	case len(t.AllowedNamespaces) == 0:
		return "none — investigation.pod_log_namespaces is empty"
	default:
		return fmt.Sprintf("investigation.pod_log_namespaces allowlist: %s", strings.Join(t.AllowedNamespaces, ", "))
	}
}

// Name returns the tool name.
func (t PodLogsTool) Name() string { return "pod_logs" }

// Description returns the tool description.
func (t PodLogsTool) Description() string {
	base := "Read recent logs from a workload's pods in a namespace (optional label selector, e.g. app=web), over a window (default 30m). Set previous=true to read the LAST TERMINATED container's logs — the crash output of a CrashLoopBackOff/RunContainerError pod, which the freshly-restarted container no longer has. Reach for this when pod_status shows a container crash-looping and you need the actual panic/stack/error that killed it."
	if len(t.AllowedNamespaces) > 0 {
		return base + " Allowed namespaces: " + strings.Join(t.AllowedNamespaces, ", ") + ". Do not call pod_logs for other namespaces — use query_logs instead."
	}
	return base
}

// Schema returns the JSON schema for the arguments.
func (t PodLogsTool) Schema() string {
	return `{"type":"object","properties":` +
		`{"namespace":{"type":"string"},` +
		`"selector":{"type":"string","description":"optional label selector, e.g. app=web"},` +
		`"previous":{"type":"boolean","description":"read the last-terminated container (crash output) instead of the running one"},` +
		`"since_minutes":{"type":"integer"}},"required":["namespace"]}`
}

// Call fetches and renders the workload's recent pod logs.
func (t PodLogsTool) Call(ctx context.Context, args string) (string, error) {
	var in struct {
		Namespace    string `json:"namespace"`
		Selector     string `json:"selector"`
		Previous     bool   `json:"previous"`
		SinceMinutes int    `json:"since_minutes"`
	}
	if err := json.Unmarshal([]byte(args), &in); err != nil {
		return "", fmt.Errorf("parse args: %w", err)
	}
	if in.Namespace == "" {
		return "", fmt.Errorf("namespace is required")
	}
	// Application-layer guard: pod logs leak secrets/PII to the external LLM, so the
	// model may only read namespaces permitted by pod_log_namespaces (or the incident
	// namespace when pod_log_namespaces is nil/omitted). Return an explanatory,
	// NON-fatal string and do NOT touch the cluster.
	if !t.namespaceAllowed(in.Namespace) {
		// The operator's choice, but the evidence is missing unless collector-side
		// logs cover this namespace.
		recordPodLogDeniedGap(ctx, t.Name(), "pod logs of namespace "+in.Namespace, in.Namespace, "namespace not permitted")
		return fmt.Sprintf("namespace %q is not permitted for pod_logs (allowed: %s). "+
			"Use query_logs or logs_error_summary (collector-side) instead; if collector-side logs for %q succeed, "+
			"do NOT list this pod_logs refusal under data_gaps (mention it briefly as a one-line note in evidence/reasoning at most).",
			in.Namespace, t.allowedSummary(), in.Namespace), nil
	}
	since := in.SinceMinutes
	if since <= 0 {
		since = 30
	}
	lines, err := t.Logs.PodLogs(ctx, providers.PodLogQuery{Namespace: in.Namespace, LabelSelector: in.Selector, SinceMinutes: since, Previous: in.Previous})
	if err != nil {
		// An RBAC denial here is EXPECTED and configuration-driven, not a fault: when
		// pod_log_namespaces is omitted (incident-namespace fallback) or wider than
		// RBAC, the app layer permits a namespace where pods/log RBAC is deliberately
		// withheld because pod logs carry secrets and are streamed to an external model.
		//
		// Surfacing the raw Kubernetes "is forbidden" here left the model to invent a
		// reason. It reported "the runlore serviceaccount lacks pods/log RBAC in the
		// tooling namespace", which reads to an operator like a misconfiguration to
		// chase rather than a policy with a named lever. Say which lever.
		if apierrors.IsForbidden(err) {
			recordPodLogDeniedGap(ctx, t.Name(), "pod logs of namespace "+in.Namespace, in.Namespace, "access denied")
			return fmt.Sprintf("pod logs for namespace %q are not readable: pods/log RBAC is granted only "+
				"over the configured controller-log namespaces, because pod logs may carry secrets and are "+
				"sent to the model. This is a deliberate boundary, not a fault — an operator widens it by "+
				"adding %q to rbac.controllerLogNamespaces. Use kube_events, pod_status, query_logs or "+
				"logs_error_summary (collector-side, redacted) instead. If collector-side logs (query_logs / "+
				"logs_error_summary) for %q succeed, do NOT list this pod_logs refusal under data_gaps "+
				"(mention it briefly as a one-line note in evidence/reasoning at most).", in.Namespace, in.Namespace, in.Namespace), nil
		}
		return "", err
	}
	if len(lines) == 0 {
		return "no log lines matched", nil
	}
	recordLogGaps(ctx, t.Name(), "pod logs of namespace "+in.Namespace, lines)
	var b strings.Builder
	renderNewestLogLines(ctx, &b, lines, t.Name(), "pod logs of namespace "+in.Namespace)
	return b.String(), nil
}

// recordLogGaps records what the reader marked as unread among the lines.
func recordLogGaps(ctx context.Context, tool, what string, lines providers.LogResult) {
	for _, l := range lines {
		if l.Gap != "" {
			recordGap(ctx, tool, what, l.Gap)
		}
	}
}
