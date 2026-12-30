// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

type preflightExec struct{ refuse error }

func (preflightExec) Execute(context.Context, providers.Action) error     { return nil }
func (p preflightExec) Preflight(context.Context, providers.Action) error { return p.refuse }

// offered runs the completion pipeline over acts and returns what was delivered.
func offered(t *testing.T, exec action.Executor, acts ...providers.Action) ([]providers.Action, *action.Approvals) {
	t.Helper()
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(action.NewAuditedExecutor(exec, audit.Nop{}), pol, audit.Nop{}, discardLog())
	ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	capture := &captureNotifier{}
	onInvestigationComplete(context.Background(), providers.Investigation{Title: "t", Actions: acts},
		ledger, nil, nil, notify.NewMulti(discardLog(), capture), nil, ap, nil, discardLog())
	return capture.got.Actions, ap
}

var suspendWebApp = providers.Action{Op: "suspend", Description: "stop it",
	Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}

func TestSuggestionHasNoButtons(t *testing.T) {
	got, ap := offered(t, preflightExec{}, providers.Action{Description: "restart it"}, suspendWebApp)
	if got[0].ApprovalID != "" || got[1].ApprovalID == "" || len(ap.List()) != 1 {
		t.Fatalf("actions = %+v, pending = %d", got, len(ap.List()))
	}
	if got[1].Description != "stop it" {
		t.Errorf("server text was added to the model's words: %q", got[1].Description)
	}
}

func TestPreflightRefusalBecomesSuggestion(t *testing.T) {
	refusal := errors.New("dial tcp: i/o timeout\ntoken ghp_0123456789abcdefghijklmnopqrstuvwxyzAB")
	revert := CombineExecutors(preflightExec{}, preflightExec{refuse: refusal})
	got, ap := offered(t, revert, providers.Action{Op: "revert_pr", Description: "undo it",
		Revert: &providers.RevertTarget{Repo: "org/gitops", CommitSHA: strings.Repeat("a", 40)}})
	if len(got) != 1 || got[0].ApprovalID != "" || len(ap.List()) != 0 {
		t.Fatalf("actions = %+v", got)
	}
	if r := got[0].NotOffered; !strings.Contains(r, "i/o timeout") || strings.Contains(r, "ghp_0123") || strings.Contains(r, "\n") {
		t.Errorf("reason = %q", r)
	}
}

type contextExec struct{ preflightExec }

func (contextExec) Preflight(ctx context.Context, _ providers.Action) error { return ctx.Err() }

// An investigation that used up its time still gets its action checked and offered.
func TestOfferAfterTheInvestigationsDeadline(t *testing.T) {
	ap := action.NewApprovals(contextExec{}, action.New(config.ActionPolicy{Mode: config.ActionApprove}), audit.Nop{}, discardLog())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	actions := []providers.Action{suspendWebApp}
	offerActions(ctx, ap, actions, discardLog())
	if actions[0].ApprovalID == "" {
		t.Fatalf("not offered: %s", actions[0].NotOffered)
	}
}

type spyPreflightExec struct {
	preflightCalls int
}

func (*spyPreflightExec) Execute(context.Context, providers.Action) error { return nil }
func (s *spyPreflightExec) Preflight(context.Context, providers.Action) error {
	s.preflightCalls++
	return nil
}

func offeredWithClusterAllowed(t *testing.T, exec action.Executor, allowed func(string) bool, acts ...providers.Action) ([]providers.Action, *action.Approvals) {
	t.Helper()
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(action.NewAuditedExecutor(exec, audit.Nop{}), pol, audit.Nop{}, discardLog())
	ap.SetClusterAllowed(allowed)
	ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	capture := &captureNotifier{}
	onInvestigationComplete(context.Background(), providers.Investigation{Title: "t", Actions: acts},
		ledger, nil, nil, notify.NewMulti(discardLog(), capture), nil, ap, nil, discardLog())
	return capture.got.Actions, ap
}

func TestRemoteFindingActionsAreSuggestions(t *testing.T) {
	spy := &spyPreflightExec{}
	remoteSuspend := suspendWebApp
	remoteSuspend.Cluster = "prod-eu"

	got, ap := offeredWithClusterAllowed(t, spy, func(c string) bool { return c == "prod-us" }, remoteSuspend)
	if len(got) != 1 {
		t.Fatalf("len(actions) = %d, want 1", len(got))
	}
	if got[0].ApprovalID != "" {
		t.Errorf("remote action ApprovalID = %q, want empty", got[0].ApprovalID)
	}
	if got[0].NotOffered != "" {
		t.Errorf("remote action NotOffered = %q, want empty (plain suggestion)", got[0].NotOffered)
	}
	if len(ap.List()) != 0 {
		t.Errorf("pending approvals = %d, want 0", len(ap.List()))
	}
	if spy.preflightCalls != 0 {
		t.Errorf("preflightCalls = %d, want 0 (Offer must be skipped for disallowed cluster)", spy.preflightCalls)
	}
}

func TestRemoteRevertPRStillOfferedForApproval(t *testing.T) {
	revert := CombineExecutors(preflightExec{}, preflightExec{})
	remoteRevert := providers.Action{
		Op:          "revert_pr",
		Cluster:     "prod-eu",
		Description: "undo bad rollout",
		Revert:      &providers.RevertTarget{Repo: "org/gitops", CommitSHA: strings.Repeat("a", 40)},
	}

	got, ap := offeredWithClusterAllowed(t, revert, func(c string) bool { return c == "prod-us" }, remoteRevert)
	if len(got) != 1 {
		t.Fatalf("len(actions) = %d, want 1", len(got))
	}
	if got[0].ApprovalID == "" {
		t.Fatalf("remote revert_pr not offered: NotOffered=%q", got[0].NotOffered)
	}
	if got[0].NotOffered != "" {
		t.Errorf("remote revert_pr NotOffered = %q, want empty", got[0].NotOffered)
	}
	pending := ap.List()
	if len(pending) != 1 {
		t.Fatalf("pending approvals = %d, want 1", len(pending))
	}
	if pending[0].ID != got[0].ApprovalID || pending[0].Cluster != "prod-eu" || pending[0].Action.Op != "revert_pr" {
		t.Errorf("pending[0] = %+v, want id=%q cluster=prod-eu op=revert_pr", pending[0], got[0].ApprovalID)
	}
}

func TestBuildDepsWithClusterScopes(t *testing.T) {
	cfg := &config.Config{
		Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"},
	}
	want := investigate.ClusterScopes{
		"prod-us": {Name: "prod-us", Environment: "prod"},
		"prod-eu": {Name: "prod-eu", Environment: "prod"},
	}

	deps := BuildDeps(context.Background(), cfg, nil, nil, nil, discardLog(), WithClusterScopes(want))
	if deps == nil {
		t.Fatal("BuildDeps returned nil")
	}
	if len(deps.Scopes) != 2 {
		t.Fatalf("len(deps.Scopes) = %d, want 2", len(deps.Scopes))
	}
	if _, hasDefault := deps.Scopes.For(""); hasDefault {
		t.Error("BuildDeps replaced supplied scopes with single-cluster scope \"\"")
	}
	for _, name := range []string{"prod-us", "prod-eu"} {
		sc, ok := deps.Scopes.For(name)
		if !ok {
			t.Errorf("deps.Scopes missing %q", name)
			continue
		}
		if sc.Name != name || sc.Environment != "prod" {
			t.Errorf("deps.Scopes[%q] = %+v, want Name=%q Environment=prod", name, sc, name)
		}
	}
}
