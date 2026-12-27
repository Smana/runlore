// SPDX-License-Identifier: Apache-2.0

package kbvalidate

import (
	"context"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestSemanticCheckWithoutForcing(t *testing.T) {
	const review = `{"cause_explains_symptom":{"ok":true,"rationale":"matches"},"durable":{"ok":false,"rationale":"noise"}}`
	byTool, err := ReviewSemantic(context.Background(), validIncident(), &fakeModel{resp: reviewCall(review)})
	if err != nil {
		t.Fatal(err)
	}
	byText, err := ReviewSemantic(context.Background(), validIncident(), &fakeModel{resp: providers.CompletionResponse{Text: review}})
	if err != nil || byText.Skipped || byText != byTool {
		t.Fatalf("text %+v err=%v, tool %+v", byText, err, byTool)
	}
}
