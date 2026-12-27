// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Smana/runlore/internal/providers"
)

// GitOpsStatusTool exposes a GitOps/Kubernetes resource's status (a Flux Ready
// condition or an Argo CD Application's health/sync), key spec refs, and recent
// Events — so the model can learn WHY a resource is failing, not just that it is.
type GitOpsStatusTool struct {
	Inspector providers.GitOpsInspector
	// Engine is the configured GitOps engine ("argocd"/"flux"), which bounds the kinds
	// this tool advertises and accepts. See GitOpsKinds for why that bound matters:
	// a kind the engine cannot own is answerable only with a misleading negative.
	Engine string
}

// Name returns the tool name.
func (t GitOpsStatusTool) Name() string { return "gitops_resource_status" }

// Description returns the tool description, describing only the engine this deployment
// actually runs: naming the other one's concepts alongside an enum that refuses them is
// the same dead end as advertising its kinds.
func (t GitOpsStatusTool) Description() string {
	lens := "its Flux Ready condition"
	if t.Engine == "argocd" {
		lens = "the Argo CD Application's health/sync"
	}
	return "Get a GitOps resource's status (" + lens + ": status, reason, message), key spec " +
		"refs, and recent Events. Use this to learn WHY a resource is failing — follow its refs " +
		"to the root. This reads GitOps objects ONLY, not arbitrary Kubernetes resources: " +
		gitopsKindProse(t.Engine)
}

// Schema returns the JSON schema for the arguments.
func (t GitOpsStatusTool) Schema() string { return gitopsKindSchema(t.Engine) }

// Call fetches the resource status and renders it.
func (t GitOpsStatusTool) Call(ctx context.Context, args string) (string, error) {
	var in struct{ Kind, Name, Namespace string }
	if err := json.Unmarshal([]byte(args), &in); err != nil {
		return "", fmt.Errorf("parse args: %w", err)
	}
	// Refuse an out-of-scope kind BEFORE the lookup. The schema enum should already have
	// prevented it, but a provider that ignores enums (or an MCP client) must not reach a
	// path whose only possible answer is a misleading negative.
	//
	// The guard also CANONICALISES: it matches case-insensitively (the model writes the
	// kind as prose) while the providers resolve by exact map lookup, so forwarding the
	// model's spelling verbatim is what let "helmrelease" pass the guard and then fail
	// to resolve.
	kind, ok := canonicalGitOpsKind(t.Engine, in.Kind)
	if !ok {
		return gitopsUnsupportedKind(t.Engine, in.Kind), nil
	}
	in.Kind = kind
	rs, err := t.Inspector.ResourceStatus(ctx, providers.Workload{Kind: in.Kind, Name: in.Name, Namespace: in.Namespace})
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("%s %s/%s", in.Kind, in.Namespace, in.Name)
	// A provider that found the object in another namespace says which.
	ns := in.Namespace
	if rs.Workload.Namespace != "" {
		ns = rs.Workload.Namespace
	}
	if rs.NotFound {
		// Reports the lookup, not a verdict — and reports WHICH lookup, from the scopes
		// the provider actually completed. The first version of this fix still asserted
		// "no such object exists" over a fixed scope list that named flux-system even on
		// Argo CD, where nothing ever searches it. See gitopsLookupAnswer.
		recordLookupGap(ctx, t.Name(), id, rs.Lookup)
		return gitopsLookupAnswer(id, rs.Lookup), nil
	}
	// F2: the inspector confirmed this resource exists server-side — record it observed.
	recordObserved(ctx, providers.Workload{Kind: in.Kind, Name: in.Name, Namespace: ns})
	id = fmt.Sprintf("%s %s/%s", in.Kind, ns, in.Name)
	var b strings.Builder
	fmt.Fprintf(&b, "%s  Ready=%s", id, emptyDash(rs.Ready))
	if rs.Reason != "" {
		fmt.Fprintf(&b, " (%s)", rs.Reason)
	}
	b.WriteString("\n")
	if rs.Suspended {
		b.WriteString("  suspended: spec.suspend is true, so nothing is reconciled and Ready is from before\n")
	}
	if rs.Generation > 0 && rs.ObservedGeneration != 0 && rs.ObservedGeneration != rs.Generation {
		fmt.Fprintf(&b, "  not applied: spec is at generation %d but the controller last observed %d; Ready describes an older spec\n",
			rs.Generation, rs.ObservedGeneration)
	}
	if rs.Message != "" {
		fmt.Fprintf(&b, "  message: %s\n", rs.Message)
	}
	for _, k := range sortedKeys(rs.Refs) {
		fmt.Fprintf(&b, "  %s: %s\n", k, rs.Refs[k])
	}
	if rs.EventsError != "" {
		recordGap(ctx, t.Name(), "events of "+id, rs.EventsError)
		fmt.Fprintf(&b, "  events: not read (%s)\n", rs.EventsError)
	}
	if len(rs.Events) > 0 {
		b.WriteString("Events:\n")
		for i, e := range rs.Events {
			if i >= maxToolRows {
				fmt.Fprintf(&b, "  … (%d more)\n", len(rs.Events)-i)
				break
			}
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	return b.String(), nil
}

func emptyDash(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
