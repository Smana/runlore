// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Smana/runlore/internal/providers"
)

// WorkloadOwnershipTool answers two questions the Git-only what_changed tool cannot
// (G4): (a) WHICH GitOps object owns a failing pod — resolved by walking real
// ownerReferences (Pod → ReplicaSet → Deployment/StatefulSet/DaemonSet, and Job → CronJob) and the
// top controller's Flux/ArgoCD tracking labels, not by name-guessing; and (b) whether
// the workload's LIVE state has DRIFTED from what GitOps applied (the classic
// "someone kubectl-edited it" cause).
//
// The drift line is one of four answers, and each says only what was checked:
//   - DRIFTED: Argo CD computes OutOfSync, or the live spec differs from the
//     kubectl.kubernetes.io/last-applied-configuration snapshot;
//   - owner not Ready, with its reason: a failed build or health check compares
//     nothing with the live state;
//   - no drift found: the owner reports Ready (Flux) or Synced (Argo CD), plus the
//     last-applied comparison when that snapshot exists;
//   - not assessed, with why.
//
// A full live-spec-vs-Git-render diff is deliberately OUT OF SCOPE (too heavy); this
// tool surfaces the drift VERDICT and which signal produced it, not the diff.
type WorkloadOwnershipTool struct {
	Kube      providers.OwnerWalker     // owner-chain walk + last-applied fallback
	Inspector providers.GitOpsInspector // authoritative engine drift verdict on the owning object
}

// Name returns the tool name.
func (t WorkloadOwnershipTool) Name() string { return "workload_ownership" }

// Description returns the tool description.
func (t WorkloadOwnershipTool) Description() string {
	return "Given a failing workload (namespace + label selector, or a specific pod), walk its " +
		"ownerReferences (Pod → ReplicaSet → Deployment/StatefulSet/DaemonSet, Job → CronJob) to find (a) WHICH " +
		"GitOps object owns it (Flux Kustomization/HelmRelease or Argo CD Application — resolved from the " +
		"controller's tracking labels, not guessed by name) and (b) whether the LIVE state has DRIFTED " +
		"from what GitOps applied (a manual `kubectl edit`/scale). The drift line answers DRIFTED, " +
		"no drift found, owner not Ready or not assessed: only the first two are verdicts. Use this when a workload is failing and " +
		"you need to know its GitOps owner and whether an out-of-band change caused it — what_changed only " +
		"sees Git, not live drift."
}

// Schema returns the JSON schema for the arguments.
func (t WorkloadOwnershipTool) Schema() string {
	return `{"type":"object","properties":{"namespace":{"type":"string"},"selector":{"type":"string","description":"optional label selector, e.g. app=harbor-core"},"pod":{"type":"string","description":"optional exact pod name; overrides the selector's first match"}},"required":["namespace"]}`
}

// Call resolves the owner chain and drift verdict and renders them compactly.
func (t WorkloadOwnershipTool) Call(ctx context.Context, args string) (string, error) {
	var in struct {
		Namespace string `json:"namespace"`
		Selector  string `json:"selector"`
		Pod       string `json:"pod"`
	}
	if err := json.Unmarshal([]byte(args), &in); err != nil {
		return "", fmt.Errorf("parse args: %w", err)
	}
	oc, err := t.Kube.WorkloadOwnership(ctx, in.Namespace, in.Selector, in.Pod)
	if err != nil {
		return "", err
	}

	if oc.WalkStopped != "" {
		recordGap(ctx, t.Name(), "owner chain of pods in namespace "+in.Namespace, oc.WalkStopped)
	}
	// Read before rendering: an owner that is only a guess is named once it is confirmed.
	owner := t.readOwner(ctx, &oc)

	var b strings.Builder
	// The owner chain, engine-agnostic: "pod → Deployment/harbor-core → managed by
	// Kustomization flux-system/harbor".
	b.WriteString(renderChain(oc))
	b.WriteString("\n")

	// A resolved GitOps owner + a top controller we can point the model at server-side.
	if oc.Top.Kind != "" {
		recordObserved(ctx, providers.Workload{Kind: oc.Top.Kind, Name: oc.Top.Name, Namespace: oc.Top.Namespace})
	}
	fmt.Fprintf(&b, "drift: %s\n", driftLine(oc, owner))
	return b.String(), nil
}

// ownerState is what reading the owning GitOps object established.
type ownerState struct {
	status providers.ResourceStatus
	unread string // why the status could not be read; "" when it was
}

// readOwner reads the status of the object the chain names, recording a gap when it
// could not. An owner named only by the shared instance label is removed from oc
// unless that read confirms it exists.
func (t WorkloadOwnershipTool) readOwner(ctx context.Context, oc *providers.OwnerChain) ownerState {
	if oc.ManagedByKind == "" {
		return ownerState{}
	}
	named := oc.ManagedByKind + " " + nsName(oc.ManagedByNamespace, oc.ManagedByName)
	var st ownerState
	gap := false
	if t.Inspector == nil {
		st.unread, gap = "no GitOps provider is wired to read it", !oc.OwnerUnconfirmed
	} else {
		rs, err := t.Inspector.ResourceStatus(ctx, providers.Workload{
			Kind: oc.ManagedByKind, Name: oc.ManagedByName, Namespace: oc.ManagedByNamespace,
		})
		lk, isLookup := providers.LookupOf(err)
		if err == nil && rs.NotFound {
			lk, isLookup = rs.Lookup, true
		}
		switch {
		case isLookup && lk.Reason == providers.LookupAbsent:
			st.unread = "it does not exist"
		case isLookup && (lk.Reason == providers.LookupUnresolvable || lk.Reason == providers.LookupKindNotServed):
			// A guessed Application on a cluster with no Argo CD is not missing evidence.
			st.unread, gap = "this cluster's GitOps provider cannot read it", !oc.OwnerUnconfirmed
		case apierrors.IsForbidden(err) || isLookup && lk.Reason == providers.LookupDenied:
			st.unread, gap = "access denied", true
		case err != nil:
			st.unread, gap = "reading it failed: "+err.Error(), true
		case rs.NotFound:
			st.unread, gap = "it could not be read", true
		default:
			st.status = rs
			// The owning GitOps object exists server-side — record it observed.
			recordObserved(ctx, rs.Workload)
		}
	}
	if gap {
		recordGap(ctx, t.Name(), "status of "+named, st.unread)
	}
	if oc.OwnerUnconfirmed && st.unread != "" {
		oc.Engine, oc.ManagedByKind, oc.ManagedByNamespace, oc.ManagedByName = "", "", "", ""
		return ownerState{unread: fmt.Sprintf("the %s label could not be confirmed as %s: %s",
			"app.kubernetes.io/instance", named, st.unread)}
	}
	if st.unread != "" {
		st.unread = "the status of " + named + " is unknown: " + st.unread
	}
	return st
}

// driftLine is the tool's answer on drift. It claims nothing that was not read.
func driftLine(oc providers.OwnerChain, owner ownerState) string {
	rs := owner.status
	sync := rs.Refs["sync"]
	argo := oc.Engine == providers.EngineArgoCD
	applied := ""
	if oc.DriftAssessed {
		applied = "; the live spec matches its last-applied configuration"
	}
	switch {
	case argo && strings.EqualFold(sync, "OutOfSync"):
		// Argo CD already computes drift.
		return fmt.Sprintf("DRIFTED — signal=argocd-outofsync; Argo CD Application %s is OutOfSync — the engine "+
			"computed that live state diverged from Git%s", nsName(oc.ManagedByNamespace, oc.ManagedByName), readyDetail(rs))
	case oc.Drift != nil && oc.Drift.Drifted:
		also := ""
		if rs.Ready == "False" {
			also = fmt.Sprintf(" (owner not Ready: %s%s)", emptyDash(rs.Reason), readyDetail(rs))
		}
		return fmt.Sprintf("DRIFTED — signal=%s; %s%s", oc.Drift.Signal, oc.Drift.Detail, also)
	case oc.ManagedByKind == "":
		why := owner.unread
		if why == "" {
			why = "no GitOps owner was resolved from the controller's tracking labels"
		}
		return "not assessed — " + why + applied
	case owner.unread != "":
		return "not assessed — " + owner.unread + applied
	case rs.Ready == "False":
		if argo && strings.EqualFold(sync, "Synced") {
			applied = "; Argo CD reports it Synced" + applied
		} else if applied == "" {
			applied = "; the live state was not compared"
		}
		return fmt.Sprintf("owner not Ready: %s%s%s", emptyDash(rs.Reason), readyDetail(rs), applied)
	}
	report := ""
	switch {
	case rs.Suspended:
		return "not assessed — " + oc.ManagedByKind + " " + oc.ManagedByName + " is suspended, so nothing reverts a manual edit" + applied
	case rs.Generation > 0 && rs.ObservedGeneration != 0 && rs.ObservedGeneration != rs.Generation:
		return fmt.Sprintf("not assessed — the owner reports Ready for generation %d, not the current generation %d%s",
			rs.ObservedGeneration, rs.Generation, applied)
	case argo && strings.EqualFold(sync, "Synced"):
		report = "Argo CD reports " + oc.ManagedByKind + " " + oc.ManagedByName + " Synced"
	case !argo && rs.Ready == "True":
		report = oc.ManagedByKind + " " + oc.ManagedByName + " reports Ready"
		if applied == "" {
			applied = "; the live spec was not compared (no kubectl last-applied baseline)"
		}
	case argo:
		return "not assessed — Argo CD reports sync status " + emptyDash(sync) + applied
	default:
		return fmt.Sprintf("not assessed — the owner reports Ready=%s (%s)%s", emptyDash(rs.Ready), emptyDash(rs.Reason), applied)
	}
	return "no drift found — " + report + applied
}

// renderChain renders the ownerReferences walk plus the resolved GitOps owner as one
// engine-agnostic line, e.g.:
//
//	pod/harbor-core-… → ReplicaSet/harbor-core-… → Deployment/harbor-core → managed by Kustomization flux-system/harbor
func renderChain(oc providers.OwnerChain) string {
	hops := make([]string, 0, len(oc.Chain))
	for _, l := range oc.Chain {
		hops = append(hops, l.Kind+"/"+l.Name)
	}
	chain := strings.Join(hops, " → ")
	if oc.WalkStopped != "" {
		chain += " (" + oc.WalkStopped + ")"
	}
	if oc.ManagedByKind == "" {
		switch {
		case oc.WalkStopped != "":
			return chain + " — owner unresolved"
		case oc.Top.Kind == "":
			return chain + " (no controller owner — a bare pod; no GitOps object owns it)"
		}
		return chain + " (no confirmed GitOps tracking label on the top controller — owner unresolved)"
	}
	owner := oc.ManagedByKind + " "
	if oc.ManagedByNamespace != "" {
		owner += oc.ManagedByNamespace + "/"
	}
	owner += oc.ManagedByName
	return fmt.Sprintf("%s → managed by %s (%s)", chain, owner, oc.Engine)
}

// readyDetail appends the owning object's Ready message when present, for context.
func readyDetail(rs providers.ResourceStatus) string {
	if rs.Message == "" {
		return ""
	}
	return ": " + rs.Message
}

func nsName(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "/" + name
}
