// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/telemetry"
)

// The thresholds a model's answers have to meet, in percent. Fixed before the paid run.
const (
	findingsFloor = 98 // runs that submitted findings
	reviewsFloor  = 95 // reviews answered
	secondCeiling = 20 // answers that needed a second request
)

const (
	verdictPass = "PASS"
	verdictFail = "FAIL"
	notMeasured = "not measured"
)

// AnswerCounter keeps the loop's metrics in this process, so that a replay can read
// back how the model answered. Nothing is exported.
type AnswerCounter struct {
	metrics  *telemetry.Metrics
	provider *sdkmetric.MeterProvider
	reader   *sdkmetric.ManualReader
}

// NewAnswerCounter builds a counter. telemetry.NewMetrics binds to the global meter
// provider only, so it is swapped for the time of that call and then put back.
func NewAnswerCounter() *AnswerCounter {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	defer otel.SetMeterProvider(previous)
	otel.SetMeterProvider(provider)
	return &AnswerCounter{metrics: telemetry.NewMetrics(), provider: provider, reader: reader}
}

// AnswerCount is how one kind of question was answered.
type AnswerCount struct {
	Call      string `json:"call"`
	Tool      int64  `json:"tool"`
	JSON      int64  `json:"json"`
	SecondAsk int64  `json:"second_ask"`
	None      int64  `json:"none"`
}

func (a AnswerCount) answered() int64 { return a.Tool + a.JSON + a.SecondAsk }

// read returns the answers so far, by call, and the investigations completed so far,
// by result. It reads by name, the contract internal/telemetry publishes.
func (c *AnswerCounter) read() ([]AnswerCount, map[string]int64) {
	var data metricdata.ResourceMetrics
	ends := map[string]int64{}
	// A manual reader fails only when shut down, which this one never is.
	_ = c.reader.Collect(context.Background(), &data)
	byCall := map[string]*AnswerCount{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, p := range sum.DataPoints {
				label := func(key attribute.Key) string {
					v, _ := p.Attributes.Value(key)
					return v.AsString()
				}
				switch m.Name {
				case "runlore_investigations_completed_total":
					ends[label("result")] += p.Value
				case "runlore_model_answers_total":
					a := byCall[label("call")]
					if a == nil {
						a = &AnswerCount{Call: label("call")}
						byCall[a.Call] = a
					}
					switch label("result") {
					case "tool":
						a.Tool += p.Value
					case "json":
						a.JSON += p.Value
					case "second_ask":
						a.SecondAsk += p.Value
					case "none":
						a.None += p.Value
					}
				}
			}
		}
	}
	var out []AnswerCount
	for _, a := range byCall {
		out = append(out, *a)
	}
	slices.SortFunc(out, func(a, b AnswerCount) int { return cmp.Compare(a.Call, b.Call) })
	return out, ends
}

// noFindings returns how the last run ended when it did not submit findings, from
// the completions counted before and after it.
func noFindings(before, after map[string]int64) string {
	for result, n := range after {
		if n == before[result] {
			continue
		}
		switch result {
		case "resolved", "max_steps_degraded", "recall":
		default:
			return result
		}
	}
	return ""
}

// threshold is one measure of the proof against its limit.
type threshold struct {
	Name    string `json:"name"`
	Got     int64  `json:"got"`
	Of      int64  `json:"of"`
	Limit   string `json:"limit"`
	Verdict string `json:"verdict"`
}

func judged(name string, got, of int64, percent int64, atMost bool) threshold {
	t := threshold{Name: name, Got: got, Of: of, Limit: fmt.Sprintf("at least %d%%", percent), Verdict: notMeasured}
	// Integers, so that a share exactly on the limit passes.
	ok := got*100 >= percent*of
	if atMost {
		t.Limit, ok = fmt.Sprintf("at most %d%%", percent), got*100 <= percent*of
	}
	switch {
	case of == 0:
	case ok:
		t.Verdict = verdictPass
	default:
		t.Verdict = verdictFail
	}
	return t
}

// thresholds are the answer measures of the proof. Findings come from the runs, which
// also see an investigation that failed before it could be counted.
func (rep ConfidenceReport) thresholds() []threshold {
	var submitted, unreviewed int64
	for _, r := range rep.runs {
		if r.NoFindings == "" {
			submitted++
		}
		if r.Note == noteNotReviewed {
			unreviewed++
		}
	}
	var answered, none, second, all int64
	for _, a := range rep.Answers {
		if a.Call == "review" {
			answered, none = a.answered(), a.None
		}
		second += a.SecondAsk
		all += a.answered() + a.None
	}
	return []threshold{
		judged("Findings submitted", submitted, int64(len(rep.runs)), findingsFloor, false),
		// A review whose request failed is counted by no answer, but its run shows it.
		judged("Reviews answered", answered, answered+max(none, unreviewed), reviewsFloor, false),
		judged("Second requests", second, all, secondCeiling, true),
	}
}

func (rep ConfidenceReport) answersVerdict() string {
	verdict := verdictPass
	for _, t := range rep.thresholds() {
		switch t.Verdict {
		case verdictFail:
			return verdictFail
		case notMeasured:
			verdict = notMeasured
		}
	}
	return verdict
}

// decision says what follows from the campaign, as the proof fixed it beforehand.
func (rep ConfidenceReport) decision() string {
	answers := rep.answersVerdict()
	rules := rep.NoWrongAtBar() && rep.AsManyRight() && rep.SmallerSpread()
	switch {
	case !rep.complete():
		return "No decision yet: this is not the full proof."
	case answers == notMeasured:
		return "No decision: the answers were not all measured."
	case answers == verdictFail:
		return "Answers fail: forcing comes back only for models where it is known to work, and the owner decides again."
	case !rules:
		return "Answers pass, rules fail: `investigation.confidence` stays `model`."
	}
	return "Answers pass and rules pass: `investigation.confidence: rules` can become the default."
}

func share(got, of int64) string {
	if of == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(got)/float64(of))
}

func (rep ConfidenceReport) writeAnswers(b *strings.Builder) {
	b.WriteString("\n## How the model answered\n\n")
	b.WriteString("| call | tool | json | second_ask | none | answered |\n|---|---|---|---|---|---|\n")
	for _, a := range rep.Answers {
		fmt.Fprintf(b, "| %s | %d | %d | %d | %d | %s |\n", a.Call, a.Tool, a.JSON, a.SecondAsk, a.None,
			share(a.answered(), a.answered()+a.None))
	}
	b.WriteString("\n| measure | result | to pass | verdict |\n|---|---|---|---|\n")
	for i, t := range rep.thresholds() {
		got := "—"
		if t.Of > 0 {
			unit := ""
			if i == 0 {
				unit = " runs"
			}
			got = fmt.Sprintf("%d of %d%s (%s)", t.Got, t.Of, unit, share(t.Got, t.Of))
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n", t.Name, got, t.Limit, t.Verdict)
	}
	fmt.Fprintf(b, "\n%s\n", rep.decision())
}

// JSON renders what the Markdown is computed from, for a later analysis.
func (rep ConfidenceReport) JSON() ([]byte, error) {
	return json.MarshalIndent(struct {
		Runs       []ConfidenceRun `json:"runs"`
		Missing    int             `json:"missing_runs"`
		Answers    []AnswerCount   `json:"answers"`
		Thresholds []threshold     `json:"thresholds"`
		Decision   string          `json:"decision"`
	}{rep.runs, rep.Missing, rep.Answers, rep.thresholds(), rep.decision()}, "", "  ")
}
