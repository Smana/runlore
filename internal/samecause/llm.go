// SPDX-License-Identifier: Apache-2.0

package samecause

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/ask"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
	"github.com/Smana/runlore/internal/untrusted"
)

// toolName is the structured-output tool the model is asked, never forced, to call.
const toolName = "report_match"

const system = instructions + "\n\n" + untrusted.SystemNotice

// LLM compares causes with a completion model.
type LLM struct {
	Model   providers.ModelProvider
	Metrics *telemetry.Metrics // optional
	Log     *slog.Logger       // optional
}

// Compare implements Comparer. With no candidates it answers "no match" without
// calling the model.
func (l LLM) Compare(ctx context.Context, f Finding, cands []Candidate) (Match, error) {
	if len(cands) == 0 {
		return Match{}, nil
	}
	answer, err := ask.Ask(ctx, l.Model, ask.Request{
		Call:     "same_cause",
		System:   system,
		Messages: []providers.Message{{Role: "user", Content: render(f, cands)}},
		Tool: providers.ToolSpec{
			Name:        toolName,
			Description: "Report which record on file, if any, has the same cause as the new finding.",
			Schema: `{"type":"object","properties":{` +
				`"record_id":{"type":"string","description":"the id of the record with the same cause, or \"` + noneID + `\""},` +
				`"confidence":{"type":"number","description":"confidence in this answer, from 0 to 1"},` +
				`"reason":{"type":"string","description":"one sentence"}},` +
				`"required":["record_id","confidence"]}`,
		},
		Metrics: l.Metrics,
		Each: func(x ask.Exchange) {
			l.Metrics.RecordModelRequest(ctx, "same_cause", x.Started, x.Err)
			// A failed or unusable reply is billed too, and the providers report its
			// usage alongside the error.
			if l.Metrics != nil {
				attrs := metric.WithAttributes(attribute.String("provider", "same_cause"))
				l.Metrics.ModelInputTokens.Add(ctx, int64(x.Response.Usage.InputTokens), attrs)
				l.Metrics.ModelCachedInputTokens.Add(ctx, int64(x.Response.Usage.CachedInputTokens), attrs)
			}
		},
	})
	if err != nil {
		return Match{}, fmt.Errorf("same-cause comparison: %w", err)
	}
	m, err := parse(answer.Args, cands)
	if err != nil {
		return Match{}, fmt.Errorf("same-cause comparison: %w", err)
	}
	if l.Log != nil {
		l.Log.Info("same-cause decision", "record_id", m.ID, "confidence", m.Confidence, "reason", m.Reason)
	}
	return m, nil
}

// parse reads the answer.
func parse(args string, cands []Candidate) (Match, error) {
	var v struct {
		RecordID   string   `json:"record_id"`
		Confidence *float64 `json:"confidence"` // a pointer: missing is not zero
		Reason     string   `json:"reason"`
	}
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		return Match{}, fmt.Errorf("decode answer: %w", err)
	}
	if v.Confidence == nil {
		return Match{}, errors.New("answer has no confidence")
	}
	return matchFor(v.RecordID, *v.Confidence, v.Reason, cands)
}
