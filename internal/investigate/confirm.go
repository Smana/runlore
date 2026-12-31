// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// recallUnconfirmedCap is the recall-confidence ceiling applied when current cluster
// state could not be gathered to confront the recalled entry.
const recallUnconfirmedCap = 0.70

// recallConfirmTools are the read-only, namespace-scoped checks used to confront a
// recalled finding with current cluster state, in priority order. They are the same
// tools the agent uses, resolved from the loop's tool set.
var recallConfirmTools = []string{"pod_status", "kube_events"}

// confirmRecall gathers current cluster state for the recalled workload and appends
// it to the top hypothesis's evidence, so the verify pass can judge the recalled
// cause against reality rather than a tautology. Best-effort: a missing namespace,
// absent tools, or a tool error gathers nothing. Empty output does not count, but
// "no pods"/"no events" does — that IS real current state.
//
// It returns those results in two forms, which are not redundant:
//
//   - the evidence bullets are what the DELIVERED card shows a human;
//   - the transcript is what the REVIEWER is allowed to treat as verified fact.
//
// The distinction matters because verifyPrompt's groundedness rule (verify.go)
// requires each cited piece of evidence to trace to a tool result in the transcript
// excerpt, and treats what it cannot find there as unverified. The recall path used
// to pass a nil transcript, so renderForReview emitted no excerpt at all and that
// rule was unsatisfiable BY CONSTRUCTION: every recalled finding was, correctly by
// its own instructions, downgraded. The confirm output was sitting right there in the
// evidence list, but as an assertion by the author rather than as tool output the
// reviewer could check against — precisely the distinction the rule draws.
//
// Handing over the same results as a transcript makes the review sharper, not softer:
// a reviewer that can read current state can now CONTRADICT a stale or poisoned entry
// (entry says pods are OOMKilling, pod_status shows them Running) instead of being
// reduced to "cannot verify" on everything.
//
// A nil transcript means nothing was gathered — the only state the caller needs, and
// the case it de-rates via recallUnconfirmedCap.
func (li *LoopInvestigator) confirmRecall(ctx context.Context, req Request, inv providers.Investigation) (providers.Investigation, []providers.Message) {
	return li.confirmRecallWith(ctx, req, inv, li.Tools)
}

func (li *LoopInvestigator) confirmRecallWith(ctx context.Context, req Request, inv providers.Investigation, tools []Tool) (providers.Investigation, []providers.Message) {
	if req.Workload.Namespace == "" || len(inv.RootCauses) == 0 {
		return inv, nil
	}
	byName := make(map[string]Tool, len(tools))
	for _, t := range tools {
		byName[t.Name()] = t
	}
	// Invariant across the loop (it encodes the namespace only). Recording the SAME
	// string the call was made with also keeps the transcript's args honest by
	// construction, rather than resting on two marshals agreeing.
	args := confirmArgs(req.Workload)
	// One synthetic assistant turn carrying the calls, then one tool turn per result —
	// the shape transcriptExcerpt walks to label each result with the tool that
	// produced it. Call IDs are deterministic (no loop ran, so nothing else mints them).
	var calls []providers.ToolCall
	var results []providers.Message
	for _, name := range recallConfirmTools {
		t, ok := byName[name]
		if !ok {
			continue
		}
		cctx, gc := startGapCall(ctx, providers.ToolCall{Name: name, Args: args})
		out, err := callTool(cctx, t, args, li.Log)
		if err != nil {
			if ctx.Err() == nil {
				recordGap(cctx, name, gc.what(), err.Error())
			}
			if li.Log != nil {
				li.Log.Debug("recall confirm tool failed", "tool", name, "err", err)
			}
			continue
		}
		if out = strings.TrimSpace(out); out == "" {
			gc.done()
			continue
		}
		// The same LLM-vendor egress boundary dispatchTools applies to every tool
		// result. This path calls the tool directly rather than through runTool, so
		// this is the only place it can be applied — and it must be, because BOTH
		// forms below reach the verify model, and redactInvestigation does not run
		// until deliver(), long after verify. Redact before truncating so a secret
		// near the cap is still masked.
		out, trimmed := redactOutput(out, li.MaxToolOutputBytes)
		if trimmed > 0 {
			recordGap(cctx, name, gc.what(), "output cut")
		}
		gc.done()
		inv.RootCauses[0].Evidence = append(inv.RootCauses[0].Evidence,
			fmt.Sprintf("current state — %s:\n%s", name, out))
		id := "recall-confirm-" + name
		calls = append(calls, providers.ToolCall{ID: id, Name: name, Args: args})
		results = append(results, providers.Message{Role: "tool", ToolCallID: id, Content: out})
	}
	// Whether something stopped the workload on purpose: no event or pod list says it.
	states := li.confirmStates(ctx, byName[resourceSpecName], req.Workload, inv.RecalledResources)
	if len(states) > 0 {
		lines := make([]string, len(states))
		for i, s := range states {
			lines[i] = s.line
			id := fmt.Sprintf("recall-confirm-%s-%d", resourceSpecName, i)
			calls = append(calls, providers.ToolCall{ID: id, Name: resourceSpecName, Args: s.args})
			results = append(results, providers.Message{Role: "tool", ToolCallID: id, Content: s.line})
		}
		inv.RootCauses[0].Evidence = append(inv.RootCauses[0].Evidence,
			fmt.Sprintf("current state — %s:\n%s", resourceSpecName, strings.Join(lines, "\n")))
	}
	if len(results) == 0 {
		return inv, nil
	}
	return inv, append([]providers.Message{{Role: "assistant", ToolCalls: calls}}, results...)
}

// resourceSpecName is the tool the paused state is read with.
var resourceSpecName = ResourceSpecTool{}.Name()

// maxStateReads bounds the objects read for one recall. An entry can name many, and
// each may be tried as several kinds.
const maxStateReads = 10

// stateRead is one object to read for its paused state.
type stateRead struct {
	providers.ObjectRef
	// guess marks a kind tried for a ref that names none: finding nothing there says
	// nothing by itself.
	guess bool
}

// objectStateLine is what one read found, as the reviewer and the card see it.
type objectStateLine struct{ args, line string }

// guessedKinds are tried for a "namespace/name" ref, which carries no kind.
var guessedKinds = []providers.ObjectRef{
	{Group: "apps", Kind: "Deployment"},
	{Group: "apps", Kind: "StatefulSet"},
	{Group: "kustomize.toolkit.fluxcd.io", Kind: "Kustomization"},
	{Group: "helm.toolkit.fluxcd.io", Kind: "HelmRelease"},
}

// guesses returns the reads that may find the object "namespace/name" among kinds.
func guesses(namespace, name string, kinds []providers.ObjectRef) []stateRead {
	out := make([]stateRead, len(kinds))
	for i, k := range kinds {
		k.Namespace, k.Name = namespace, name
		out[i] = stateRead{ObjectRef: k, guess: true}
	}
	return out
}

// namedReads returns the reads that may find the object an entry's frontmatter names:
// "namespace/name", or "kind[.group]://[namespace/]name". A bare namespace, an ARN or a
// pattern names no object.
func namedReads(ref string) []stateRead {
	kind, path, typed := strings.Cut(ref, "://")
	if !typed {
		kind, path = "", ref
	}
	ns, name, ok := strings.Cut(path, "/")
	if !ok {
		ns, name = "", path
	}
	if name == "" || strings.ContainsAny(name, "/:*") || strings.ContainsAny(ns, ":*") {
		return nil
	}
	if typed {
		k, group, _ := strings.Cut(kind, ".")
		return guesses(ns, name, []providers.ObjectRef{{Group: group, Kind: k}})
	}
	if ns == "" {
		return nil
	}
	return guesses(ns, name, guessedKinds)
}

// workloadReads returns the reads that find the incident's own workload.
func workloadReads(w providers.Workload) []stateRead {
	workloads := guessedKinds[:2]
	switch {
	case w.Name == "":
		return nil
	case w.Kind == "":
		return guesses(w.Namespace, providers.NormalizeWorkloadName(w.Name), workloads)
	case strings.EqualFold(w.Kind, "Pod"):
		return guesses(w.Namespace, providers.NormalizePodName(w.Name), workloads)
	}
	own := providers.ObjectRef{Kind: w.Kind, Namespace: w.Namespace, Name: w.Name}
	// The guesses' spelling, so that the same object is not read twice.
	for _, k := range guessedKinds {
		if strings.EqualFold(k.Kind, own.Kind) {
			own.Kind, own.Group = k.Kind, k.Group
		}
	}
	return []stateRead{{ObjectRef: own}}
}

// confirmStates reads whether the objects behind a recall are suspended, paused or
// scaled to zero: the workload and what manages it, then what the entry names. What
// could not be read is a gap, so that silence is never taken for "not paused".
func (li *LoopInvestigator) confirmStates(ctx context.Context, t Tool, w providers.Workload, named []string) []objectStateLine {
	queue := workloadReads(w)
	var refs []string // the entry's objects, each of which should lead to some state
	for _, ref := range named {
		reads := namedReads(ref)
		if len(reads) == 0 {
			continue
		}
		refs = append(refs, nsName(reads[0].Namespace, reads[0].Name))
		queue = append(queue, reads...)
	}
	if t == nil {
		if len(queue) > 0 {
			recordGap(ctx, resourceSpecName, "paused state of "+w.Ref(), "no tool here reads objects")
		}
		return nil
	}
	// One limit for all the reads: a slow API server must not hold back a known answer.
	if li.ToolTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, li.ToolTimeout)
		defer cancel()
	}
	var out []objectStateLine
	seen := map[string]bool{}
	unserved := map[string]bool{} // kinds this cluster does not have: asking again costs a full discovery
	found := map[string]bool{}    // "namespace/name" of an object that was read
	unread := map[string]bool{}   // "namespace/name" already reported as a gap
	reads := 0
	for len(queue) > 0 && ctx.Err() == nil {
		r := queue[0]
		queue = queue[1:]
		ref := nsName(r.Namespace, r.Name)
		key := r.Kind + " " + ref
		if seen[key] || (r.guess && unserved[r.Kind]) {
			continue
		}
		if reads == maxStateReads {
			recordGap(ctx, resourceSpecName, "paused state of "+key+" and any further object",
				fmt.Sprintf("read limit of %d objects reached", maxStateReads))
			return out
		}
		seen[key] = true
		reads++
		args := specArgs(r.ObjectRef)
		cctx, gc := startGapCall(ctx, providers.ToolCall{Name: resourceSpecName, Args: args})
		id := key
		raw, err := t.Call(cctx, args)
		var why string
		switch {
		case err != nil:
			why = "reading it failed: " + redact.Secrets(err.Error())
		case outcomeIs(raw, specAbsent):
			gc.done()
			if !r.guess {
				out = append(out, objectStateLine{args, id + ": does not exist"})
				found[ref] = true
			}
			continue
		case r.guess && outcomeIs(raw, specUnknownKind):
			gc.done()
			unserved[r.Kind] = true
			continue
		case outcomeIs(raw, specForbidden):
			why = "access denied"
		default:
			line, managers, ok := parseState(raw)
			// The header names what was read: a cluster-scoped kind has no namespace.
			if head, _, full := strings.Cut(raw, " ("); ok && full {
				id = head
			}
			if ok {
				gc.done()
				found[ref] = true
				out = append(out, objectStateLine{args, redact.Secrets(id + ": " + line)})
				// Its managers come next, ahead of the entry's other names.
				next := make([]stateRead, len(managers))
				for i, m := range managers {
					next[i] = stateRead{ObjectRef: m}
				}
				queue = append(next, queue...)
				continue
			}
			why, _, _ = strings.Cut(raw, "\n")
		}
		unread[ref] = true
		recordGap(cctx, resourceSpecName, "paused state of "+id, why)
	}
	if len(queue) > 0 {
		recordGap(ctx, resourceSpecName, "paused state of "+queue[0].Kind+" "+nsName(queue[0].Namespace, queue[0].Name)+
			" and any further object", "out of time")
		return out
	}
	for _, ref := range refs {
		if !found[ref] && !unread[ref] {
			recordGap(ctx, resourceSpecName, "paused state of "+ref, "no such object of a kind that can be paused")
		}
	}
	return out
}

func specArgs(o providers.ObjectRef) string {
	m := map[string]string{"kind": o.Kind, "name": o.Name, "namespace": o.Namespace}
	if o.Group != "" {
		m["group"] = o.Group
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// outcomeIs reports whether resource_spec answered with this outcome instead of an object.
func outcomeIs(out, outcome string) bool {
	first, _, _ := strings.Cut(out, "\n")
	return strings.Contains(first, ": "+outcome+" — ")
}

// parseState reads the state block of a resource_spec answer. ok is false when there
// is none: nothing was read.
func parseState(out string) (line string, managers []providers.ObjectRef, ok bool) {
	lines := strings.Split(out, "\n")
	i := slices.Index(lines, stateHeader)
	if i < 0 {
		return "", nil, false
	}
	suspend, paused, replicas := "not set", "not set", ""
	for _, l := range lines[i+1:] {
		if v, found := strings.CutPrefix(l, stateSuspend); found {
			suspend = v
		} else if v, found := strings.CutPrefix(l, statePaused); found {
			paused = v
		} else if v, found := strings.CutPrefix(l, stateReplicas); found {
			replicas = "; spec.replicas: " + v
		} else if v, found := strings.CutPrefix(l, stateManager); found {
			if f := strings.Fields(v); len(f) == 4 {
				managers = append(managers, providers.ObjectRef{
					Group: f[0], Kind: f[1], Namespace: strings.TrimPrefix(f[2], "-"), Name: f[3]})
			}
		} else {
			break
		}
	}
	return "spec.suspend: " + suspend + "; crossplane.io/paused: " + paused + replicas, managers, true
}

// confirmArgs builds the JSON args for a confirmatory tool: namespace-scoped, but
// deliberately NOT scoped to the workload object.
//
// A recalled incident's ROOT CAUSE frequently lives on a SIBLING resource in the same
// namespace — a Crossplane AccessKey, a dependency, an upstream — not on the alerting
// pod itself. Scoping kube_events to the pod (its old behaviour) captured the SYMPTOM
// ("pod failing, secret key missing") but HID the cause (the AccessKey's
// "LimitExceeded: AccessKeysPerUser: 2" Warning lives on a different object). The verify
// pass, judging the recalled cause only on the gathered evidence, then couldn't confirm
// it end-to-end and systematically DOWNGRADED a correct recall. kube_events is
// Warning-only + namespace-wide by default ("causes that live nearby"), which is exactly
// the causal context verify needs to keep a right recall's confidence intact.
func confirmArgs(w providers.Workload) string {
	b, _ := json.Marshal(map[string]string{"namespace": w.Namespace})
	return string(b)
}

// capRecallConfidence lowers the investigation's overall and per-hypothesis
// confidence to at most ceiling (it never raises any value).
func capRecallConfidence(inv providers.Investigation, ceiling float64) providers.Investigation {
	if inv.Confidence > ceiling {
		inv.Confidence = ceiling
	}
	for i := range inv.RootCauses {
		if inv.RootCauses[i].Confidence > ceiling {
			inv.RootCauses[i].Confidence = ceiling
		}
	}
	return inv
}
