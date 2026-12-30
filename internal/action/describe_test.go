// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"encoding/json"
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

func TestDescribeWithCluster(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  providers.Action
		want string
	}{
		{
			name: "cluster op with cluster",
			act: providers.Action{
				Op:      "suspend",
				Cluster: "prod-eu",
				Target:  providers.Workload{Kind: "Kustomization", Namespace: "payments", Name: "ledger-db"},
			},
			want: "suspend Kustomization payments/ledger-db on prod-eu",
		},
		{
			name: "cluster op without cluster stays byte-identical",
			act: providers.Action{
				Op:     "suspend",
				Target: providers.Workload{Kind: "Kustomization", Namespace: "payments", Name: "ledger-db"},
			},
			want: "suspend Kustomization payments/ledger-db",
		},
		{
			name: "revert_pr omits cluster suffix",
			act: providers.Action{
				Op:      "revert_pr",
				Cluster: "prod-eu",
				Revert:  &providers.RevertTarget{Repo: "org/gitops", CommitSHA: testSHA},
			},
			want: "revert_pr org/gitops@abcdef123456",
		},
		{
			name: "suggestion with cluster stays empty",
			act:  providers.Action{Description: "restart it", Cluster: "prod-eu"},
			want: "",
		},
		{
			name: "crafted cluster name is escaped",
			act: providers.Action{
				Op:      "reconcile",
				Cluster: "prod/<!channel>\n",
				Target:  providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"},
			},
			want: `reconcile Kustomization apps/web on prod\x2f\x3c\x21channel\x3e\x0a`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Describe(tc.act); got != tc.want {
				t.Errorf("Describe = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAutoSkipsDisallowedClusterAndAuditsCluster(t *testing.T) {
	inner := &fakeExec{}
	rec := &records{}
	guarded := NewAuditedExecutor(NewClusterGuard(inner, "prod-us"), rec)
	pol := New(config.ActionPolicy{
		Mode: config.ActionAuto,
		Allow: config.ActionAllow{
			ReversibleOnly: true,
			Namespaces:     []string{"apps"},
			MaxBlastRadius: 2,
		},
		RevertPR: config.RevertPRPolicy{
			Enabled:      true,
			AllowedRepos: []string{"org/gitops"},
		},
	})
	a := NewAuto(guarded, config.AutoPolicy{MinConfidence: 0.5, MaxPerWindow: 1}, pol, rec, discardLog())
	if !a.ClusterAllowed("any-cluster") {
		t.Fatal("default ClusterAllowed must return true before predicate is set")
	}
	a.SetClusterAllowed(func(cluster string) bool { return cluster == "prod-us" })
	if !a.ClusterAllowed("prod-us") || a.ClusterAllowed("prod-eu") {
		t.Fatal("ClusterAllowed did not apply installed predicate")
	}

	// Disallowed cluster check runs BEFORE Paused/confidence/rate gates:
	// even while paused, a disallowed cluster returns untouched with cluster skip reason.
	remote := suspendApp()
	remote.Cluster = "prod-eu"
	out := a.Run(context.Background(), autoInv(0.9, remote))
	if len(inner.ran) != 0 {
		t.Fatalf("disallowed cluster executed %d times, want 0", len(inner.ran))
	}
	if out[0].ServerNote != "" {
		t.Fatalf("disallowed cluster action was annotated %q, want untouched plain suggestion", out[0].ServerNote)
	}
	if len(rec.got) != 1 || rec.got[0].Decision != audit.DecisionSkipped || rec.got[0].Cluster != "prod-eu" ||
		!strings.Contains(rec.got[0].Reason, `actions are not enabled for cluster "prod-eu"`) {
		t.Fatalf("disallowed cluster audit record = %+v", rec.got)
	}

	// Resume and run another disallowed cluster action followed by an allowed one:
	// budget is MaxPerWindow=1, so the allowed action succeeding proves no rate burn.
	a.Resume()
	allowed := suspendApp()
	allowed.Cluster = "prod-us"
	out = a.Run(context.Background(), autoInv(0.9, remote, allowed))
	if len(out) != 2 {
		t.Fatalf("len(out) = %d, want 2", len(out))
	}
	if out[0].ServerNote != "" {
		t.Errorf("disallowed cluster ServerNote = %q, want empty", out[0].ServerNote)
	}
	if !strings.Contains(out[1].ServerNote, "auto-executed") {
		t.Errorf("allowed cluster ServerNote = %q, want auto-executed", out[1].ServerNote)
	}
	if len(inner.ran) != 1 || inner.ran[0].Cluster != "prod-us" {
		t.Fatalf("inner.ran = %+v, want single prod-us execution", inner.ran)
	}

	// Check audit records from attempting + executed carry Cluster: "prod-us".
	var sawAttempting, sawExecuted bool
	for _, r := range rec.got {
		if r.Cluster == "prod-us" && r.Decision == audit.DecisionAttempting {
			sawAttempting = true
		}
		if r.Cluster == "prod-us" && r.Decision == audit.DecisionExecuted {
			sawExecuted = true
		}
	}
	if !sawAttempting || !sawExecuted {
		t.Fatalf("expected attempting+executed audit records with Cluster=prod-us, got %+v", rec.got)
	}

	// Remote revert_pr is NOT blocked by the cluster gate in Auto (it proceeds to the
	// approve-only gate rather than being skipped for cluster), and executes through
	// the same ClusterGuard when approved.
	remoteRevert := validRevertAction("org/gitops")
	remoteRevert.Cluster = "prod-eu"
	remoteRevert.Reversible = true
	recBefore := len(rec.got)
	out = a.Run(context.Background(), autoInv(0.9, remoteRevert))
	if !strings.Contains(out[0].ServerNote, "approve-only") {
		t.Fatalf("remote revert_pr in Auto = %q, want approve-only denial (not cluster skip)", out[0].ServerNote)
	}
	if len(rec.got) != recBefore+1 || rec.got[recBefore].Decision != audit.DecisionDenied || rec.got[recBefore].Cluster != "prod-eu" {
		t.Fatalf("remote revert_pr audit record = %+v", rec.got[recBefore:])
	}

	// Under Approvals with the same guarded executor, remote revert_pr executes and audits Cluster.
	apPol := New(config.ActionPolicy{
		Mode: config.ActionApprove,
		RevertPR: config.RevertPRPolicy{
			Enabled:      true,
			AllowedRepos: []string{"org/gitops"},
		},
	})
	ap := NewApprovals(guarded, apPol, rec, discardLog())
	id, err := ap.Offer(context.Background(), remoteRevert)
	if err != nil {
		t.Fatalf("Offer(remote revert_pr) = %v, want nil", err)
	}
	if _, err := ap.Approve(context.Background(), id, "approve:slack:U1"); err != nil {
		t.Fatalf("Approve(remote revert_pr) = %v, want nil", err)
	}
	if len(inner.ran) != 2 || inner.ran[1].Op != "revert_pr" || inner.ran[1].Cluster != "prod-eu" {
		t.Fatalf("remote revert_pr did not execute through ClusterGuard: %+v", inner.ran)
	}
}

func TestApprovalsRecordsClusterInAuditAndPending(t *testing.T) {
	rec := &records{}
	inner := &gatedExec{}
	ap := approvalsFor(NewAuditedExecutor(inner, rec), rec)
	if !ap.ClusterAllowed("any-cluster") {
		t.Fatal("default ClusterAllowed must return true before predicate is set")
	}
	ap.SetClusterAllowed(func(cluster string) bool { return cluster == "prod-us" })
	if !ap.ClusterAllowed("prod-us") || ap.ClusterAllowed("prod-eu") {
		t.Fatal("ClusterAllowed did not apply installed predicate")
	}

	// Single-cluster pending action omits "cluster" in JSON.
	singleID := ap.Register(suspendApp())
	singleList := ap.List()
	if len(singleList) != 1 || singleList[0].Cluster != "" {
		t.Fatalf("single-cluster List() = %+v", singleList)
	}
	rawSingle, err := json.Marshal(singleList[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawSingle), `"cluster"`) {
		t.Errorf("single-cluster Pending JSON unexpectedly contains cluster field: %s", rawSingle)
	}
	if _, err := ap.Reject(singleID, "reject:slack:U0"); err != nil {
		t.Fatal(err)
	}

	// Multi-cluster pending action populates Pending.Cluster and JSON "cluster", and audits Cluster.
	act := suspendApp()
	act.Cluster = "prod-us"
	id := ap.Register(act)
	list := ap.List()
	if len(list) != 1 || list[0].Cluster != "prod-us" {
		t.Fatalf("multi-cluster List() = %+v, want Cluster=prod-us", list)
	}
	rawMulti, err := json.Marshal(list[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawMulti), `"cluster":"prod-us"`) {
		t.Errorf("multi-cluster Pending JSON missing cluster field: %s", rawMulti)
	}

	ap.Refuse(id, "approve:slack:U2", "not allowed")
	if _, err := ap.Reject(id, "reject:slack:U1"); err != nil {
		t.Fatal(err)
	}

	// Approve an action and verify attempting + executed audit records also carry Cluster.
	execID := ap.Register(act)
	if _, err := ap.Approve(context.Background(), execID, "approve:slack:U1"); err != nil {
		t.Fatal(err)
	}

	want := []audit.Record{
		{Actor: "reject:slack:U0", Op: "suspend", Target: "Kustomization/apps/web", Cluster: "", Decision: audit.DecisionRejected},
		{Actor: "approve:slack:U2", Op: "suspend", Target: "Kustomization/apps/web", Cluster: "prod-us", Decision: audit.DecisionDenied, Reason: "not allowed"},
		{Actor: "reject:slack:U1", Op: "suspend", Target: "Kustomization/apps/web", Cluster: "prod-us", Decision: audit.DecisionRejected},
		{Actor: "approve:slack:U1", Op: "suspend", Target: "Kustomization/apps/web", Cluster: "prod-us", Decision: audit.DecisionAttempting},
		{Actor: "approve:slack:U1", Op: "suspend", Target: "Kustomization/apps/web", Cluster: "prod-us", Decision: audit.DecisionExecuted},
	}
	if len(rec.got) != len(want) {
		t.Fatalf("len(records) = %d, want %d: %+v", len(rec.got), len(want), rec.got)
	}
	for i := range want {
		if rec.got[i] != want[i] {
			t.Errorf("records[%d] = %+v, want %+v", i, rec.got[i], want[i])
		}
	}
}
