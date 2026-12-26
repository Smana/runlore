// SPDX-License-Identifier: Apache-2.0

package samecause

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
	"github.com/Smana/runlore/internal/untrusted"
)

// questionID names the single question the decider is asked.
const questionID = "same_cause"

// Decision compares causes with a decision model.
type Decision struct {
	Decider providers.Decider
	Metrics *telemetry.Metrics // optional
}

// Compare implements Comparer. With no candidates it answers "no match" without
// calling the decider.
func (d Decision) Compare(ctx context.Context, f Finding, cands []Candidate) (Match, error) {
	if len(cands) == 0 {
		return Match{}, nil
	}
	choices := make(map[string]string, len(cands)+1)
	for _, c := range cands {
		choices[c.ID] = untrusted.Wrap("record", clean(c.Title)+" — "+clean(c.Cause))
	}
	// A choice question always returns one of its options, so "no match" has to be one.
	choices[noneID] = "none of the records has the same cause"

	started := time.Now()
	ans, err := d.Decider.Decide(ctx, render(f, cands), []providers.Question{{
		ID:           questionID,
		Kind:         providers.KindChoice,
		Instructions: instructions,
		Choices:      choices,
	}})
	a, ok := ans[questionID]
	if err == nil && !ok {
		err = fmt.Errorf("no answer for question %q", questionID)
	}
	d.Metrics.RecordModelRequest(ctx, "decide", started, err)
	if err != nil {
		return Match{}, fmt.Errorf("same-cause decision: %w", err)
	}
	if d.Metrics != nil {
		choice := "candidate"
		if a.Choice == noneID {
			choice = noneID
		}
		d.Metrics.DecisionConfidence.Record(ctx, a.Confidence, metric.WithAttributes(
			attribute.String("consumer", "same_cause"), attribute.String("choice", choice)))
	}
	m, err := matchFor(a.Choice, a.Confidence, "", cands)
	if err != nil {
		return Match{}, fmt.Errorf("same-cause decision: %w", err)
	}
	return m, nil
}
