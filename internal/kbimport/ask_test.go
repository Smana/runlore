// SPDX-License-Identifier: Apache-2.0

package kbimport

import (
	"context"
	"reflect"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestImportWithoutForcing(t *testing.T) {
	const fields = `{"title":"PostgreSQL vacuum tuning","description":"When autovacuum lags.","tags":["vacuum"],"type":"Playbook"}`
	r := res("pg vacuum tuning", "playbooks/pg-vacuum-tuning.md", "a.md")
	byTool := Enrich(context.Background(), r, &fakeModel{resp: providers.CompletionResponse{
		ToolCalls: []providers.ToolCall{{Name: submitFrontmatterName, Args: fields}}}})
	byText := Enrich(context.Background(), r, &fakeModel{resp: providers.CompletionResponse{Text: fields}})
	if byText.Entry.Title != "PostgreSQL vacuum tuning" || !reflect.DeepEqual(byText, byTool) {
		t.Fatalf("text %+v\ntool %+v", byText, byTool)
	}
}
