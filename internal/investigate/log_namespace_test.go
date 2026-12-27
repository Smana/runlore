// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/providers"
)

type namespaceSpy struct{ got []string }

func (s *namespaceSpy) Query(ctx context.Context, _ string, _ providers.TimeWindow) (providers.LogResult, error) {
	s.got, _ = logs.Allowed(ctx, []string{})
	return nil, nil
}

type queryOnceModel struct{ calls int }

func (m *queryOnceModel) Complete(context.Context, providers.CompletionRequest) (providers.CompletionResponse, error) {
	m.calls++
	if m.calls == 1 {
		return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "1", Name: "query_logs", Args: `{"query":"error"}`}}}, nil
	}
	return providers.CompletionResponse{Text: "done"}, nil
}

// The log clients learn the incident's namespace from the loop alone.
func TestLoopGivesLogClientsTheIncidentNamespace(t *testing.T) {
	spy := &namespaceSpy{}
	li := &LoopInvestigator{Model: &queryOnceModel{}, Tools: []Tool{QueryLogsTool{Logs: spy}}, MaxSteps: 3, Log: slog.New(slog.DiscardHandler)}
	req := Request{Source: SourceAlert, Title: "t", Workload: providers.Workload{Namespace: "apps", Name: "api"}}
	if err := li.Investigate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spy.got, []string{"apps"}) {
		t.Fatalf("allowed=%v, want [apps]", spy.got)
	}
}
