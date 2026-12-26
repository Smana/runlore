// SPDX-License-Identifier: Apache-2.0

package samecause

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
	"github.com/Smana/runlore/internal/untrusted"
)

// toolName is the structured-output tool the model is asked, never forced, to call.
const toolName = "report_match"

const system = instructions + "\n\n" + untrusted.SystemNotice

// replyInstruction closes the prompt. The text fallback exists because the call is
// not forced: current Claude models reject a forced tool choice.
const replyInstruction = "Call " + toolName + " once. If you cannot call tools, reply with only the same JSON object."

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
	started := time.Now()
	resp, err := l.Model.Complete(ctx, providers.CompletionRequest{
		System:   system,
		Messages: []providers.Message{{Role: "user", Content: render(f, cands) + "\n" + replyInstruction}},
		Tools: []providers.ToolSpec{{
			Name:        toolName,
			Description: "Report which record on file, if any, has the same cause as the new finding.",
			Schema: `{"type":"object","properties":{` +
				`"record_id":{"type":"string","description":"the id of the record with the same cause, or \"` + noneID + `\""},` +
				`"confidence":{"type":"number","description":"confidence in this answer, from 0 to 1"},` +
				`"reason":{"type":"string","description":"one sentence"}},` +
				`"required":["record_id","confidence"]}`,
		}},
	})
	l.Metrics.RecordModelRequest(ctx, "same_cause", started, err)
	// Before the failure branches: a failed or unusable reply is billed too, and the
	// providers report its usage alongside the error.
	if l.Metrics != nil {
		attrs := metric.WithAttributes(attribute.String("provider", "same_cause"))
		l.Metrics.ModelInputTokens.Add(ctx, int64(resp.Usage.InputTokens), attrs)
		l.Metrics.ModelCachedInputTokens.Add(ctx, int64(resp.Usage.CachedInputTokens), attrs)
	}
	if err != nil {
		return Match{}, fmt.Errorf("same-cause comparison: %w", err)
	}
	m, err := parse(resp, cands)
	if err != nil {
		return Match{}, fmt.Errorf("same-cause comparison: %w", err)
	}
	if l.Log != nil {
		l.Log.Info("same-cause decision", "record_id", m.ID, "confidence", m.Confidence, "reason", m.Reason)
	}
	return m, nil
}

// parse reads the answer from the first report_match call, else from the first JSON
// object in the text.
func parse(resp providers.CompletionResponse, cands []Candidate) (Match, error) {
	// A cut-off or declined reply is not an answer, however well it parses.
	if resp.Truncated {
		return Match{}, errors.New("reply was truncated")
	}
	if resp.Refused() {
		return Match{}, fmt.Errorf("model refused (%s)", resp.StopReason)
	}
	raw, found := "", false
	for _, tc := range resp.ToolCalls {
		if tc.Name == toolName {
			raw, found = tc.Args, true
			break
		}
	}
	if !found {
		i := strings.IndexByte(resp.Text, '{')
		if i < 0 {
			return Match{}, errors.New("reply holds no " + toolName + " call and no JSON object")
		}
		raw = resp.Text[i:]
	}
	var v struct {
		RecordID   string   `json:"record_id"`
		Confidence *float64 `json:"confidence"` // a pointer: missing is not zero
		Reason     string   `json:"reason"`
	}
	// Decode, not Unmarshal: it stops after one object, leaving a closing code fence.
	if err := json.NewDecoder(strings.NewReader(raw)).Decode(&v); err != nil {
		return Match{}, fmt.Errorf("decode answer: %w", err)
	}
	if v.Confidence == nil {
		return Match{}, errors.New("answer has no confidence")
	}
	return matchFor(v.RecordID, *v.Confidence, v.Reason, cands)
}
