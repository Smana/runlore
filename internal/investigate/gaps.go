// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// Gap is something an investigation tried to read and could not.
type Gap struct {
	Tool string // the tool that hit it
	What string // what was being read, e.g. "Flux status of apps/web"
	Why  string // e.g. "access denied", "timed out after 60s", "list cut at 50"
}

// maxGapRunes bounds each half of a gap: both can quote model arguments or a
// backend's whole error page.
const maxGapRunes = 160

// gapRecorder collects one investigation's gaps, keyed by the tool call that hit
// them, so a later complete run of that call can withdraw them. Context-scoped and
// concurrency-safe, like observedResources.
type gapRecorder struct {
	mu              sync.Mutex
	gaps            map[gapEntry]struct{}
	read            map[string]bool // calls that have read everything at least once
	collectorLogsNS map[string]bool // lowercased/trimmed namespaces covered by collector-side logs
}

type gapEntry struct {
	call           string // "" for a gap recorded outside a tool call
	gap            Gap
	podLogDeniedNS string // non-empty only for pod_logs RBAC/allowlist refusals
}

// gapCall is one tool call being run.
type gapCall struct {
	rec        *gapRecorder
	key        string
	subject    string
	mu         sync.Mutex
	incomplete bool
}

type (
	gapRecorderKey struct{}
	gapCallKey     struct{}
)

// WithGaps arms ctx to collect the gaps of one investigation.
func WithGaps(ctx context.Context) context.Context {
	return context.WithValue(ctx, gapRecorderKey{}, &gapRecorder{
		gaps:            map[gapEntry]struct{}{},
		read:            map[string]bool{},
		collectorLogsNS: map[string]bool{},
	})
}

func normalizeNamespace(ns string) string {
	return strings.ToLower(strings.TrimSpace(ns))
}

// recordCollectorLogsOK records that collector-side logs (query_logs /
// logs_error_summary) returned actual log hits for the given namespace(s).
// A no-op when ctx is not armed.
func recordCollectorLogsOK(ctx context.Context, namespaces ...string) {
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.collectorLogsNS == nil {
		r.collectorLogsNS = map[string]bool{}
	}
	for _, ns := range namespaces {
		if norm := normalizeNamespace(ns); norm != "" {
			r.collectorLogsNS[norm] = true
		}
	}
}

// collectorLogsCovered reports whether collector-side logs have already returned
// hits for ns in this investigation.
func collectorLogsCovered(ctx context.Context, ns string) bool {
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	norm := normalizeNamespace(ns)
	if r == nil || norm == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.collectorLogsNS[norm]
}

// recordGap notes that what could not be read completely. A no-op when ctx is not armed.
func recordGap(ctx context.Context, tool, what, why string) {
	recordGapWithDeniedNS(ctx, tool, what, "", why)
}

// recordPodLogDeniedGap records a pod_logs RBAC or allowlist refusal for ns.
// Unlike ordinary gaps, gapsFrom suppresses it when collector-side logs have
// returned hits for the same namespace, regardless of tool call order.
func recordPodLogDeniedGap(ctx context.Context, tool, target, ns, reason string) {
	recordGapWithDeniedNS(ctx, tool, target, normalizeNamespace(ns), reason)
}

func recordGapWithDeniedNS(ctx context.Context, tool, what, podLogDeniedNS, why string) {
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	if r == nil {
		return
	}
	var key string
	if c := gapCallFrom(ctx); c != nil {
		c.skip()
		key = c.key
	}
	e := gapEntry{
		call:           key,
		gap:            Gap{Tool: tool, What: gapText(what), Why: gapText(why)},
		podLogDeniedNS: podLogDeniedNS,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gaps[e] = struct{}{}
}

// gapsFrom returns the distinct gaps recorded so far, in a stable order.
func gapsFrom(ctx context.Context) []Gap {
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := slices.SortedFunc(maps.Keys(r.gaps), func(a, b gapEntry) int {
		return cmp.Or(cmp.Compare(a.gap.What, b.gap.What), cmp.Compare(a.gap.Why, b.gap.Why),
			cmp.Compare(a.gap.Tool, b.gap.Tool), cmp.Compare(a.podLogDeniedNS, b.podLogDeniedNS))
	})
	var out []Gap
	for _, e := range entries {
		if r.read[e.call] {
			continue
		}
		if e.podLogDeniedNS != "" && r.collectorLogsNS[e.podLogDeniedNS] {
			continue
		}
		// Two tools that could not read the same thing for the same reason render as
		// the same line, so they are one gap.
		if n := len(out); n > 0 && out[n-1].What == e.gap.What && out[n-1].Why == e.gap.Why {
			continue
		}
		out = append(out, e.gap)
	}
	return out
}

var (
	podLogRefRE          = regexp.MustCompile(`(?i)\b(?:pod_logs|pods/logs?|pod\s+logs?)\b`)
	podLogRBACRefusalRE  = regexp.MustCompile(`(?i)\b(?:rbac|forbidden|403|access\s+denied|permission\s+denied|denied|not\s+permitted|not\s+allowed|disallowed|unauthorized|allowlist|pod_log_namespaces|controllerlognamespaces|deliberate\s+boundary|not\s+readable|cannot\s+get\s+resource|refused)\b`)
	podLogNonRBACErrorRE = regexp.MustCompile(`(?i)\b(?:500|502|503|504|internal\s+server\s+error|bad\s+gateway|service\s+unavailable|timed?\s*out|timeout|deadline|unreachable|connection\s+refused|connection\s+reset|dial\s+tcp|eof|no\s+route|kubelet|truncat\w*|output\s+cut|older\s+messages\s+left\s+out|only\s+the\s+newest|fan-?out)\b`)
	podLogOtherSignalRE  = regexp.MustCompile(`(?i)\b(?:query_metrics|query_metrics_range|discover_metrics|metrics?|network_drops|what_changed|source_diff|cloud_what_changed|controller_logs|alert_rule|resource_spec|resource_list|gitops_resource_status|gitops_tree)\b`)

	nsAfterKeywordRE  = regexp.MustCompile(`(?i)\b(?:namespace|ns)\s*(?:[:=]\s*|\s+)["'` + "`" + `]?([a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?)["'` + "`" + `]?`)
	nsBeforeKeywordRE = regexp.MustCompile(`(?i)["'` + "`" + `]?([a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?)["'` + "`" + `]?\s+namespace\b`)
	nsSlashRefRE      = regexp.MustCompile(`(?i)(?:^|[\s("'` + "`" + `])([a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?)/([a-z0-9][-a-z0-9.]*)`)
	nsAfterPrepRE     = regexp.MustCompile(`(?i)\b(?:for|in|of)\s+["'` + "`" + `]?([a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?)["'` + "`" + `]?(?:\s*[:;,.)]|\s+(?:is|was|are|not|rbac|forbidden|denied|403|access|pods/log|pod_logs|namespace))`)
	nsBeforeRefusalRE = regexp.MustCompile(`(?i)(?:^|[:(,\s])["'` + "`" + `]?([a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?)["'` + "`" + `]?\s+(?:is\s+)?(?:not\s+permitted|not\s+allowed)\b`)
)

var nsExtractStopwords = map[string]bool{
	"a": true, "access": true, "all": true, "allowed": true, "allowlist": true,
	"an": true, "and": true, "another": true, "any": true, "are": true, "as": true,
	"by": true, "cluster": true, "configured": true, "container": true, "containers": true,
	"controller": true, "controller-log": true, "current": true, "deliberate": true,
	"denied": true, "different": true, "each": true, "evidence": true, "for": true,
	"forbidden": true, "from": true, "given": true, "http": true, "https": true,
	"in": true, "incident": true, "is": true, "it": true, "its": true, "k8s": true,
	"kubernetes": true, "level": true, "log": true, "logs": true, "my": true,
	"namespace": true, "namespaces": true, "not": true, "ns": true, "of": true,
	"on": true, "only": true, "or": true, "other": true, "our": true, "own": true,
	"particular": true, "per": true, "permission": true, "pod": true, "pod-log": true,
	"pods": true, "policy": true, "rbac": true, "refused": true, "requested": true,
	"restriction": true, "same": true, "scope": true, "single": true, "some": true,
	"specific": true, "target": true, "that": true, "the": true, "their": true,
	"this": true, "to": true, "was": true, "were": true, "which": true, "with": true,
	"workload": true, "wrong": true,
}

// dropCoveredPodLogDataGaps conservatively removes LLM-emitted data_gaps entries
// that report a pod_logs RBAC or allowlist refusal for a namespace already covered
// by collector-side logs (query_logs / logs_error_summary). Non-RBAC pod_logs
// failures, other tools, metrics, and uncovered namespaces are always preserved.
func dropCoveredPodLogDataGaps(ctx context.Context, gaps []string) []string {
	if len(gaps) == 0 {
		return gaps
	}
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	if r == nil {
		return gaps
	}
	r.mu.Lock()
	if len(r.collectorLogsNS) == 0 {
		r.mu.Unlock()
		return gaps
	}
	covered := maps.Clone(r.collectorLogsNS)
	uncoveredDenied := map[string]bool{}
	for e := range r.gaps {
		if r.read[e.call] {
			continue
		}
		if e.podLogDeniedNS != "" && !r.collectorLogsNS[e.podLogDeniedNS] {
			uncoveredDenied[e.podLogDeniedNS] = true
		}
	}
	r.mu.Unlock()

	var incidentNS string
	if nss, limited := logs.Allowed(ctx, []string{}); limited && len(nss) == 1 {
		incidentNS = normalizeNamespace(nss[0])
	}

	var out []string
	for _, g := range gaps {
		if isCoveredPodLogRBACGap(g, covered, uncoveredDenied, incidentNS) {
			continue
		}
		out = append(out, g)
	}
	return out
}

func isCoveredPodLogRBACGap(g string, covered, uncoveredDenied map[string]bool, incidentNS string) bool {
	if !podLogRefRE.MatchString(g) || !podLogRBACRefusalRE.MatchString(g) {
		return false
	}
	if podLogNonRBACErrorRE.MatchString(g) || podLogOtherSignalRE.MatchString(g) {
		return false
	}
	refs := extractGapNamespaces(g, covered, uncoveredDenied)
	if len(refs) > 0 {
		for ns := range refs {
			if !covered[ns] {
				return false
			}
		}
		return true
	}
	// No namespace was named in the text: only fall back to the incident namespace
	// when there is no uncovered pod_logs denial that this generic line could mean.
	if len(uncoveredDenied) > 0 {
		return false
	}
	return incidentNS != "" && covered[incidentNS]
}

func extractGapNamespaces(g string, covered, uncoveredDenied map[string]bool) map[string]bool {
	refs := map[string]bool{}
	add := func(raw string) {
		ns := normalizeNamespace(raw)
		if ns == "" || nsExtractStopwords[ns] || isAllDigits(ns) {
			return
		}
		refs[ns] = true
	}
	for _, re := range []*regexp.Regexp{nsAfterKeywordRE, nsBeforeKeywordRE, nsAfterPrepRE, nsBeforeRefusalRE} {
		for _, m := range re.FindAllStringSubmatch(g, -1) {
			add(m[1])
		}
	}
	for _, m := range nsSlashRefRE.FindAllStringSubmatch(g, -1) {
		prefix := normalizeNamespace(m[1])
		if prefix == "api" || nsExtractStopwords[prefix] || isAllDigits(prefix) {
			continue
		}
		refs[prefix] = true
	}
	lower := strings.ToLower(g)
	for ns := range uncoveredDenied {
		if containsNamespaceToken(lower, ns) {
			refs[ns] = true
		}
	}
	for ns := range covered {
		if containsNamespaceToken(lower, ns) {
			refs[ns] = true
		}
	}
	return refs
}

func containsNamespaceToken(lower, ns string) bool {
	if ns == "" {
		return false
	}
	for start := 0; start < len(lower); {
		idx := strings.Index(lower[start:], ns)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(ns)
		leftOK := pos == 0 || !isNSByte(lower[pos-1])
		rightOK := end == len(lower) || !isNSByte(lower[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func isNSByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// renderGaps is the form a gap takes on a finding (Investigation.Unchecked).
func renderGaps(gaps []Gap) []string {
	var out []string
	for _, g := range gaps {
		out = append(out, fmt.Sprintf("%s (%s)", g.What, g.Why))
	}
	return out
}

// startGapCall scopes ctx to one tool call, so that what the tool records is tied
// to it. The returned call is nil, and every method on it a no-op, when ctx is not
// armed. Call done once the call's output is final.
func startGapCall(ctx context.Context, tc providers.ToolCall) (context.Context, *gapCall) {
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	if r == nil {
		return ctx, nil
	}
	args, subject := gapArgs(tc.Args)
	c := &gapCall{rec: r, key: tc.Name + " " + args,
		subject: strings.TrimSpace(tc.Name + " " + subject)}
	return context.WithValue(ctx, gapCallKey{}, c), c
}

func gapCallFrom(ctx context.Context) *gapCall {
	c, _ := ctx.Value(gapCallKey{}).(*gapCall)
	return c
}

// what names what the call was reading, for a gap the loop records itself.
func (c *gapCall) what() string {
	if c == nil {
		return ""
	}
	return c.subject
}

// skip marks the call as not a complete read, without naming a gap.
func (c *gapCall) skip() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.incomplete = true
}

// done withdraws the gaps of earlier runs of this call when this one read everything.
func (c *gapCall) done() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.incomplete {
		return
	}
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	c.rec.read[c.key] = true
}

// gapArgs returns a call's arguments twice: canonical, to tell two calls apart
// whatever their key order, and readable, to name what was being read.
func gapArgs(args string) (canonical, readable string) {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return args, ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return args, ""
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v, ok := m[k].(string)
		if !ok {
			raw, err := json.Marshal(m[k])
			if err != nil {
				continue
			}
			v = string(raw)
		}
		// Redact pair by pair: the key name is what marks a value as sensitive.
		parts = append(parts, redact.Secrets(k+"="+v))
	}
	return string(b), strings.Join(parts, ", ")
}

// gapText makes untrusted text one bounded, secret-free line. Redaction runs first,
// so a cut can never leave half a secret that no rule recognises.
func gapText(s string) string {
	s, _, _ = redact.SecretsWithin(s, 64*maxGapRunes)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxGapRunes {
		s = s[:runeAlignedCut(s, maxGapRunes)] + "…"
	}
	return s
}

// badArgumentsRE matches how the tools, and the metrics and logs backends (400 and 422),
// refuse arguments the model got wrong: nothing was read because nothing valid was asked,
// so it says nothing about what could not be read.
var badArgumentsRE = regexp.MustCompile(`^(parse args: |provide |invalid (LogsQL|LogQL|Elasticsearch query_string): |[a-z_]+ is required$|(metrics|logs) status (400|422): )`)

func badArguments(args string, err error) bool {
	return (args != "" && !json.Valid([]byte(args))) || badArgumentsRE.MatchString(err.Error())
}

// timeoutReason says how long a timed-out call was given.
func timeoutReason(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("timed out after %ds", d/time.Second)
	}
	return "timed out after " + d.String()
}
