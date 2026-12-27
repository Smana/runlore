// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

const testSHA = "abcdef1234567890abcdef1234567890abcdef12"

func suspendApp() providers.Action {
	return providers.Action{Op: "suspend", Reversible: true, Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}
}

func TestDescribe(t *testing.T) {
	long := strings.Repeat("a", 253)
	for _, tc := range []struct {
		name string
		act  providers.Action
		want string
	}{
		{"cluster op", providers.Action{Op: "suspend", Description: "Reconcile the web app",
			Target: providers.Workload{Kind: "Kustomization", Namespace: "payments", Name: "ledger-db"}},
			"suspend Kustomization payments/ledger-db"},
		{"revert", providers.Action{Op: "revert_pr", Target: providers.Workload{Name: "ignored"},
			Revert: &providers.RevertTarget{Repo: "org/gitops", CommitSHA: testSHA}}, "revert_pr org/gitops@abcdef123456"},
		{"long name is whole", providers.Action{Op: "resume", Target: providers.Workload{Kind: "HelmRelease", Namespace: "apps", Name: long}},
			"resume HelmRelease apps/" + long},
		{"no namespace", providers.Action{Op: "reconcile", Target: providers.Workload{Kind: "Kustomization", Name: "web"}},
			"reconcile Kustomization web"},
		{"suggestion", providers.Action{Description: "restart it"}, ""},
		{"crafted name", providers.Action{Op: "suspend", Target: providers.Workload{Kind: "Kustomization", Namespace: "apps/x", Name: "a <!channel> @room\n`*"}},
			`suspend Kustomization apps\x2fx/a\x20\x3c\x21channel\x3e\x20\x40room\x0a\x60\x2a`},
		{"bidi", providers.Action{Op: "suspend", Target: providers.Workload{Kind: "Kustomization", Name: "a\u202eb"}},
			`suspend Kustomization a\u{202e}b`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Describe(tc.act); got != tc.want {
				t.Errorf("Describe = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCommitURL(t *testing.T) {
	target := func(url, repo, sha string) providers.Action {
		return providers.Action{Op: "revert_pr", Revert: &providers.RevertTarget{Repo: repo, RepoURL: url, CommitSHA: sha}}
	}
	for _, tc := range []struct {
		name string
		act  providers.Action
		want string
	}{
		{"https", target("https://github.com/org/gitops", "org/gitops", testSHA), "https://github.com/org/gitops/commit/" + testSHA},
		{"git suffix", target("https://git.example.com/g/s/p.git", "g/s/p", testSHA), "https://git.example.com/g/s/p/commit/" + testSHA},
		{"another repository", target("https://github.com/other/repo", "org/gitops", testSHA), ""},
		{"userinfo", target("https://github.com@evil.example/org/gitops", "org/gitops", testSHA), ""},
		{"plain http", target("http://github.com/org/gitops", "org/gitops", testSHA), ""},
		{"not a sha", target("https://github.com/org/gitops", "org/gitops", "x|<!channel>"), ""},
		{"cluster op", suspendApp(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CommitURL(tc.act); got != tc.want {
				t.Errorf("CommitURL = %q, want %q", got, tc.want)
			}
		})
	}
}

// gatedExec fails its first `fail` calls, and blocks on gate when there is one.
type gatedExec struct {
	gate    chan struct{}
	entered chan struct{}
	fail    int
	ran     []providers.Action
	refuse  error
	checked int
	ctxErr  error
}

func (g *gatedExec) Execute(ctx context.Context, a providers.Action) error {
	if g.entered != nil {
		g.entered <- struct{}{}
	}
	if g.gate != nil {
		<-g.gate
	}
	g.ctxErr = ctx.Err()
	g.ran = append(g.ran, a)
	if len(g.ran) <= g.fail {
		return errors.New("forge said no")
	}
	if a.Revert != nil {
		a.Revert.ResultURL = "https://example.test/pr/1"
	}
	return nil
}

func (g *gatedExec) Preflight(context.Context, providers.Action) error {
	g.checked++
	return g.refuse
}

type records struct{ got []audit.Record }

func (r *records) Log(rec audit.Record) error { r.got = append(r.got, rec); return nil }

func approvalsFor(exec Executor, aud audit.Auditor) *Approvals {
	pol := New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	return NewApprovals(exec, pol, aud, discardLog())
}

func TestFailedActionCanBeApprovedAgainUntilItExpires(t *testing.T) {
	exec := &gatedExec{fail: 2}
	ap := approvalsFor(exec, audit.Nop{})
	now := time.Now()
	ap.now = func() time.Time { return now }
	id := ap.Register(suspendApp())
	if _, err := ap.Approve(context.Background(), id, "a"); err == nil {
		t.Fatal("first approval should fail")
	}
	if !ap.IsPending(id) {
		t.Fatal("a failed action must stay approvable")
	}
	now = now.Add(31 * time.Minute)
	if _, err := ap.Approve(context.Background(), id, "a"); !errors.Is(err, ErrNoPending) {
		t.Fatalf("expired retry = %v, want ErrNoPending", err)
	}
}

func TestRunningActionIsClaimed(t *testing.T) {
	exec := &gatedExec{gate: make(chan struct{}), entered: make(chan struct{}, 2)}
	ap := approvalsFor(exec, audit.Nop{})
	id := ap.Register(suspendApp())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := ap.Approve(ctx, id, "a"); done <- err }()
	<-exec.entered
	cancel() // the caller hangs up
	if _, err := ap.Approve(context.Background(), id, "b"); !errors.Is(err, ErrRunning) || !errors.Is(err, ErrNoPending) {
		t.Errorf("second approval = %v, want ErrRunning", err)
	}
	if _, err := ap.Reject(id, "b"); !errors.Is(err, ErrRunning) {
		t.Errorf("reject while running = %v, want ErrRunning", err)
	}
	short, c := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer c()
	ap.Drain(short)
	if short.Err() == nil {
		t.Error("Drain returned while an action was running")
	}
	close(exec.gate)
	ap.Drain(context.Background())
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if exec.ctxErr != nil {
		t.Errorf("the caller's cancellation reached the action: %v", exec.ctxErr)
	}
}

func TestActionHasATimeLimit(t *testing.T) {
	ap := approvalsFor(execFunc(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }), audit.Nop{})
	ap.timeout = 10 * time.Millisecond
	id := ap.Register(suspendApp())
	if _, err := ap.Approve(context.Background(), id, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Approve = %v, want a deadline", err)
	}
}

type execFunc func(context.Context) error

func (f execFunc) Execute(ctx context.Context, _ providers.Action) error { return f(ctx) }

func TestOfferRunsPreflightThroughTheAuditedExecutor(t *testing.T) {
	exec := &gatedExec{refuse: errors.New("a later edit")}
	ap := approvalsFor(NewAuditedExecutor(exec, audit.Nop{}), audit.Nop{})
	if _, err := ap.Offer(context.Background(), suspendApp()); err == nil || !strings.Contains(err.Error(), "a later edit") {
		t.Fatalf("Offer = %v, want the preflight's reason", err)
	}
	if len(ap.List()) != 0 {
		t.Fatal("a refused action was registered")
	}
	exec.refuse = nil
	if id, err := ap.Offer(context.Background(), suspendApp()); err != nil || !ap.IsPending(id) {
		t.Fatalf("Offer = %q, %v", id, err)
	}
}

func TestPreflightIsBounded(t *testing.T) {
	ap := approvalsFor(slowPreflight{}, audit.Nop{})
	ap.preflightTimeout = 10 * time.Millisecond
	if _, err := ap.Offer(context.Background(), suspendApp()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Offer = %v, want a deadline", err)
	}
}

type slowPreflight struct{}

func (slowPreflight) Execute(context.Context, providers.Action) error { return nil }
func (slowPreflight) Preflight(ctx context.Context, _ providers.Action) error {
	<-ctx.Done()
	return ctx.Err()
}

type unusable struct{ records }

func (*unusable) Usable() error { return errors.New("the log is damaged") }

func TestOfferRefusesWhatItCannotRunOrShow(t *testing.T) {
	exec := &gatedExec{}
	if _, err := approvalsFor(exec, &unusable{}).Offer(context.Background(), suspendApp()); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("unusable log: %v", err)
	}
	ap := approvalsFor(exec, audit.Nop{})
	huge := suspendApp()
	huge.Target.Name = strings.Repeat("a", 2000)
	for name, act := range map[string]providers.Action{"no operation": {Description: "x"}, "too long to show": huge} {
		if _, err := ap.Offer(context.Background(), act); err == nil {
			t.Errorf("%s: offered", name)
		}
	}
	if len(ap.List()) != 0 {
		t.Error("something was registered")
	}
}

// What was registered is what runs, whatever its caller or the executor does with it.
func TestRegisteredActionCannotBeChanged(t *testing.T) {
	exec := &gatedExec{}
	cfg := config.ActionPolicy{Mode: config.ActionApprove, RevertPR: config.RevertPRPolicy{Enabled: true, AllowedRepos: []string{"org/gitops"}}}
	ap := NewApprovals(exec, New(cfg), audit.Nop{}, discardLog())
	act := providers.Action{Op: "revert_pr", Revert: &providers.RevertTarget{Repo: "org/gitops", CommitSHA: testSHA}}
	id := ap.Register(act)
	act.Revert.CommitSHA = strings.Repeat("0", 40)
	got, err := ap.Approve(context.Background(), id, "a")
	if err != nil {
		t.Fatal(err)
	}
	if exec.ran[0].Revert.CommitSHA != testSHA || got.Revert.ResultURL == "" {
		t.Fatalf("ran %+v, returned %+v", exec.ran[0].Revert, got.Revert)
	}
}

func TestRejectionAndRefusalAreRecorded(t *testing.T) {
	rec := &records{}
	ap := approvalsFor(&gatedExec{}, rec)
	id := ap.Register(suspendApp())
	ap.Refuse(id, "approve:slack:U2", "not in the approver allowlist")
	if !ap.IsPending(id) {
		t.Fatal("a refused click changed the queue")
	}
	if _, err := ap.Reject(id, "reject:slack:U1"); err != nil {
		t.Fatal(err)
	}
	want := []audit.Record{
		{Actor: "approve:slack:U2", Op: "suspend", Target: "Kustomization/apps/web", Decision: audit.DecisionDenied, Reason: "not in the approver allowlist"},
		{Actor: "reject:slack:U1", Op: "suspend", Target: "Kustomization/apps/web", Decision: audit.DecisionRejected},
	}
	if len(rec.got) != 2 || rec.got[0] != want[0] || rec.got[1] != want[1] {
		t.Fatalf("records = %+v", rec.got)
	}
}
