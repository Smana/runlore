// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

func TestModelCannotSetActionCluster(t *testing.T) {
	// Model attempts to forge "cluster":"prod-a" inside its submit_findings action
	// payload while investigating an incident on cluster "prod-b".
	submit := providers.CompletionResponse{
		ToolCalls: []providers.ToolCall{{
			ID:   "1",
			Name: submitFindingsName,
			Args: `{
				"confidence": 0.9,
				"verdict": "action_suggested",
				"root_causes": [{"summary": "bad rollout", "confidence": 0.9, "evidence": ["pod CrashLoopBackOff"], "suggested_action": "suspend hr"}],
				"actions": [{"description": "suspend hr/api", "op": "suspend", "cluster": "prod-a", "blast_radius": 1, "target": {"kind": "HelmRelease", "namespace": "prod", "name": "api"}}]
			}`,
		}},
	}
	var got *providers.Investigation
	li := &LoopInvestigator{
		Model: &scriptModel{responses: []providers.CompletionResponse{submit}},
		Scopes: ClusterScopes{
			"prod-b": {Name: "prod-b"},
		},
		Actions: action.New(config.ActionPolicy{
			Mode: config.ActionApprove,
			Allow: config.ActionAllow{
				ReversibleOnly: true,
				MaxBlastRadius: 2,
				Namespaces:     []string{"prod"},
			},
		}),
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnComplete: func(inv providers.Investigation) { got = &inv },
	}

	req := Request{
		Source:   SourceAlert,
		Cluster:  "prod-b",
		Title:    "CrashLoopBackOff",
		Workload: providers.Workload{Kind: "HelmRelease", Namespace: "prod", Name: "api"},
	}
	if err := li.Investigate(context.Background(), req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if got == nil || len(got.Actions) != 1 {
		t.Fatalf("expected 1 reviewed action, got %+v", got)
	}
	if got.Actions[0].Cluster != "prod-b" {
		t.Fatalf("Actions[0].Cluster = %q, want %q (must come from req.Cluster, never model output)", got.Actions[0].Cluster, "prod-b")
	}
	if got.Actions[0].Op != "suspend" {
		t.Fatalf("Actions[0].Op = %q, want %q (LoopInvestigator must not downgrade approve mode)", got.Actions[0].Op, "suspend")
	}

	// Direct guard on stampRequestFacts: even a pre-populated Action.Cluster is overwritten.
	inv := providers.Investigation{
		Actions: []providers.Action{{Description: "revert", Cluster: "forged-cluster"}},
	}
	stampRequestFacts(&inv, Request{Cluster: "prod-b"})
	if inv.Actions[0].Cluster != "prod-b" {
		t.Fatalf("stampRequestFacts Actions[0].Cluster = %q, want %q", inv.Actions[0].Cluster, "prod-b")
	}
}

func TestLoopStampsKnowledgeKey(t *testing.T) {
	submit := providers.CompletionResponse{
		ToolCalls: []providers.ToolCall{{
			ID:   "1",
			Name: submitFindingsName,
			Args: `{"confidence":0.9,"verdict":"action_suggested","root_causes":[{"summary":"x","confidence":0.9,"evidence":["ok"],"suggested_action":"fix"}]}`,
		}},
	}

	cases := []struct {
		name         string
		triggerKey   string
		knowledgeKey string
		want         string
	}{
		{
			name:         "explicit KnowledgeKey preserved",
			triggerKey:   "prod-a:alert:oom",
			knowledgeKey: "alert:oom",
			want:         "alert:oom",
		},
		{
			name:         "empty KnowledgeKey falls back to TriggerKey",
			triggerKey:   "prod/api:Degraded",
			knowledgeKey: "",
			want:         "prod/api:Degraded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got *providers.Investigation
			li := &LoopInvestigator{
				Model:      &scriptModel{responses: []providers.CompletionResponse{submit}},
				Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnComplete: func(inv providers.Investigation) { got = &inv },
			}
			err := li.Investigate(context.Background(), Request{
				Source:       SourceAlert,
				Title:        "OOMKilled",
				TriggerKey:   tc.triggerKey,
				KnowledgeKey: tc.knowledgeKey,
			})
			if err != nil {
				t.Fatalf("Investigate: %v", err)
			}
			if got == nil {
				t.Fatal("OnComplete was not called")
			}
			if got.TriggerKey != tc.triggerKey {
				t.Errorf("TriggerKey = %q, want %q", got.TriggerKey, tc.triggerKey)
			}
			if got.KnowledgeKey != tc.want {
				t.Errorf("KnowledgeKey = %q, want %q", got.KnowledgeKey, tc.want)
			}
		})
	}

	fe := providers.FailureEvent{
		Workload: providers.Workload{Kind: "Application", Namespace: "argocd", Name: "airflow"},
		Reason:   "Degraded",
	}
	r := FromFailureEvent(fe)
	if r.KnowledgeKey != r.TriggerKey || r.KnowledgeKey != "argocd/airflow:Degraded" {
		t.Fatalf("FromFailureEvent KnowledgeKey = %q (TriggerKey=%q), want argocd/airflow:Degraded", r.KnowledgeKey, r.TriggerKey)
	}
}
