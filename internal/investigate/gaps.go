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
	mu   sync.Mutex
	gaps map[gapEntry]struct{}
	read map[string]bool // calls that have read everything at least once
}

type gapEntry struct {
	call string // "" for a gap recorded outside a tool call
	gap  Gap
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
		gaps: map[gapEntry]struct{}{}, read: map[string]bool{}})
}

// recordGap notes that what could not be read completely. A no-op when ctx is not armed.
func recordGap(ctx context.Context, tool, what, why string) {
	r, _ := ctx.Value(gapRecorderKey{}).(*gapRecorder)
	if r == nil {
		return
	}
	var key string
	if c := gapCallFrom(ctx); c != nil {
		c.skip()
		key = c.key
	}
	e := gapEntry{call: key, gap: Gap{Tool: tool, What: gapText(what), Why: gapText(why)}}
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
			cmp.Compare(a.gap.Tool, b.gap.Tool))
	})
	var out []Gap
	for _, e := range entries {
		if r.read[e.call] {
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
