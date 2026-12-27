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
