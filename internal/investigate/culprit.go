// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// CulpritChecker looks for signs that an entry's blamed resource is failing now.
type CulpritChecker interface {
	// Signs returns what shows ref failing, or nothing. ref is "namespace/name", which
	// may follow a kind: "kind.group://namespace/name".
	Signs(ctx context.Context, ref string) ([]string, error)
}

// culpritWindow is how far back a sign may be: Kubernetes keeps events for about
// an hour, so a longer window would claim more than it can read.
const culpritWindow = time.Hour

// notAFaultReasons are Warning reasons that never show an object failing, so they
// are not signs. A policy engine's PolicyViolation says how a workload is written and
// is re-emitted on every scan, which would make the check always true. A policy that
// does block something is reported by the controller under its own reason
// (FailedCreate, for one).
var notAFaultReasons = map[string]bool{"PolicyViolation": true}

// KubeCulprit reads Warning events and unhealthy pods of the blamed resource.
type KubeCulprit struct {
	Kube   providers.KubeReader
	Window time.Duration // 0 means 60 minutes
}

var _ CulpritChecker = KubeCulprit{}

// Signs returns the unhealthy pods, then the recent Warning events, of the objects
// named after ref, pods counting as their controller. A kind in ref is not compared:
// what fails is often an object that the named one manages, under the same name. A ref
// without a namespace and a name (a bare namespace, an ARN) has no signs.
func (k KubeCulprit) Signs(ctx context.Context, ref string) ([]string, error) {
	ns, name, _ := strings.Cut(plainRef(ref), "/")
	if ns == "" || name == "" || strings.ContainsAny(ns, ":") || strings.ContainsAny(name, "/:") {
		return nil, nil
	}
	if k.Kube == nil {
		return nil, errors.New("culprit check: no cluster reader")
	}
	name = providers.NormalizeWorkloadName(name)
	window := k.Window
	if window <= 0 || window > culpritWindow {
		window = culpritWindow
	}
	cutoff := time.Now().Add(-window)

	pods, err := k.Kube.PodStatuses(ctx, ns, "")
	if err != nil {
		return nil, fmt.Errorf("culprit check: pods of %s: %w", ref, err)
	}
	var signs []string
	for _, p := range pods {
		// A Succeeded pod is never ready, and a Failed one (evicted, say) stays listed
		// long after it stopped meaning anything.
		if p.Healthy || p.Phase == "Succeeded" || (p.Phase == "Failed" && p.CreatedAt.Before(cutoff)) ||
			!namedAfter("Pod", p.Name, name) {
			continue
		}
		signs = append(signs, strings.TrimSpace(fmt.Sprintf("unhealthy pod %s: %s, ready %s %s",
			p.Name, p.Phase, p.Ready, strings.Join(p.Reasons, "; "))))
	}

	var events []providers.KubeEvent
	if w, ok := k.Kube.(providers.EventWindower); ok {
		events, err = w.EventsSince(ctx, ns, "", true, int((window+time.Minute-1)/time.Minute))
	} else {
		events, err = k.Kube.Events(ctx, ns, "", true)
	}
	// Events read only in part can still show a fault, but never that there is none.
	var capped error
	if errors.Is(err, providers.ErrEventsCapped) {
		capped, err = fmt.Errorf("culprit check: events of %s: %w", ref, err), nil
	}
	if err != nil {
		return nil, fmt.Errorf("culprit check: events of %s: %w", ref, err)
	}
	for _, e := range events {
		kind, object, _ := strings.Cut(e.Object, "/")
		// An undated event cannot be shown to be recent.
		if notAFaultReasons[e.Reason] || e.LastSeen.Before(cutoff) || !namedAfter(kind, object, name) {
			continue
		}
		signs = append(signs, fmt.Sprintf("%s %s: %s: %s (count %d, last seen %s)",
			e.Type, e.Object, e.Reason, e.Message, e.Count, e.LastSeen.UTC().Format(time.RFC3339)))
	}
	if len(signs) == 0 {
		return nil, capped
	}
	return signs, nil
}

// namedAfter reports whether an object belongs to the controller called name. A pod
// without a hash suffix may also be a StatefulSet replica, <name>-<ordinal>.
func namedAfter(kind, object, name string) bool {
	family := providers.NormalizeWorkloadName(object)
	return family == name ||
		(kind == "Pod" && family == object && providers.NormalizePodName(object) == name)
}

// Bounds on what a culprit check may add to the evidence: enough to judge by, and
// small enough to leave the verify transcript room for the confirm results.
const (
	culpritMaxSigns     = 10
	culpritMaxSignBytes = 400
	culpritMaxBytes     = 2000
)

// culpritSigns asks the checker about ref. Event text is untrusted, so every sign is
// redacted, flattened to one line and truncated here, whatever checker produced it.
// "" means no sign, which includes there being no checker.
func (li *LoopInvestigator) culpritSigns(ctx context.Context, culprit CulpritChecker, ref string) (string, error) {
	if culprit == nil {
		return "", nil
	}
	signs, err := culprit.Signs(ctx, ref)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, s := range signs {
		// Redact first: a cut could leave half a secret that no pattern matches.
		s = strings.Join(strings.Fields(redact.Secrets(s)), " ")
		if s == "" {
			continue
		}
		s, _ = truncateOutput(s, culpritMaxSignBytes)
		if lines = append(lines, s); len(lines) == culpritMaxSigns {
			break
		}
	}
	out, _ := truncateOutput(strings.Join(lines, "\n"), culpritMaxBytes)
	out, _ = truncateOutput(out, li.MaxToolOutputBytes)
	return out, nil
}

// addCulpritSigns records what the check found on the blamed resource: as evidence on
// the card, and as a tool result the verify pass can check the finding against. It
// comes last in the transcript, which keeps the latest results when it is cut.
func addCulpritSigns(inv providers.Investigation, transcript []providers.Message, ref, signs string) (providers.Investigation, []providers.Message) {
	const name, id = "culprit_check", "recall-culprit-check"
	if len(inv.RootCauses) > 0 {
		inv.RootCauses[0].Evidence = append(inv.RootCauses[0].Evidence,
			fmt.Sprintf("current state — %s of %s, the resource the entry blames:\n%s", name, ref, signs))
	}
	args := fmt.Sprintf(`{"resource":%q}`, ref)
	return inv, append(slices.Clip(transcript),
		providers.Message{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: id, Name: name, Args: args}}},
		providers.Message{Role: "tool", ToolCallID: id, Content: signs})
}

// blamedFirst orders the candidates so that, among matches of equal strength, those
// blaming the alerting resource precede those whose cause only affects it. Order is
// otherwise kept, and each strength keeps the positions it held.
func blamedFirst(w providers.Workload, hits []catalog.ScoredEntry, requireWorkload bool) []catalog.ScoredEntry {
	out := slices.Clone(hits)
	for _, strength := range []matchStrength{matchScopeless, matchNamespace, matchExact} {
		var at []int
		var blamed, affected []catalog.ScoredEntry
		for i, h := range hits {
			a := entryAgreement(w, h.Entry, requireWorkload)
			switch {
			case a.strength != strength:
				continue
			case a.culprit:
				blamed = append(blamed, h)
			default:
				affected = append(affected, h)
			}
			at = append(at, i)
		}
		for i, h := range append(blamed, affected...) {
			out[at[i]] = h
		}
	}
	return out
}
