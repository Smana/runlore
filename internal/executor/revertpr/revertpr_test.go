// SPDX-License-Identifier: Apache-2.0

package revertpr_test

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/executor/revertpr"
	"github.com/Smana/runlore/internal/providers"
)

const revertBranchPrefix = "runlore/revert-"

var forges = map[string]func(*repo) providers.RevertForge{
	"github": (*repo).github,
	"github, listing cut": func(r *repo) providers.RevertForge {
		r.cutTrees = true
		return r.github()
	},
	"gitlab": (*repo).gitlab,
}

// eachForge runs test against a fresh repository behind each forge.
func eachForge(t *testing.T, test func(t *testing.T, r *repo, forge func() providers.RevertForge)) {
	t.Helper()
	for name, build := range forges {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			test(t, r, func() providers.RevertForge { return build(r) })
		})
	}
}

func action(sha string) providers.Action {
	return providers.Action{
		Op:         "revert_pr",
		ApprovalID: "apr-123",
		Revert: &providers.RevertTarget{
			Repo:          "org/gitops",
			RepoURL:       "https://127.0.0.1/org/gitops",
			CommitSHA:     sha,
			IncidentTitle: "CrashLoopBackOff in payments (password=supersecret)",
			Evidence:      []string{"pod logs: token=ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"},
		},
	}
}

func executor(forge providers.RevertForge, protected ...string) *revertpr.Executor {
	return revertpr.New(forge, []string{"org/gitops"}, protected, revertpr.WithLogger(slog.New(slog.DiscardHandler)))
}

// seed makes a repository whose main holds a first commit and then bad, the one to revert.
func seed(r *repo, before map[string]*file, bad map[string]*file) string {
	base := map[string]*file{"README.md": f("hello\n")}
	maps.Copy(base, before)
	r.push("main", "initial", base)
	return r.push("main", "bump payments to v2\n\nSigned-off-by: dev", bad)
}

func bumped(r *repo) string {
	return seed(r, map[string]*file{"apps/payments/deploy.yaml": f("v1\n")},
		map[string]*file{"apps/payments/deploy.yaml": f("v2\n")})
}

func branchOf(sha string) string { return revertBranchPrefix + sha[:12] }

// refused asserts that both Preflight and Execute refuse with want, and write nothing.
func refused(t *testing.T, r *repo, e *revertpr.Executor, a providers.Action, want string) {
	t.Helper()
	for name, run := range map[string]func(context.Context, providers.Action) error{"Preflight": e.Preflight, "Execute": e.Execute} {
		err := run(context.Background(), a)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s = %v, want an error containing %q", name, err, want)
		}
	}
	if w := r.wrote(); len(w) > 0 {
		t.Fatalf("a refusal must write nothing, got %v", w)
	}
}

func execute(t *testing.T, e *revertpr.Executor, a providers.Action) {
	t.Helper()
	if err := e.Execute(context.Background(), a); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestRevertRestoresEveryKindOfChange(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := seed(r, map[string]*file{
			"apps/a/modified.yaml": f("v1\n"),
			"apps/a/removed.yaml":  f("kind: ConfigMap\n"),
			"apps/b/old-name.yaml": f("kind: Service\n"),
			"apps/c/keep.yaml":     f("keep\n"),
		}, map[string]*file{
			"apps/a/modified.yaml": f("v2\n"),
			"apps/a/added.yaml":    f("new\n"),
			"apps/a/removed.yaml":  nil,
			"apps/b/old-name.yaml": nil,
			"apps/d/new-name.yaml": f("kind: Service\n"),
		})
		want := maps.Clone(r.commits[r.commits[sha].parents[0]].files)
		// An unrelated later commit stays.
		head := r.push("main", "unrelated", map[string]*file{"apps/c/keep.yaml": f("kept\n")})
		want["apps/c/keep.yaml"] = *f("kept\n")

		var opened string
		e := revertpr.New(forge(), []string{"org/gitops"}, nil,
			revertpr.WithOnOpened(func(_ context.Context, _ providers.Action, url string, _ bool) { opened = url }))
		a := action(sha)
		execute(t, e, a)

		got := r.commits[r.branches[branchOf(sha)]]
		if !maps.Equal(got.files, want) {
			t.Errorf("branch holds %v, want %v", got.files, want)
		}
		if len(got.parents) != 1 || got.parents[0] != head {
			t.Errorf("parents = %v, want the checked head %s", got.parents, head)
		}
		if !strings.Contains(got.message, `Revert "bump payments to v2"`) || !strings.Contains(got.message, sha) {
			t.Errorf("message = %q", got.message)
		}
		all := strings.Join(r.writes, " ")
		if strings.Contains(all, "supersecret") || strings.Contains(all, "ghp_0123456789") {
			t.Errorf("a secret reached the forge: %s", all)
		}
		if a.Revert.ResultURL == "" || opened != a.Revert.ResultURL || a.Revert.Branch != "main" {
			t.Errorf("ResultURL %q, opened %q, branch %q", a.Revert.ResultURL, opened, a.Revert.Branch)
		}
	})
}

func TestExecuteRefusals(t *testing.T) {
	many := map[string]*file{}
	for i := range 51 {
		many[fmt.Sprintf("apps/svc/f%d.yaml", i)] = f("x\n")
	}
	one := func(p string) map[string]*file { return map[string]*file{p: f("x\n")} }
	tests := []struct {
		name      string
		before    map[string]*file
		bad       map[string]*file
		protected []string
		want      string
	}{
		{name: "more than 50 files", bad: many, want: "50"},
		{name: "flux-system", bad: map[string]*file{"apps/a.yaml": f("x"), "clusters/prod/flux-system/sync.yaml": f("x")}, want: "protected path"},
		{name: "kube-system", bad: one("manifests/kube-system/coredns.yaml"), want: "protected path"},
		{name: ".github", bad: one(".github/workflows/deploy.yaml"), want: "protected path"},
		{name: ".gitlab-ci.yml", bad: one(".gitlab-ci.yml"), want: "protected path"},
		{name: "operator glob", bad: one("infra/iam/prod/role.yaml"), protected: []string{"infra/iam/**"}, want: "protected path"},
		{name: "submodule", bad: map[string]*file{"vendor/lib": {mode: submodule, data: strings.Repeat("a", 40)}}, want: "submodule"},
		{name: "file becomes directory", before: one("apps/x"), bad: map[string]*file{"apps/x": nil, "apps/x/y": f("y")}, want: "changed places"},
		{name: "no change", bad: map[string]*file{}, want: "no changed files"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
				sha := seed(r, tc.before, tc.bad)
				refused(t, r, executor(forge(), tc.protected...), action(sha), tc.want)
			})
		})
	}
	t.Run("merge commit", func(t *testing.T) {
		eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
			base := r.push("main", "initial", map[string]*file{"a": f("1")})
			side := r.add("side", snapshot{"a": *f("2")}, base)
			r.branches["main"] = r.add("merge", snapshot{"a": *f("2")}, base, side)
			refused(t, r, executor(forge()), action(r.branches["main"]), "merge commit")
		})
	})
	t.Run("root commit", func(t *testing.T) {
		eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
			sha := r.push("main", "initial", map[string]*file{"a": f("1")})
			refused(t, r, executor(forge()), action(sha), "parent")
		})
	})
}

func TestRevertRefusesLaterEdits(t *testing.T) {
	tests := []struct {
		name   string
		before map[string]*file
		bad    map[string]*file
		later  map[string]*file
		want   string
	}{
		{
			name: "modified", before: map[string]*file{"d/a": f("1")}, bad: map[string]*file{"d/a": f("2")},
			later: map[string]*file{"d/a": f("3")}, want: "d/a",
		},
		{
			name: "mode only", before: map[string]*file{"d/a": f("1")}, bad: map[string]*file{"d/a": f("2")},
			later: map[string]*file{"d/a": {mode: executable, data: "2"}}, want: "d/a",
		},
		{
			name: "added then edited", bad: map[string]*file{"d/a": f("1")},
			later: map[string]*file{"d/a": f("3")}, want: "d/a",
		},
		{
			name: "deleted then recreated", before: map[string]*file{"d/a": f("1")}, bad: map[string]*file{"d/a": nil},
			later: map[string]*file{"d/a": f("3")}, want: "d/a",
		},
		{
			name: "renamed, old name recreated", before: map[string]*file{"old": f("1")}, bad: map[string]*file{"old": nil, "new": f("1")},
			later: map[string]*file{"old": f("9")}, want: "old",
		},
		{
			name: "renamed, new name edited", before: map[string]*file{"old": f("1")}, bad: map[string]*file{"old": nil, "new": f("1")},
			later: map[string]*file{"new": f("9")}, want: "new",
		},
		{
			// Restoring d/a would silently replace the file now standing at d.
			name: "a file took the place of a directory", before: map[string]*file{"d/a": f("1")}, bad: map[string]*file{"d/a": nil},
			later: map[string]*file{"d": f("9")}, want: "d/a",
		},
		{
			name: "a directory took the place of a file", before: map[string]*file{"a": f("1")}, bad: map[string]*file{"a": nil},
			later: map[string]*file{"a/b": f("9")}, want: "later edits",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
				sha := seed(r, tc.before, tc.bad)
				r.push("main", "later", tc.later)
				refused(t, r, executor(forge()), action(sha), tc.want)
			})
		})
	}
}

func TestRevertNeedsDefaultBranch(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		main := bumped(r)
		// production forked before the commit on main, so the two have diverged.
		r.branches["production"] = r.commits[main].parents[0]
		sha := r.push("production", "hotfix", map[string]*file{"apps/payments/deploy.yaml": f("v3\n")})
		refused(t, r, executor(forge()), action(sha), "not on the default branch")
	})
}

func TestRevertLaterEditBeyondTheList(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := bumped(r)
		later := map[string]*file{"apps/payments/deploy.yaml": f("v3\n")}
		for i := range 400 {
			later[fmt.Sprintf("aaa/f%03d", i)] = f("x")
		}
		r.push("main", "a big change", later)
		refused(t, r, executor(forge()), action(sha), "apps/payments/deploy.yaml")
	})
}

func TestRevertKeepsMode(t *testing.T) {
	link := func(to string) *file { return &file{mode: symlink, data: to} }
	script := func(body string) *file { return &file{mode: executable, data: body} }
	tests := []struct {
		name        string
		before, bad map[string]*file
		noGitLab    bool // the Commits API cannot write it
	}{
		{name: "executable script", before: map[string]*file{"hack/run.sh": script("1")}, bad: map[string]*file{"hack/run.sh": script("2")}},
		{name: "executable bit removed", before: map[string]*file{"hack/run.sh": script("1")}, bad: map[string]*file{"hack/run.sh": f("1")}},
		{name: "executable bit added", before: map[string]*file{"hack/run.sh": f("1")}, bad: map[string]*file{"hack/run.sh": script("2")}},
		{name: "deleted script", before: map[string]*file{"hack/run.sh": script("1")}, bad: map[string]*file{"hack/run.sh": nil}},
		{name: "symbolic link", before: map[string]*file{"apps/current": link("v1")}, bad: map[string]*file{"apps/current": link("v2")}},
		{name: "deleted symbolic link", before: map[string]*file{"apps/current": link("v1")}, bad: map[string]*file{"apps/current": nil}, noGitLab: true},
		{name: "link became a file", before: map[string]*file{"apps/current": link("v1")}, bad: map[string]*file{"apps/current": f("v1")}, noGitLab: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for name, build := range forges {
				t.Run(name, func(t *testing.T) {
					r := newRepo(t)
					sha := seed(r, tc.before, tc.bad)
					want := r.commits[r.commits[sha].parents[0]].files
					e := executor(build(r))
					if name == "gitlab" && tc.noGitLab {
						refused(t, r, e, action(sha), "symbolic link")
						return
					}
					execute(t, e, action(sha))
					if got := r.commits[r.branches[branchOf(sha)]].files; !maps.Equal(got, want) {
						t.Errorf("branch holds %v, want %v", got, want)
					}
				})
			}
		})
	}
}

func TestRevertRetryAfterFailure(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := bumped(r)
		e := executor(forge())
		r.failPR = 1
		if err := e.Execute(context.Background(), action(sha)); err == nil {
			t.Fatal("want the first attempt to fail")
		}
		tip := r.branches[branchOf(sha)]
		// The default branch moves on elsewhere before the retry.
		r.push("main", "unrelated", map[string]*file{"other": f("x")})
		if err := e.Preflight(context.Background(), action(sha)); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		a := action(sha)
		execute(t, e, a)
		if a.Revert.ResultURL == "" || r.branches[branchOf(sha)] != tip {
			t.Fatalf("want the pull request opened from the existing branch, got %q", a.Revert.ResultURL)
		}
		// And the next approval reuses that pull request.
		n := len(r.wrote())
		execute(t, e, action(sha))
		if len(r.wrote()) != n {
			t.Errorf("an open pull request must be reused, got %v", r.wrote()[n:])
		}
	})
}

func TestRevertForeignBranch(t *testing.T) {
	foreign := map[string]func(r *repo, sha, branch string){
		"other content": func(r *repo, sha, branch string) {
			r.branches[branch] = sha
			r.push(branch, "mine", map[string]*file{"apps/payments/deploy.yaml": f("v9\n")})
		},
		"the revert and something more": func(r *repo, sha, branch string) {
			r.branches[branch] = sha
			r.push(branch, "revert", map[string]*file{"apps/payments/deploy.yaml": f("v1\n"), "extra": f("x")})
		},
		"the revert on top of an unmerged commit": func(r *repo, sha, branch string) {
			r.branches[branch] = sha
			r.push(branch, "sneaked in", map[string]*file{"extra": f("x")})
			r.push(branch, "revert", map[string]*file{"apps/payments/deploy.yaml": f("v1\n")})
		},
		"nothing": func(r *repo, sha, branch string) { r.branches[branch] = sha },
		"the revert merged with an unmerged commit": func(r *repo, sha, branch string) {
			r.branches[branch] = sha
			side := r.push(branch, "side", map[string]*file{"extra": f("x")})
			files := maps.Clone(r.commits[sha].files)
			files["apps/payments/deploy.yaml"] = *f("v1\n")
			r.branches[branch] = r.add("revert", files, sha, side)
		},
	}
	for name, plant := range foreign {
		t.Run(name, func(t *testing.T) {
			eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
				sha := bumped(r)
				plant(r, sha, branchOf(sha))
				tip := r.branches[branchOf(sha)]
				refused(t, r, executor(forge()), action(sha), "does not hold exactly this revert")
				// A pull request open from that branch changes nothing, and is named.
				r.open[branchOf(sha)] = []pull{{url: "https://forge/pr/7", base: "main"}}
				refused(t, r, executor(forge()), action(sha), "does not hold exactly this revert")
				refused(t, r, executor(forge()), action(sha), "https://forge/pr/7")
				if r.branches[branchOf(sha)] != tip {
					t.Fatal("the foreign branch was changed")
				}
			})
		})
	}
}

// An open pull request is the answer only when merging it is this revert, on the default
// branch.
func TestRevertOpenPullRequest(t *testing.T) {
	const url = "https://forge/pr/7"
	for name, tt := range map[string]struct {
		change func(r *repo, sha, branch string)
		want   string // the pull request used
		refuse string // or why none is
	}{
		"this revert":             {func(*repo, string, string) {}, url, ""},
		"this revert, main moved": {func(r *repo, _, _ string) { r.push("main", "unrelated", map[string]*file{"other": f("x")}) }, url, ""},
		"to another branch": {func(r *repo, _, branch string) {
			r.open[branch] = []pull{{url: url, base: "release"}}
		}, "", "release"},
		"to both": {func(r *repo, _, branch string) {
			r.open[branch] = []pull{{url: "https://forge/pr/6", base: "release"}, {url: url, base: "main"}}
		}, url, ""},
		"a later edit on main": {func(r *repo, _, _ string) {
			r.push("main", "fix", map[string]*file{"apps/payments/deploy.yaml": f("v3\n")})
		}, "", "later edits"},
		"its branch is gone": {func(r *repo, _, branch string) { delete(r.branches, branch) }, "", "branch"},
		"from a fork": {func(r *repo, _, branch string) {
			delete(r.branches, branch)
			r.open[branch] = []pull{{url: url, base: "main", fork: true}}
		}, "https://forge/pr/1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
				sha := bumped(r)
				branch := branchOf(sha)
				r.branches[branch] = sha
				r.push(branch, "revert", map[string]*file{"apps/payments/deploy.yaml": f("v1\n")})
				r.open[branch] = []pull{{url: url, base: "main"}}
				tt.change(r, sha, branch)
				e := executor(forge())
				if tt.refuse != "" {
					refused(t, r, e, action(sha), tt.refuse)
					refused(t, r, e, action(sha), url)
					return
				}
				if err := e.Preflight(context.Background(), action(sha)); err != nil {
					t.Fatalf("Preflight: %v", err)
				}
				a := action(sha)
				execute(t, e, a)
				if a.Revert.ResultURL != tt.want {
					t.Errorf("ResultURL = %q, want %q", a.Revert.ResultURL, tt.want)
				}
				if w := r.wrote(); tt.want == url && len(w) > 0 {
					t.Errorf("a pull request that is reused needs no write, got %v", w)
				}
			})
		})
	}
}

// What the forge wrote is read back: a revert that is not exact gets no pull request.
func TestRevertReadBack(t *testing.T) {
	r := newRepo(t)
	sha := bumped(r)
	e := executor(r.gitlab())
	r.crlf = true
	err := e.Execute(context.Background(), action(sha))
	if err == nil || !strings.Contains(err.Error(), "does not hold exactly this revert") {
		t.Fatalf("err = %v", err)
	}
	if len(r.open) != 0 {
		t.Fatal("a pull request was opened for a revert that is not exact")
	}
}

func TestRevertOtherHost(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := bumped(r)
		e := executor(forge())
		for _, url := range []string{
			"https://gitlab.example.com/org/gitops",
			"https://127.0.0.1.example.com/org/gitops",
			"https://127.0.0.1/other/gitops",
			"https://127.0.0.1/org/g\u0130tops",
			"",
		} {
			a := action(sha)
			a.Revert.RepoURL = url
			refused(t, r, e, a, "not on the forge's host")
		}
	})
}

func TestRevertCommitLandsMeanwhile(t *testing.T) {
	r := newRepo(t)
	sha := bumped(r)
	forge := r.gitlab()
	r.beforeCommit = func() {
		r.push("main", "meanwhile", map[string]*file{"apps/payments/deploy.yaml": f("v3\n")})
	}
	execute(t, executor(forge), action(sha))
	got := r.commits[r.branches[branchOf(sha)]]
	if len(got.parents) != 1 || got.parents[0] != sha {
		t.Fatalf("parents = %v, want the checked commit %s", got.parents, sha)
	}
}

func TestPreflightWritesNothing(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := bumped(r)
		e := executor(forge())
		if err := e.Preflight(context.Background(), action(sha)); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
		a := action(sha)
		if err := e.Preflight(context.Background(), a); err != nil || a.Revert.Branch != "" || a.Revert.ResultURL != "" {
			t.Errorf("Preflight = %v and must not change the action: %+v", err, a.Revert)
		}
		if w := r.wrote(); len(w) > 0 {
			t.Fatalf("Preflight wrote: %v", w)
		}
	})
}

func TestForgeErrorsStayShort(t *testing.T) {
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := bumped(r)
		r.failPR = 1
		err := executor(forge()).Execute(context.Background(), action(sha))
		if err == nil || strings.Contains(err.Error(), "try later") {
			t.Fatalf("err = %v, want a short reason without the forge's answer", err)
		}
	})
}

func TestRevertBodyHidesEmail(t *testing.T) {
	const address = "jane.doe@example.com"
	eachForge(t, func(t *testing.T, r *repo, forge func() providers.RevertForge) {
		sha := seed(r, map[string]*file{"apps/cm.yaml": f("owner: " + address + "\n")},
			map[string]*file{"apps/cm.yaml": f("owner: nobody\n")})
		c := r.commits[sha]
		c.message = "drop " + address
		r.commits[sha] = c
		a := action(sha)
		a.Revert.Evidence = []string{"changed by " + address}
		a.Revert.IncidentTitle = "reported by " + address
		execute(t, executor(forge()), a)
		if all := strings.Join(r.writes, " "); strings.Contains(all, address) {
			t.Errorf("an address reached the forge: %s", all)
		}
		if got := r.commits[r.branches[branchOf(sha)]].files["apps/cm.yaml"].data; got != "owner: "+address+"\n" {
			t.Errorf("restored file = %q, want it byte for byte", got)
		}
	})
}

// A request takes a third of a second and a person waits: GitHub lists a whole commit in one,
// and when it cuts that listing, a directory is still read once.
func TestTreesAreReadOnce(t *testing.T) {
	for _, cut := range []bool{false, true} {
		r := newRepo(t)
		r.cutTrees = cut
		sha := bumped(r)
		r.push("main", "unrelated", map[string]*file{"other": f("x")})
		if err := executor(r.github()).Preflight(context.Background(), action(sha)); err != nil {
			t.Fatal(err)
		}
		seen := map[string]int{}
		for _, q := range r.requests {
			if strings.Contains(q, "/git/trees/") {
				seen[q]++
			}
		}
		for q, n := range seen {
			// A cut root is asked twice: whole, then alone.
			if n > 2 || (n == 2 && !cut) {
				t.Errorf("cut=%v: read %d times: %s", cut, n, q)
			}
		}
		if !cut && len(seen) != 3 {
			t.Errorf("want one listing for each of the three commits, got %v", seen)
		}
	}
}
