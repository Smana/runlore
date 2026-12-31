// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Smana/runlore/internal/providers"
)

// clamp01 reads a model-emitted confidence. Anything outside [0,1] is invalid and
// reads as 0, "none given": 85 meant as a percentage must never become certainty. A
// NaN score must never pass the auto-action gate, where NaN < threshold is always
// false, nor poison the max() that recomputes overall confidence after the verify
// pass.
func clamp01(x float64) float64 {
	switch {
	case math.IsNaN(x):
		return 0
	case x < 0, x > 1:
		return 0
	default:
		return x
	}
}

// Tool is a model-callable capability used during an investigation.
type Tool interface {
	Name() string
	Description() string
	Schema() string // JSON Schema for the arguments
	Call(ctx context.Context, args string) (string, error)
}

// incidentScoped is implemented by tools that must be bound to the incident's own
// namespace before use (currently pod_logs when AllowedNamespaces is nil, and
// source_diff for its per-investigation budget). The loop calls this per
// investigation when assembling tools, since a single LoopInvestigator instance
// serves many requests. A tool not implementing this interface is used unchanged.
type incidentScoped interface {
	withIncidentNamespace(ns string) Tool
}

// scopeTools binds any incident-scoped tools to this investigation's namespace,
// omits tools disabled for this configuration (e.g. pod_logs with an explicit
// empty allowlist), and returns a fresh slice so the shared li.Tools is never
// mutated. Non-scoped tools pass through unchanged.
func scopeTools(tools []Tool, incidentNamespace string) []Tool {
	scoped := make([]Tool, 0, len(tools))
	for _, t := range tools {
		if p, ok := t.(PodLogsTool); ok && p.disabled() {
			continue
		}
		if s, ok := t.(incidentScoped); ok {
			scoped = append(scoped, s.withIncidentNamespace(incidentNamespace))
			continue
		}
		scoped = append(scoped, t)
	}
	return scoped
}

// submitFindingsName is the reserved tool the model calls to finish, supplying
// the structured investigation result.
const submitFindingsName = "submit_findings"

// submitFindingsSpec advertises the structured-output tool to the model.
//
// KEEP THE NIGHTLY A MEASUREMENT, NOT A MIRROR. No description here may name a fault the
// replay corpus scores, nor enumerate the CATEGORIES it greps for: "the tag", or "the
// resource the cause sits on rather than the one that failed", is that rubric restated,
// and a pass-rate that rises from it measures the prompt. The certificate example below
// is outside the corpus; the summary rule is NOT, which is the known debt — hold out an
// untuned case before reading a pass-rate as truth.
func submitFindingsSpec() providers.ToolSpec {
	return providers.ToolSpec{
		Name:        submitFindingsName,
		Description: "Submit the final investigation: ranked root causes with evidence, plus anything unresolved.",
		Schema: `{"type":"object","properties":{
"title":{"type":"string"},
"confidence":{"type":"number"},
"affected_resource":{"type":"object","description":"the workload the fault was FOUND on - the same object your top root cause blames, which is often deeper than the one that alerted. Do NOT put the alerting workload here: it is already recorded separately, and this field becomes a learned entry resource and the key recall matches on, where a wrong value fails silently forever","properties":{"kind":{"type":"string"},"name":{"type":"string"},"namespace":{"type":"string"}}},
"root_causes":{"type":"array","description":"ranked, most likely first. One entry per distinct cause; do not split one cause across entries","items":{"type":"object","properties":{
"summary":{"type":"string","description":"the cause in one or two sentences. Name the SPECIFIC resource the cause sits on - as it appears in the cluster, the string you would pass to kubectl, never a generic noun like 'the service' or 'the deployment' - and the identifier it turns on: the tag, revision, chart version, config key or field. The resource that FAILED is often not the one the cause sits on; name the latter. A mechanism on its own is unactionable: 'a certificate problem broke the ingress' leaves the on-call searching, while 'the tls-frontend Secret certificate expired on 2026-05-02, so TLS handshakes are rejected' names what to fix. State them HERE, in the cause itself, even when the same identifiers also appear in your evidence"},
"confidence":{"type":"number","description":"how strongly the evidence below supports THIS root cause, 0-1. It measures support for the cause you STATED, not how sure you are of the narrative around it. Required: an omitted confidence is delivered as 0%, which reads to the on-call as 'no confidence' and buries a sound finding under a red badge"},
"change_ref":{"type":"string"},
"evidence":{"type":"array","minItems":1,"items":{"type":"string"},"description":"REQUIRED, at least one: the specific tool results that support this cause - name the tool and quote the value, error or log line it returned. This is what lets a human check the cause and what the verify pass traces. A cause asserted with no evidence is delivered as a bare paragraph under a confidence badge nothing backs"},
"category":{"type":"string","enum":["rule_defect","config_defect","change","resource","transient","other"],"description":"kind of cause. rule_defect/config_defect: an alerting/recording rule or other config held in Git is wrong (e.g. a typo making an alert always fire) - verdict must be action_suggested, suggested_action naming the file/rule and the fix"},
"suggested_action":{"type":"string","description":"what the human should DO about this cause. Required whenever the verdict is action_suggested or action_required, unless a top-level actions entry already covers it - a card whose verdict promises an action and then offers none is worse than one that admits it is inconclusive"}},
"required":["summary","confidence","evidence"]}},
"unresolved":{"type":"array","items":{"type":"string"},"description":"genuine open questions only a human can answer - put tool or data limitations in data_gaps instead"},
"verdict":{"type":"string","enum":["no_action","action_suggested","action_required","inconclusive"],"description":"actionability for the on-call: no_action (benign/self-healed/synthetic, nothing to fix; NOT a false positive caused by a rule/config defect in Git), action_suggested (a human should follow the next steps), action_required (live impact needing prompt action), inconclusive (you genuinely could not determine the cause, and data_gaps/unresolved say what blocked you). A recurrence of a fault you DID identify is NOT inconclusive - naming a known cause again is still a conclusion, so restate it with the actionability verdict it deserves. The converse also holds: if you could not name the failing resource or the cause THIS time, the verdict is inconclusive however sure you are of everything around it - do not report a high-confidence action_suggested whose actual finding is that you could not identify what failed"},
"ruled_out":{"type":"array","items":{"type":"string"},"description":"hypotheses you considered and REJECTED, one line each naming the disproving evidence"},
"data_gaps":{"type":"array","items":{"type":"string"},"description":"signals you could not obtain (tool errors, RBAC denials, truncated output) - data limitations, NOT questions for a human. Name the tool and ACTUAL error. Omit pod_logs RBAC/allowlist refusals if query_logs or logs_error_summary succeeded for that namespace (brief note in evidence/reasoning at most). Do NOT speculate: on empty metrics call discover_metrics; on empty logs call discover_log_fields; on refusal state the refusal, don't guess why. Empty results do not prove absence."},
"actions":{"type":"array","description":"proposed remediations; prefer reversible, low-blast-radius","items":{"type":"object","properties":{
"description":{"type":"string"},"op":{"type":"string","enum":` + opEnumJSON() + `,"description":"executable op; omit for suggestion"},
"change_ref":{"type":"string"},
"cause":{"type":"integer","description":"0-based root_causes index"},
"blast_radius":{"type":"integer"},
"target":{"type":"object","properties":{"kind":{"type":"string"},"name":{"type":"string"},"namespace":{"type":"string"}}}},
"required":["description"]}}},"required":["root_causes","verdict"]}`,
	}
}

// opEnumJSON renders the executable-op enum for the schema from the canonical
// registry (providers.Ops, sorted), so the model-facing schema can't drift from
// what the gate and executor actually accept. A "suggestion only" action is
// expressed by omitting op (it is not a required field) — never by an empty enum
// value: Gemini's generateContent rejects empty enum members with HTTP 400.
func opEnumJSON() string {
	ops := make([]string, 0, len(providers.Ops))
	for op := range providers.Ops {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	b, _ := json.Marshal(ops)
	return string(b)
}

// findings is the JSON shape of submit_findings arguments.
type findings struct {
	Title            string  `json:"title"`
	Confidence       float64 `json:"confidence"`
	AffectedResource struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"affected_resource"`
	RootCauses []struct {
		Summary         string   `json:"summary"`
		Confidence      float64  `json:"confidence"`
		ChangeRef       string   `json:"change_ref"`
		Evidence        []string `json:"evidence"`
		SuggestedAction string   `json:"suggested_action"`
		Category        string   `json:"category"`
	} `json:"root_causes"`
	Unresolved []string `json:"unresolved"`
	Verdict    string   `json:"verdict"`
	RuledOut   []string `json:"ruled_out"`
	DataGaps   []string `json:"data_gaps"`
	Actions    []struct {
		Description string `json:"description"`
		Op          string `json:"op"`
		ChangeRef   string `json:"change_ref"`
		// Raw, so that a cause number of the wrong type cannot lose the findings.
		Cause       json.RawMessage `json:"cause"`
		BlastRadius int             `json:"blast_radius"`
		Target      struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"target"`
	} `json:"actions"`
}

// unwrapToolArgs makes the tool-call arguments tolerant of two malformations some
// OpenAI-compatible backends emit instead of a bare JSON object:
//   - a ```json … ``` code fence wrapping the object, and
//   - a double-encoded payload (the object serialized into a JSON *string*).
//
// It is a best-effort normalizer applied only as a fallback after a direct parse
// fails, so a well-formed object is never touched. A single string-unwrap level is
// enough for the observed double-encoding; anything still invalid is returned for
// the caller to surface as a parse error.
func unwrapToolArgs(args string) string {
	s := strings.TrimSpace(args)
	// Strip a leading ```json (or ```) fence and its trailing ```.
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```")
		s = strings.TrimPrefix(s, "json")
		s = strings.TrimPrefix(s, "JSON")
		s = strings.TrimSpace(s)
		s = strings.TrimSuffix(s, "```")
		s = strings.TrimSpace(s)
	}
	// Unwrap one level of double-encoding: a JSON string whose contents are the
	// real object (e.g. "\"{\\\"root_causes\\\":[…]}\"").
	if strings.HasPrefix(s, `"`) {
		var inner string
		if err := json.Unmarshal([]byte(s), &inner); err == nil {
			return strings.TrimSpace(inner)
		}
	}
	return s
}

// parseFindings turns submit_findings arguments into a providers.Investigation. It
// parses them verbatim first, and only if that fails retries against a normalized
// payload (fence-stripped / one level un-double-encoded).
//
// An object with none of the keys that carry a conclusion is an error: a weak model
// sometimes calls submit_findings with another tool's arguments, and delivering that
// would end the investigation with nothing in it. A thin answer is still an answer.
func parseFindings(args string) (providers.Investigation, error) {
	var f findings
	if err := json.Unmarshal([]byte(args), &f); err != nil {
		cleaned := unwrapToolArgs(args)
		if cleaned == args || json.Unmarshal([]byte(cleaned), &f) != nil {
			return providers.Investigation{}, fmt.Errorf("parse findings: %w", err)
		}
		args = cleaned
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal([]byte(args), &keys) // it parsed above; null leaves no keys
	for _, k := range []string{"root_causes", "verdict", "unresolved", "data_gaps", "ruled_out"} {
		if _, ok := keys[k]; ok {
			return buildInvestigation(f), nil
		}
	}
	return providers.Investigation{}, errors.New("these are not findings: give root_causes with their evidence, " +
		"or a verdict with what is unresolved or could not be read")
}

// unaccountedInconclusive reports whether a submitted finding claims it could not
// determine the cause while giving no account of what blocked it: no root cause, no
// question for a human, no data gap. That payload contradicts itself — an honest
// "I could not determine" always has something in one of those three channels — and
// it is what the model produced when it reached for `inconclusive` to mean "this is
// already known" (#471): a Slack card with no Why, no evidence and no next steps,
// and nothing for the verify pass to check. Cheap and pure, so the loop can say so
// at the source, where the payload is still attributable to the call that made it.
//
// The predicate itself lives on providers.Investigation, because the CARD acts on
// the same shape now (an inconclusive verdict that explains nothing says so in the
// notification instead of shipping blank) and a second copy here is how the writer's
// idea of "unaccounted" and the reader's drift apart. This name stays because it is
// the loop's own vocabulary, and its call site reads as a sentence.
//
// Deliberately NOT an error: the finding is still delivered. Rejecting it would
// spend another model call to re-ask a question the model just answered badly, and a
// thin answer beats no answer for the human reading the card.
func unaccountedInconclusive(inv providers.Investigation) bool {
	return inv.UnaccountedInconclusive()
}

// unevidencedConclusion reports whether a finding reaches a conclusive verdict while
// its leading root cause cites no evidence at all.
//
// Live on 2026-08-22: "High confidence · 85%" over a Why paragraph with not one
// bullet beneath it. The prose may well have been right, but nothing on the card let
// a human check it and nothing let the verify pass trace it — the confidence badge
// was backed by the model's say-so alone. `inconclusive` is exempt: having nothing
// to show is what that verdict is for. So is an empty root-cause list, which is
// unaccountedInconclusive's business.
func unevidencedConclusion(inv providers.Investigation) bool {
	// Conclusive() rather than "!= inconclusive": an omitted or unparseable verdict
	// leaves inv.Verdict empty, which renders no badge at all, so there is no claim
	// to hold to account. Testing it the other way warned about a badge never drawn.
	if !inv.Verdict.Conclusive() || len(inv.RootCauses) == 0 {
		return false
	}
	// Non-blank, because the schema's minItems:1 counts an empty string. Requiring a
	// present-but-empty array to silence the warning would make the cheapest possible
	// non-answer the way to pass, and the card then renders a bare bullet.
	for _, e := range inv.RootCauses[0].Evidence {
		if strings.TrimSpace(e) != "" {
			return false
		}
	}
	return true
}

// transientCause reports whether the top cause went away by itself.
func transientCause(causes []providers.Hypothesis) bool {
	return len(causes) > 0 && causes[0].Transient
}

// buildInvestigation maps the parsed findings shape onto a providers.Investigation,
// clamping confidences. Shared by the direct and the tolerant parse paths.
func buildInvestigation(f findings) providers.Investigation {
	inv := providers.Investigation{Title: f.Title, Confidence: clamp01(f.Confidence),
		Unresolved: f.Unresolved, RuledOut: f.RuledOut, DataGaps: f.DataGaps}
	if v := providers.Verdict(f.Verdict); providers.ValidVerdict(v) {
		inv.Verdict = v
	}
	for _, rc := range f.RootCauses {
		inv.RootCauses = append(inv.RootCauses, providers.Hypothesis{
			Summary:         rc.Summary,
			Confidence:      clamp01(rc.Confidence),
			ChangeRef:       rc.ChangeRef,
			Evidence:        rc.Evidence,
			SuggestedAction: rc.SuggestedAction,
			Transient:       strings.EqualFold(strings.TrimSpace(rc.Category), "transient"),
		})
	}
	inv.SelfHealed = transientCause(inv.RootCauses)
	enforceDefectActionable(&inv, f)
	for _, a := range f.Actions {
		inv.Actions = append(inv.Actions, providers.Action{
			Name:        a.Description,
			Description: a.Description,
			Op:          a.Op,
			ChangeRef:   a.ChangeRef,
			Target:      providers.Workload{Kind: a.Target.Kind, Name: a.Target.Name, Namespace: a.Target.Namespace},
			Mutating:    true,
			Cause:       causeIndex(a.Cause, len(f.RootCauses)),
			BlastRadius: a.BlastRadius,
		})
	}
	inv.Resource = providers.Workload{
		Kind:      f.AffectedResource.Kind,
		Name:      f.AffectedResource.Name,
		Namespace: f.AffectedResource.Namespace,
	}
	// The top-level confidence is optional in the schema and some models (e.g.
	// GLM over the OpenAI-compatible path) only fill the per-root-cause field.
	// A missing overall would read as 0% and verify's min(overall, maxRootCause)
	// would pin it there, so fall back to the strongest root cause.
	if inv.Confidence == 0 {
		for _, rc := range inv.RootCauses {
			inv.Confidence = max(inv.Confidence, rc.Confidence)
		}
	}
	return inv
}

// causeIndex reads the model's cause number. It is nil unless it names one of the n causes.
func causeIndex(raw json.RawMessage, n int) *int {
	var v *float64
	if json.Unmarshal(raw, &v) != nil || v == nil || *v < 0 || *v >= float64(n) || *v != math.Trunc(*v) {
		return nil
	}
	i := int(*v)
	return &i
}

// defectCategory reports whether a root-cause category names a fixable defect in a
// rule or config the GitOps source holds.
func defectCategory(c string) bool {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "rule_defect", "config_defect":
		return true
	}
	return false
}

// enforceDefectActionable is the deterministic floor under the verdict: a false
// positive caused by a defect in a rule or config that lives in Git (live case: a
// VMRule selecting deployment="image-galery" so the alert always fired) is
// actionable, because the fix is a PR to that file. Models still call it no_action
// ("false positive, workload healthy"), which makes downstream gates skip it as
// below threshold and no fix is ever proposed. So a no_action verdict whose leading
// cause is a rule_defect/config_defect is raised to action_suggested. inconclusive
// and the stronger verdicts are left alone.
func enforceDefectActionable(inv *providers.Investigation, f findings) {
	if inv.Verdict != providers.VerdictNoAction || len(f.RootCauses) == 0 || !defectCategory(f.RootCauses[0].Category) {
		return
	}
	inv.Verdict = providers.VerdictActionSuggested
	if strings.TrimSpace(inv.RootCauses[0].SuggestedAction) == "" && len(f.Actions) == 0 {
		inv.RootCauses[0].SuggestedAction = "Fix the defect in the rule/config source in Git (PR to the file named in the cause): " + inv.RootCauses[0].Summary
	}
}
