// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// LogFields names the collector's stream fields the renderer and query_logs read.
// It mirrors config.LogFields but lives here so the investigate package keeps its
// no-config-import boundary (the app layer converts). The zero value uses the
// shipped VictoriaLogs/vector convention, so callers that never set it (network_drops,
// pod_logs — sources that bake identity into the message) are unaffected.
type LogFields struct {
	ContainerField string // stream label for the container name; "" ⇒ default
	NamespaceField string // stream label for the namespace; "" ⇒ default
	PodField       string // stream label for the pod name; "" ⇒ default
	LevelField     string // severity field (after the unpack pipe); "" ⇒ default
	UnpackPipe     string // LogsQL pipe promoting JSON body to fields; "" ⇒ default
	Dialect        string // query dialect; "" ⇒ LogsQL (see Dialect*)
}

// Dialect values for LogFields.Dialect — which query language the configured
// logs backend speaks. The zero value is LogsQL so every existing caller and
// fake is untouched; the app layer sets DialectLogQL when the backend is Loki,
// DialectElastic when it is Elasticsearch/OpenSearch (both speak the same
// Lucene query_string dialect — one value covers both).
const (
	DialectLogsQL  = ""             // VictoriaLogs LogsQL (shipped default)
	DialectLogQL   = "logql"        // Grafana Loki LogQL
	DialectElastic = "query_string" // Elasticsearch/OpenSearch Lucene query_string
)

// Shipped log-field defaults, one convention per dialect. These MUST stay
// byte-identical to the strings the code hardcoded before logs.fields was
// configurable — they are the fallback that keeps the maintainer's test cluster
// working when the config is unset. Each MIRRORS the matching branch of
// config.LogFields.ResolvedFor (internal/config/config.go), which is the normal
// fill path; these are the in-package fallback for zero-field callers.
//
// A convention declares only what it defines: Loki's detected_level is structured
// metadata needing no parser stage, and Elasticsearch/OpenSearch have no
// parser-pipe concept at all, so neither sets UnpackPipe — resolved() then leaves
// it exactly as the caller had it.
var (
	// VictoriaLogs + vector kubernetes-metadata layout (the shipped default).
	defaultLogsQLFields = LogFields{
		ContainerField: "kubernetes.container_name",
		NamespaceField: "kubernetes.pod_namespace",
		PodField:       "kubernetes.pod_name",
		LevelField:     "log.level",
		UnpackPipe:     "unpack_json",
	}
	// Loki convention: promtail/alloy stream labels + Loki 3.x detected_level.
	defaultLogQLFields = LogFields{
		ContainerField: "container",
		NamespaceField: "namespace",
		PodField:       "pod",
		LevelField:     "detected_level",
	}
	// ECS (Elastic Common Schema), shared by Elasticsearch and OpenSearch.
	defaultElasticFields = LogFields{
		ContainerField: "kubernetes.container.name",
		NamespaceField: "kubernetes.namespace",
		PodField:       "kubernetes.pod.name",
		LevelField:     "log.level",
	}
)

// resolved fills every unset field from the shipped default for f.Dialect so
// callers can use the result directly. An empty UnpackPipe restores the LogsQL
// default pipe (disabling it is out of scope for v1); the other two dialects
// define no pipe, so it stays as-set there.
func (f LogFields) resolved() LogFields {
	d := defaultLogsQLFields
	switch f.Dialect {
	case DialectLogQL:
		d = defaultLogQLFields
	case DialectElastic:
		d = defaultElasticFields
	}
	f.ContainerField = cmp.Or(f.ContainerField, d.ContainerField)
	f.NamespaceField = cmp.Or(f.NamespaceField, d.NamespaceField)
	f.PodField = cmp.Or(f.PodField, d.PodField)
	f.LevelField = cmp.Or(f.LevelField, d.LevelField)
	f.UnpackPipe = cmp.Or(f.UnpackPipe, d.UnpackPipe)
	return f
}

// queryLang names the dialect (bare) for tool schemas ("raw LogQL"/"raw LogsQL").
func (f LogFields) queryLang() string {
	switch f.Dialect {
	case DialectLogQL:
		return "LogQL"
	case DialectElastic:
		return "Elasticsearch query_string"
	}
	return "LogsQL"
}

// dialectLabel names the dialect with its backend for tool descriptions — the
// description-side counterpart of queryLang(), so both forms derive the dialect
// from one place and no tool description can name the wrong one.
func (f LogFields) dialectLabel() string {
	switch f.Dialect {
	case DialectLogQL:
		return "LogQL (Grafana Loki)"
	case DialectElastic:
		return "Lucene query_string (Elasticsearch/OpenSearch)"
	}
	return "LogsQL (VictoriaLogs)"
}

// rawQueryGuidance is the dialect- and field-aware instruction for a raw `query`
// override, interpolated with the RESOLVED field names so an operator's
// config.logs.fields overrides reach the model verbatim (rather than a hardcoded
// `detected_level`/`namespace` a custom collector may not have). Shared by the
// log tools' descriptions so the guidance and the query builder can't drift.
func (f LogFields) rawQueryGuidance() string {
	c := f.resolved()
	switch f.Dialect {
	case DialectLogQL:
		return fmt.Sprintf("If you write a raw `query`: it MUST start with a stream selector using Loki stream labels, "+
			"e.g. `{%s=\"apps\", %s=\"x\"}`; filter severity with `| %s=\"error\"` (no parser needed) or parse first with `| json` / `| logfmt`. "+
			"Do NOT use VictoriaLogs LogsQL syntax (unpack_json, _msg, field:value filters).",
			c.NamespaceField, c.ContainerField, c.LevelField)
	case DialectElastic:
		return fmt.Sprintf("If you write a raw `query`: it is a Lucene query_string expression, e.g. `%s:\"apps\" AND %s:\"error\"`; "+
			"combine clauses with AND/OR/NOT, quote exact values, and use * for a wildcard. "+
			"Do NOT use VictoriaLogs LogsQL or Grafana LogQL syntax (no `{label=\"value\"}` selectors, no `|` pipes).",
			c.NamespaceField, c.LevelField)
	}
	return fmt.Sprintf("If you write a raw `query`: stream labels use DOT notation (%s, %s), NOT underscores; "+
		"to filter by severity you MUST unpack JSON first, e.g. `{%s=\"x\"} | %s | %s:error`. "+
		"Do NOT use `level=error` — that is Prometheus/Loki syntax and is invalid LogsQL.",
		c.ContainerField, c.NamespaceField, c.ContainerField, c.UnpackPipe, c.LevelField)
}

// logGroup is one distinct log message with its repeat count, the span over which
// it recurred, and the distinct pods it came from — the compact form a crash
// loop's near-identical spam reduces to.
type logGroup struct {
	first     providers.LogLine // representative line (its Message keys the group)
	identity  string            // compact stream identity (e.g. "harbor-core-6f9d…/core"); "" when the source bakes identity into Message
	count     int
	firstTime time.Time       // earliest occurrence (min Time); zero when the source carries no timestamps
	lastTime  time.Time       // latest occurrence (max Time); zero when the source carries no timestamps
	pods      map[string]bool // distinct FULL pod names contributing to this group (empty when none are derivable)
}

// reStreamPodHash truncates a Deployment/ReplicaSet pod name at its hash so distinct
// pods of the same controller read as one family while still being distinguishable:
// "harbor-core-6f9d5c8b7-abcde" → keep through the first 4 hash chars ("harbor-core-6f9d")
// so "…" can be appended. B4 (CORE-704): the model needs pod attribution but not the
// full volatile suffix, which only bloats tokens.
var reStreamPodHash = regexp.MustCompile(`^(.*-[a-f0-9]{4})[a-f0-9]{4,}-[a-z0-9]{5}$`)

// reNumToken matches a run of ASCII digits used as a whole numeric token — the
// volatile part of an otherwise-repeated log line ("took 12ms", "retry 3/5"). It is
// bounded by non-digit boundaries so it never splits an identifier's internal digits
// (a UUID/hash stays intact); only free-standing numbers collapse.
var reNumToken = regexp.MustCompile(`\d+`)

// collapseNums replaces every run of digits with a single "0" so log lines that
// differ only by a numeric value (latency, byte count, retry counter) share ONE
// dedup key — mirroring VictoriaLogs' collapse_nums pipe used by TopMessages, so the
// raw-line renderer and the analytics path group the same events the same way. This
// is only the GROUPING key; the representative line is displayed verbatim.
func collapseNums(msg string) string {
	return reNumToken.ReplaceAllString(msg, "0")
}

// streamIdentity derives a compact pod/container identity from a log line's
// well-known VictoriaLogs stream fields (kubernetes.pod_name, kubernetes.container_name).
// It returns "" when those fields are absent — which is the normal case for the
// two sources that already bake identity INTO the message (pod_logs prefixes
// "<pod>: "; network providers render "src -> dst") — so the renderer never
// double-prefixes. B4 (CORE-704).
func streamIdentity(fields map[string]string, conv LogFields) string {
	pod := fields[conv.PodField]
	if pod == "" {
		return ""
	}
	if m := reStreamPodHash.FindStringSubmatch(pod); m != nil {
		pod = m[1] + "…"
	}
	if c := fields[conv.ContainerField]; c != "" {
		return pod + "/" + c
	}
	return pod
}

// groupLogLines collapses repeated identical messages (not just consecutive ones —
// a crash loop re-emits the same block every restart) into one group each, keeping
// first-occurrence order. This runs BEFORE the row cap, so the cap spends its
// budget on DISTINCT messages instead of 50 copies of the same panic line.
//
// The first→last span is tracked from the MIN and MAX Time explicitly, never from
// slice order: query_logs (VictoriaLogs) returns lines newest-first, so trusting
// order would report the newest occurrence as "first-seen" (B5, CORE-705). Distinct
// pods are counted per group so the same error on N pods reads as "across N pods"
// rather than being silently merged into one count (B4, CORE-704).
func groupLogLines(lines providers.LogResult, conv LogFields) []logGroup {
	byMsg := map[string]int{} // dedup key -> index into groups
	groups := make([]logGroup, 0, len(lines))
	for _, l := range lines {
		id := streamIdentity(l.Fields, conv)
		// Dedup keys on a numeric-token-collapsed form of the message (mirroring the
		// backend's collapse_nums), so "took 12ms" and "took 907ms" — the same event
		// with a volatile value — fold into ONE group instead of spending the row cap
		// on near-duplicates. The first line's ORIGINAL message is still displayed;
		// only the grouping key is collapsed.
		key := collapseNums(l.Message)
		// Distinct-pod counting keys on the FULL pod name, not the compact family
		// identity: three harbor-core pods share one truncated identity but are three
		// distinct pods ("across 3 pods"). Empty when the source carries no pod field.
		pod := l.Fields[conv.PodField]
		if i, ok := byMsg[key]; ok {
			g := &groups[i]
			g.count++
			if !l.Time.IsZero() && (g.lastTime.IsZero() || l.Time.After(g.lastTime)) {
				g.lastTime = l.Time
			}
			if !l.Time.IsZero() && (g.firstTime.IsZero() || l.Time.Before(g.firstTime)) {
				g.firstTime = l.Time
			}
			if pod != "" {
				g.pods[pod] = true
			}
			continue
		}
		byMsg[key] = len(groups)
		g := logGroup{first: l, identity: id, count: 1, firstTime: l.Time, lastTime: l.Time, pods: map[string]bool{}}
		if pod != "" {
			g.pods[pod] = true
		}
		groups = append(groups, g)
	}
	return groups
}

// renderLogLines is the shared renderer for log-shaped tool output (pod_logs,
// controller_logs, query_logs, network_drops): each DISTINCT message renders once,
// prefixed with its stream identity when the source carries one in structured
// fields (query_logs) and not when it bakes identity into the message (pod_logs,
// network_drops — no double-prefix). The leading timestamp is the FIRST-seen time
// (min across occurrences); a repeated message adds a "(xN, first … → last …)"
// span plus "across N pods" when it spanned more than one pod — so the model sees
// when a line first appeared, that it kept repeating, and across how many pods,
// instead of 50 identical rows. Capped at maxToolRows distinct messages with the
// standard "… (N more <noun>)" note.
func renderLogLines(b *strings.Builder, lines providers.LogResult, noun string) {
	// The three sources that route through this arity — pod_logs, controller_logs,
	// network_drops — bake identity INTO the message and carry no structured stream
	// fields, so the field convention is irrelevant to them; use the default.
	renderLogLinesWith(b, lines, noun, LogFields{})
}

// renderLogLinesWith is the field-aware variant: query_logs (VictoriaLogs) carries
// structured stream fields whose names may be retargeted by config.logs.fields, so it
// passes the resolved convention. A zero LogFields yields the shipped default.
func renderLogLinesWith(b *strings.Builder, lines providers.LogResult, noun string, conv LogFields) {
	renderLogGroups(b, groupLogLines(maskLogKeys(lines), conv.resolved()), noun)
}

// maskLogKeys masks the private keys printed over several lines. It comes before a tool
// leaves lines out: the ones that stay may no longer look like a key.
func maskLogKeys(lines providers.LogResult) providers.LogResult {
	text := make([]string, len(lines))
	for i, l := range lines {
		text[i] = l.Message
	}
	out := slices.Clone(lines)
	for i, m := range redact.PrivateKeyLines(text) {
		out[i].Message = m
	}
	return out
}

// renderNewestLogLines renders lines that are oldest first. Past the row cap it leaves out
// the messages last seen the longest ago, says so and records a gap: a crash is at the end.
func renderNewestLogLines(ctx context.Context, b *strings.Builder, lines providers.LogResult, tool, what string) {
	groups := groupLogLines(maskLogKeys(lines), LogFields{}.resolved())
	if older := len(groups) - maxToolRows; older > 0 {
		byAge := slices.Clone(groups)
		slices.SortStableFunc(byAge, func(x, y logGroup) int {
			// A line that stands for an unread log has no time, and must stay.
			if unreadX, unreadY := x.first.Gap != "", y.first.Gap != ""; unreadX != unreadY {
				if unreadX {
					return 1
				}
				return -1
			}
			return x.lastTime.Compare(y.lastTime)
		})
		dropped := map[string]bool{}
		for _, g := range byAge[:older] {
			dropped[g.first.Message] = true
		}
		groups = slices.DeleteFunc(groups, func(g logGroup) bool { return dropped[g.first.Message] })
		fmt.Fprintf(b, "… %d older messages left out (narrow with since_minutes)\n", older)
		recordGap(ctx, tool, what, fmt.Sprintf("only the newest %d messages shown", maxToolRows))
	}
	renderLogGroups(b, groups, "more lines")
}

func renderLogGroups(b *strings.Builder, groups []logGroup, noun string) {
	renderRows(b, len(groups), noun, func(i int) {
		g := groups[i]
		if !g.firstTime.IsZero() {
			fmt.Fprintf(b, "%s ", g.firstTime.UTC().Format(time.RFC3339))
		}
		if g.identity != "" {
			fmt.Fprintf(b, "[%s] ", g.identity)
		}
		b.WriteString(g.first.Message)
		if g.count > 1 {
			b.WriteString(" (x")
			fmt.Fprintf(b, "%d", g.count)
			if len(g.pods) > 1 {
				fmt.Fprintf(b, " across %d pods", len(g.pods))
			}
			// Render the span only when timestamps exist; a source without them
			// (fake client, timestamp-less stream) still gets its count.
			if !g.firstTime.IsZero() && !g.lastTime.IsZero() {
				fmt.Fprintf(b, ", first %s → last %s", g.firstTime.UTC().Format(time.RFC3339), g.lastTime.UTC().Format(time.RFC3339))
			}
			b.WriteString(")")
		}
		b.WriteString("\n")
	})
}
