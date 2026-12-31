// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Rule describes what one setting accepts.
type Rule struct {
	Path     string   // such as "model.provider"; "*" stands for a list index or a map key
	OneOf    []string // accepted values; "" is always accepted
	Min, Max *float64 // inclusive; a duration has Min 0
	Match    string   // a regular expression for the whole value
	Hint     string   // what to write instead, shown in the error

	when *condition // the rule applies only when this holds; nil means always
}

// condition is what switches a block on. Nothing reads a switched-off block, so its
// values are not checked.
type condition struct {
	at     string // the object that holds the switch
	holds  func(*Config) bool
	schema map[string]any // the same condition, as a JSON Schema of that object
}

// yamlTrue and yamlFalse are the words YAML 1.1 reads as booleans and yaml.v3 still
// takes for one.
var (
	yamlTrue  = []string{"y", "Y", "yes", "Yes", "YES", "on", "On", "ON"}
	yamlFalse = []string{"n", "N", "no", "No", "NO", "off", "Off", "OFF"}
)

// isOn is the schema of a boolean set to true.
func isOn() map[string]any {
	enum := []any{true}
	for _, w := range yamlTrue {
		enum = append(enum, w)
	}
	return map[string]any{"enum": enum}
}

// isOff is the schema of a boolean set to false.
func isOff() map[string]any {
	enum := []any{false}
	for _, w := range yamlFalse {
		enum = append(enum, w)
	}
	return map[string]any{"enum": enum}
}

func enabledAt(at string, holds func(*Config) bool) *condition {
	return &condition{at: at, holds: holds, schema: map[string]any{
		"required": []string{"enabled"}, "properties": map[string]any{"enabled": isOn()},
	}}
}

// anyCase is a regular expression that accepts one of words in any letter case,
// with spaces around it. JSON Schema has no case-insensitive flag.
func anyCase(words ...string) string {
	alts := make([]string, len(words))
	for i, w := range words {
		var b strings.Builder
		for _, r := range w {
			fmt.Fprintf(&b, "[%c%c]", unicode.ToUpper(r), unicode.ToLower(r))
		}
		alts[i] = b.String()
	}
	return `\s*(` + strings.Join(alts, "|") + `)?\s*`
}

const (
	providerHint = `for any other OpenAI-compatible server, write "openai" and keep its base_url`
	// A kb_repo is "owner/name" on GitHub and may nest deeper on GitLab: what both
	// share is here, the rest is in Validate.
	repoPathPattern = `[^/\s]+(/[^/\s]+)+`
)

// Rules returns the rule of every setting that has fixed values or a range.
func Rules() []Rule {
	zero, one, minusOne := 0.0, 1.0, -1.0
	atLeast0 := func(path string) Rule { return Rule{Path: path, Min: &zero} }
	ratio := func(path string) Rule { return Rule{Path: path, Min: &zero, Max: &one} }
	oneOf := func(path string, values ...string) Rule { return Rule{Path: path, OneOf: values} }
	when := func(c *condition, rules ...Rule) []Rule {
		for i := range rules {
			rules[i].when = c
		}
		return rules
	}
	provider := func(path string) Rule {
		return Rule{Path: path, OneOf: []string{"openai", "anthropic", "gemini", "mistral"}, Hint: providerHint}
	}
	// The union of every provider's levels; Validate narrows it to the provider.
	effort := func(path string) Rule { return oneOf(path, "minimal", "low", "medium", "high", "xhigh", "max") }

	verdicts := []string{"no_action", "action_suggested", "action_required", "inconclusive"}
	out := []Rule{
		oneOf("gitops.engine", "flux", "argocd"),
		atLeast0("gitops.mirror.max"),
		{Path: "gitops.clone.github_app.app_id", Min: &one},
		{Path: "gitops.clone.github_app.installations.*.installation_id", Min: &one},

		atLeast0("clusters.max_investigations_per_hour"),
		oneOf("clusters.registry.*.auth.type", ClusterAuthInCluster, ClusterAuthEKS, ClusterAuthBearerTokenFile, ClusterAuthKubeconfig),
		oneOf("clusters.registry.*.cloud.provider", CloudAWS, CloudGCP),
		oneOf("clusters.registry.*.gitops.engine", "flux", "argocd"),
		atLeast0("clusters.registry.*.max_investigations_per_hour"),

		provider("model.provider"), provider("model.verify.provider"), provider("model.chat.provider"),
		effort("model.effort"), effort("model.verify.effort"), effort("model.chat.effort"),
		oneOf("model.thinking", "adaptive"), oneOf("model.verify.thinking", "adaptive"), oneOf("model.chat.thinking", "adaptive"),
		atLeast0("model.max_tokens"), atLeast0("model.verify.max_tokens"), atLeast0("model.chat.max_tokens"),

		oneOf("metrics.flavor", MetricsFlavorPrometheus, MetricsFlavorVictoriaMetric),
		oneOf("metrics.scope", ScopeHint, ScopeEnforce),
		oneOf("logs.provider", LogsProviderVictoriaLogs, LogsProviderLoki, LogsProviderElasticsearch, LogsProviderOpenSearch),
		oneOf("logs.scope", ScopeHint, ScopeEnforce),
		oneOf("network.provider", NetworkHubble, NetworkAWSVPCFlowLogs, NetworkGCPFirewallLogs),
		oneOf("network.aws.flow_format", "v2", "custom"),
		atLeast0("network.aws.flow_fields.*"),
		oneOf("cloud.provider", CloudAWS, CloudGCP),
		{Path: "logging.format", Match: anyCase("text", "json"), Hint: "text or json"},
		{Path: "logging.level", Match: anyCase("debug", "info", "warn", "warning", "error"), Hint: "debug, info, warn or error"},

		oneOf("forge.provider", "github", "gitlab"),
		{Path: "forge.kb_repo", Match: repoPathPattern, Hint: `"owner/name", or a GitLab project path`},
		ratio("forge.min_confidence"),
		atLeast0("forge.dup_score"),
		oneOf("forge.skip_verdicts.*", verdicts...),
		oneOf("forge.dedup_backend", DedupBackends...),
		ratio("forge.dedup_skip_above"), ratio("forge.dedup_annotate_above"),

		oneOf("actions.mode", string(ActionOff), string(ActionSuggest), string(ActionApprove), string(ActionAuto)),
		atLeast0("actions.allow.max_blast_radius"),
		ratio("actions.auto.min_confidence"),
		atLeast0("actions.auto.max_per_window"),

		oneOf("investigation.confidence", ConfidenceModel, ConfidenceRules),
		oneOf("investigation.compaction", "elide", "summarize"),
		atLeast0("investigation.max_steps"),
		{Path: "investigation.max_tool_output_bytes", Min: &minusOne, Hint: "-1 is unlimited"},
		{Path: "investigation.max_tokens_per_investigation", Min: &minusOne, Hint: "-1 is unlimited"},
		{Path: "investigation.max_cost_per_investigation", Min: &zero, Hint: "0 or unset is no ceiling; there is no -1"},
		atLeast0("investigation.coalesce.max_batch"),
		{Path: "investigation.rate_limit.max_per_window", Min: &zero, Hint: "0 is unlimited"},

		atLeast0("outcome.max_events"),
		atLeast0("curate.recurrence_threshold"),
		oneOf("curate.sweeps.mode", SweepOff, SweepDryRun, SweepApply),
		{Path: "curate.queue_issue.schedule", Match: `(Sun|Mon|Tue|Wed|Thu|Fri|Sat) ([01][0-9]|2[0-3]):[0-5][0-9]`,
			Hint: `"<Day> HH:MM" in UTC, such as "Mon 08:00"`},

		oneOf("notify.thread.announce_kb_updates", string(AnnounceOff), string(AnnounceChannel), string(AnnounceThread), string(AnnounceBoth)),
		atLeast0("notify.thread.max_notes_per_thread"),
		atLeast0("notify.thread.forge_writes_per_hour"),
		atLeast0("notify.thread.registry_max"),
		atLeast0("notify.thread.max_note_bytes"),
		atLeast0("notify.thread.chat_calls_per_hour"),
		atLeast0("notify.thread.chat_tokens_per_hour"),

		ratio("catalog.instant_recall.rerank_threshold_jev"),
		oneOf("catalog.instant_recall.rerank_backend", RerankBackends...),

		atLeast0("factory.max_cost_usd"),
		atLeast0("factory.verify.max_steps"),
	}
	for _, p := range []string{"model.pricing", "model.verify.pricing", "model.chat.pricing"} {
		out = append(out, atLeast0(p+".input_usd_per_mtok"), atLeast0(p+".output_usd_per_mtok"), atLeast0(p+".cached_input_usd_per_mtok"))
	}

	out = append(out, when(enabledAt("decision_model", func(c *Config) bool { return c.DecisionModel.Enabled }),
		oneOf("decision_model.provider", "typesafe"))...)
	out = append(out, when(enabledAt("actions.revert_pr", func(c *Config) bool { return c.Actions.RevertPR.Enabled }),
		oneOf("actions.revert_pr.forge.provider", "github", "gitlab"))...)
	out = append(out, when(enabledAt("investigation.progress_updates", func(c *Config) bool { return c.Investigation.ProgressUpdates.Enabled }),
		atLeast0("investigation.progress_updates.every_steps"))...)

	const recall = "catalog.instant_recall"
	out = append(out, when(enabledAt(recall, func(c *Config) bool { return c.Catalog.InstantRecall.Enabled }),
		atLeast0(recall+".outcome_prior"), ratio(recall+".outcome_floor"),
		Rule{Path: recall + ".hybrid_min_score", Min: &minusOne, Max: &one},
		Rule{Path: recall + ".hybrid_margin_gap", Max: &one})...)
	rerank := &condition{at: recall, holds: func(c *Config) bool { return c.Catalog.InstantRecall.RerankEnabled() },
		schema: map[string]any{"required": []string{"enabled"},
			"properties": map[string]any{"enabled": isOn(), "rerank": map[string]any{"not": isOff()}}}}
	out = append(out, when(rerank,
		ratio(recall+".rerank_threshold"), atLeast0(recall+".rerank_k"), atLeast0(recall+".rerank_min_score"))...)

	out = append(out, when(enabledAt("curate.retirement", func(c *Config) bool { return c.Curate.Retirement.Enabled }),
		atLeast0("curate.retirement.min_observations"), ratio("curate.retirement.floor"), atLeast0("curate.retirement.prior"))...)
	out = append(out, when(enabledAt("curate.revalidation", func(c *Config) bool { return c.Curate.Revalidation.Enabled }),
		ratio("curate.revalidation.floor"), atLeast0("curate.revalidation.prior"), atLeast0("curate.revalidation.max_open"))...)

	// No duration has a negative meaning, so every one of them is listed from the types.
	for _, p := range durationPaths() {
		out = append(out, Rule{Path: p, Min: &zero})
	}
	return out
}

// durationPaths lists every setting that is a duration.
func durationPaths() []string {
	var out []string
	walkSettings(reflect.TypeFor[Config](), "", nil, func(path string, _ reflect.Type, _ string, t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
			if t.Kind() == reflect.Slice {
				path += ".*"
			}
			t = t.Elem()
		}
		if t == reflect.TypeFor[Duration]() {
			out = append(out, path)
		}
	})
	return out
}

// checkRules returns one error for every value that its rule refuses, and the paths
// that were refused.
func checkRules(c *Config) (errs []error, refused []string) {
	for _, r := range Rules() {
		if r.when != nil && !r.when.holds(c) {
			continue
		}
		valuesAt(reflect.ValueOf(c).Elem(), strings.Split(r.Path, "."), "", func(path string, v reflect.Value) {
			if err := r.check(path, v); err != nil {
				errs, refused = append(errs, err), append(refused, path)
			}
		})
	}
	return errs, refused
}

// valuesAt calls found for every value below v that the path leads to. It follows the
// path only, so it cannot go further than the path is long.
func valuesAt(v reflect.Value, path []string, at string, found func(string, reflect.Value)) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if len(path) == 0 {
		found(at, v)
		return
	}
	switch {
	case path[0] == "*" && v.Kind() == reflect.Slice:
		for i := range v.Len() {
			valuesAt(v.Index(i), path[1:], at+"["+strconv.Itoa(i)+"]", found)
		}
	case path[0] == "*" && v.Kind() == reflect.Map:
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		for _, k := range keys {
			valuesAt(v.MapIndex(k), path[1:], at+"."+k.String(), found)
		}
	case v.Kind() == reflect.Struct:
		for _, f := range yamlFields(v.Type()) {
			if f.name == path[0] {
				valuesAt(v.FieldByIndex(f.index), path[1:], strings.TrimPrefix(at+"."+f.name, "."), found)
				return
			}
		}
	}
}

// check returns the error for the value v at path, or nil when r accepts it.
func (r Rule) check(path string, v reflect.Value) error {
	refuse := func(got string) error {
		msg := fmt.Sprintf("%s: %s is not accepted (want %s)", path, got, r.accepted())
		if r.Hint != "" && r.Hint != r.accepted() {
			msg += ": " + r.Hint
		}
		return errors.New(msg)
	}
	var n float64
	var shown string
	switch {
	case v.Type() == reflect.TypeFor[Duration]():
		d := Duration(v.Int()).Std()
		n, shown = float64(d), d.String()
	case v.CanInt():
		n, shown = float64(v.Int()), strconv.FormatInt(v.Int(), 10)
	case v.CanFloat():
		n, shown = v.Float(), trimFloat(v.Float())
	default:
		s := v.String()
		switch {
		case s == "":
		case r.OneOf != nil && !slices.Contains(r.OneOf, s),
			r.Match != "" && !regexp.MustCompile(`^(`+r.Match+`)$`).MatchString(s):
			return refuse(strconv.Quote(s))
		}
		return nil
	}
	if r.Min != nil && n < *r.Min || r.Max != nil && n > *r.Max {
		return refuse(shown)
	}
	return nil
}

// accepted says what r accepts, for an error.
func (r Rule) accepted() string {
	switch {
	case r.OneOf != nil:
		return strings.Join(r.OneOf, "|")
	case r.Match != "":
		return r.Hint
	case r.Min != nil && r.Max != nil:
		return trimFloat(*r.Min) + " to " + trimFloat(*r.Max)
	case r.Min != nil:
		return "at least " + trimFloat(*r.Min)
	default:
		return "at most " + trimFloat(*r.Max)
	}
}

func trimFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
