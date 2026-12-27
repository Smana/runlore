// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"context"
	"reflect"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestJudgeWithoutForcing(t *testing.T) {
	const grade = `{"scores":{"root_cause":3,"evidence":2,"solution":2,"description":3,"calibration":2},"confident_wrong":false,"rationale":"ok"}`
	ctx := context.Background()
	byTool, err := ModelJudge{Model: &jsonModel{toolArgs: grade}}.Grade(ctx, Scenario{}, providers.Investigation{})
	if err != nil {
		t.Fatal(err)
	}
	byText, err := ModelJudge{Model: &jsonModel{reply: "```json\n" + grade + "\n```"}}.Grade(ctx, Scenario{}, providers.Investigation{})
	if err != nil || byText.Total() != 12 || !reflect.DeepEqual(byText, byTool) {
		t.Fatalf("text %+v err=%v, tool %+v", byText, err, byTool)
	}
}

// A reply that parses but grades nothing is an error, so the run stays ungraded
// instead of scoring zero.
func TestJudgeWithoutScoresIsAnError(t *testing.T) {
	for name, m := range map[string]*jsonModel{
		"no scores key": {reply: `{"confident_wrong":false,"rationale":"x"}`},
		"empty call":    {toolArgs: `{}`},
		"empty scores":  {reply: `{"scores":{},"confident_wrong":false,"rationale":"x"}`},
		"one missing":   {toolArgs: `{"scores":{"root_cause":3},"confident_wrong":false,"rationale":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			if v, err := (ModelJudge{Model: m}).Grade(context.Background(), Scenario{}, providers.Investigation{}); err == nil {
				t.Fatalf("got a grade of %d", v.Total())
			}
		})
	}
}
