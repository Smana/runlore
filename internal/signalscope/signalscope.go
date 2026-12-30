// SPDX-License-Identifier: Apache-2.0

// Package signalscope carries the active cluster's observability filter scope
// through investigation contexts and formats prompt hints and cross-cluster
// result warnings.
package signalscope

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Scope describes the active cluster and the label filters that narrow shared
// metrics and logs backends to that cluster.
type Scope struct {
	Cluster     string
	Environment string
	Metrics     map[string]string
	Logs        map[string]string
}

type ctxKey struct{}

// Empty reports whether s carries neither a cluster name nor any signal filters.
func (s Scope) Empty() bool {
	return s.Cluster == "" && len(s.Metrics) == 0 && len(s.Logs) == 0
}

// With returns a child context carrying a defensively cloned copy of s.
func With(ctx context.Context, s Scope) context.Context {
	clean := Scope{
		Cluster:     s.Cluster,
		Environment: s.Environment,
		Metrics:     maps.Clone(s.Metrics),
		Logs:        maps.Clone(s.Logs),
	}
	return context.WithValue(ctx, ctxKey{}, clean)
}

// From extracts the Scope stored in ctx, if any, returning a defensively cloned
// copy.
func From(ctx context.Context) (Scope, bool) {
	if ctx == nil {
		return Scope{}, false
	}
	s, ok := ctx.Value(ctxKey{}).(Scope)
	if !ok {
		return Scope{}, false
	}
	return Scope{
		Cluster:     s.Cluster,
		Environment: s.Environment,
		Metrics:     maps.Clone(s.Metrics),
		Logs:        maps.Clone(s.Logs),
	}, true
}

// MetricsSelector formats m as a PromQL label selector ({a="x",b="y"}) with
// sorted keys and quoted values. It returns "" when m is empty.
func MetricsSelector(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(m)) {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(m[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// LogsFilter formats m as space-separated key="value" pairs with sorted keys
// and quoted values. It returns "" when m is empty.
func LogsFilter(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	var b strings.Builder
	for i, k := range slices.Sorted(maps.Keys(m)) {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(m[k]))
	}
	return b.String()
}

// HintLine formats a prompt line telling the model which cluster is under
// investigation and which filters to apply to metrics and logs queries. It
// returns "" when s.Cluster is empty.
func (s Scope) HintLine() string {
	if s.Cluster == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("Cluster: ")
	b.WriteString(s.Cluster)
	if s.Environment != "" {
		b.WriteString(" (environment: ")
		b.WriteString(s.Environment)
		b.WriteString(")")
	}
	b.WriteByte('.')

	metricsSel := MetricsSelector(s.Metrics)
	logsFilt := LogsFilter(s.Logs)
	switch {
	case metricsSel != "" && logsFilt != "":
		b.WriteString(" Filter every metrics query on ")
		b.WriteString(metricsSel)
		b.WriteString(" and every logs query on ")
		b.WriteString(logsFilt)
		b.WriteByte('.')
	case metricsSel != "":
		b.WriteString(" Filter every metrics query on ")
		b.WriteString(metricsSel)
		b.WriteByte('.')
	case logsFilt != "":
		b.WriteString(" Filter every logs query on ")
		b.WriteString(logsFilt)
		b.WriteByte('.')
	}
	return b.String()
}

// Flag returns a warning note when seen contains non-empty values for key that
// differ from want. It ignores empty elements in seen and returns "" when key
// or want is empty, no non-empty values remain, or the only remaining value is
// want.
func Flag(key string, seen []string, want string) string {
	if key == "" || want == "" {
		return ""
	}
	vals := make([]string, 0, len(seen))
	for _, v := range seen {
		if v != "" {
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 {
		return ""
	}
	slices.Sort(vals)
	vals = slices.Compact(vals)
	if len(vals) == 1 && vals[0] == want {
		return ""
	}
	return fmt.Sprintf("Note: these results cover %s=%s; this incident is on %s=%s.", key, strings.Join(vals, ", "), key, want)
}
