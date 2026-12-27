// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/Smana/runlore/internal/provenance"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/sourcerepo"
	"github.com/Smana/runlore/internal/whatchanged"
)

const gitopsURL = "https://github.com/org/gitops"

// clonedGitOps answers with fixed changes and diffs them with the real Differ
// against a local repository standing in for the change's https URL.
type clonedGitOps struct {
	providers.GitOpsProvider
	dir     string
	changes []providers.Change
}

func (g clonedGitOps) Changes(context.Context, providers.TimeWindow, providers.Selector) ([]providers.Change, error) {
	return g.changes, nil
}

func (g clonedGitOps) Diff(ctx context.Context, c providers.Change) (providers.Diff, error) {
	if g.dir != "" {
		c.Source.RepoURL = g.dir
	}
	return (&whatchanged.Differ{}).ForChange(ctx, c)
}

// gitRepo commits one file per call, at the given unix second.
func gitRepo(t *testing.T) (string, func(path, content string, sec int64) string) {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	return dir, func(path, content string, sec int64) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(path); err != nil {
			t.Fatal(err)
		}
		var h plumbing.Hash
		if h, err = wt.Commit(path, &git.CommitOptions{
			Author: &object.Signature{Name: "t", Email: "t@x", When: time.Unix(sec, 0)}}); err != nil {
			t.Fatal(err)
		}
		return h.String()
	}
}

func webChange(from, to string) providers.Change {
	return providers.Change{
		Workload: providers.Workload{Kind: "Kustomization", Name: "web", Namespace: "flux-system"},
		Engine:   providers.EngineFlux, Type: providers.ChangeSync,
		FromRev: from, ToRev: to, When: time.Unix(3000, 0),
		Source: providers.SourceRef{RepoURL: gitopsURL, Path: "apps/web"},
	}
}

// unrelatedHead is "bump web" followed by a docs commit that is what is deployed.
func unrelatedHead(t *testing.T) (tool WhatChangedTool, bump, docs string) {
	t.Helper()
	dir, commit := gitRepo(t)
	commit("apps/web/values.yaml", "tag: v1\n", 1000)
	bump = commit("apps/web/values.yaml", "tag: v2\n", 2000)
	docs = commit("docs/readme.md", "hello\n", 3000)
	return WhatChangedTool{GitOps: clonedGitOps{dir: dir, changes: []providers.Change{webChange("", docs)}}}, bump, docs
}

func callWhatChanged(t *testing.T, tool WhatChangedTool) (context.Context, string) {
	t.Helper()
	ctx := WithObservedChanges(context.Background())
	out, err := tool.Call(ctx, `{"namespace":"flux-system"}`)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, out
}

func revertOf(ctx context.Context, ref string) providers.Action {
	inv := providers.Investigation{Actions: []providers.Action{{Op: "revert_pr", ChangeRef: ref, Mutating: true}}}
	resolveRevertTargets(&inv, observedChangesFrom(ctx), provenance.DefaultHostStyles("", "", ""),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return inv.Actions[0]
}

func TestFallbackDiffNamesItsCommit(t *testing.T) {
	tool, bump, docs := unrelatedHead(t)
	ctx, out := callWhatChanged(t, tool)
	if want := ".." + bump + " at " + time.Unix(2000, 0).UTC().Format(time.RFC3339); !strings.Contains(out, want) {
		t.Errorf("missing %q in:\n%s", want, out)
	}
	got := observedChangesFrom(ctx).snapshot()
	if len(got) != 1 || got[0].ToRev != bump {
		t.Fatalf("recorded %+v, want only %s (deployed %s)", got, bump, docs)
	}
	inv := providers.Investigation{RootCauses: []providers.Hypothesis{{ChangeRef: bump[:7]}}}
	attachProvenance(&inv, observedChangesFrom(ctx), provenance.DefaultHostStyles("", "", ""))
	if want := gitopsURL + "/commit/" + bump; inv.RootCauses[0].ChangeURL != want {
		t.Errorf("ChangeURL = %q, want %q", inv.RootCauses[0].ChangeURL, want)
	}
}

func TestRevertTargetIsTheRealCommit(t *testing.T) {
	tool, bump, docs := unrelatedHead(t)
	ctx, _ := callWhatChanged(t, tool)
	if a := revertOf(ctx, bump[:7]); a.Revert == nil || a.Revert.CommitSHA != bump {
		t.Errorf("citing the shown commit: %+v, want a revert of %s", a.Revert, bump)
	}
	if a := revertOf(ctx, docs); a.Revert != nil || a.Op != "" {
		t.Errorf("citing the docs commit: %+v, want no target", a.Revert)
	}
}

func TestWhatChangedSaysNotTouched(t *testing.T) {
	tool, bump, docs := unrelatedHead(t)
	_, out := callWhatChanged(t, tool)
	for _, want := range []string{"deployed revision " + docs + " did not touch apps/web", bump + ", the last commit that did"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRevertRefusesARange(t *testing.T) {
	dir, commit := gitRepo(t)
	base := commit("apps/web/values.yaml", "tag: v1\n", 1000)
	commit("apps/web/values.yaml", "tag: v2\n", 2000)
	commit("apps/web/values.yaml", "tag: v3\n", 2500)
	head := commit("apps/web/values.yaml", "tag: v4\n", 3000)
	ranged := WhatChangedTool{GitOps: clonedGitOps{dir: dir, changes: []providers.Change{webChange(base, head)}}}
	ctx, _ := callWhatChanged(t, ranged)
	if a := revertOf(ctx, head); a.Revert != nil {
		t.Fatalf("target from the end of a three-commit range: %+v", a.Revert)
	}
	// The same commit shown alone for another app does not make the range revertible.
	alone := WhatChangedTool{GitOps: clonedGitOps{dir: dir, changes: []providers.Change{webChange("", head)}}}
	if _, err := alone.Call(ctx, `{}`); err != nil {
		t.Fatal(err)
	}
	if a := revertOf(ctx, head); a.Revert != nil {
		t.Fatalf("target for the end of a range: %+v", a.Revert)
	}
}

// A commit whose diff could not be read was never shown, so nothing says what a revert undoes.
func TestRevertRefusesAnUnreadDiff(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for name, d := range map[string]providers.Diff{
		"failed":       {},
		"empty commit": {FromRev: strings.Repeat("b", 40), ToRev: sha, Single: true},
	} {
		ctx := WithObservedChanges(context.Background())
		recordObservedGitOpsChange(ctx, gitopsURL, "", sha, d)
		if target, ok := matchSingleGitOpsCommit(sha, observedChangesFrom(ctx).snapshot(), nil); ok {
			t.Errorf("%s: target = %+v, want none", name, target)
		}
	}
}

func TestRevertRefusesTwoCommits(t *testing.T) {
	dir, commit := gitRepo(t)
	commit("apps/web/values.yaml", "tag: v1\n", 1000)
	one := commit("apps/web/values.yaml", "tag: v2\n", 2000)
	two := commit("apps/web/values.yaml", "tag: v3\n", 2500)
	tool := WhatChangedTool{GitOps: clonedGitOps{dir: dir, changes: []providers.Change{webChange("", two), webChange("", one)}}}
	ctx, _ := callWhatChanged(t, tool)
	if a := revertOf(ctx, two+" (after "+one+")"); a.Revert != nil {
		t.Fatalf("target picked from a reference naming two commits: %+v", a.Revert)
	}
}

type countingDiffer struct {
	mu sync.Mutex
	n  int
}

func (d *countingDiffer) Source(context.Context, string, string, string, int) (whatchanged.SourceChanges, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	return whatchanged.SourceChanges{}, nil
}

func TestSourceDiffConcurrent(t *testing.T) {
	differ := &countingDiffer{}
	tool := SourceDiffTool{Source: differ, Allow: mustAllowRepos(t)}.withIncidentNamespace("")
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var calls []providers.ToolCall
	for i := range sourceDiffMaxDistinctRepos + 6 {
		calls = append(calls, call("source_diff", `{"repo":"github.com/acme/r`+string(rune('a'+i))+`","from":"1","to":"2"}`))
	}
	li.dispatchTools(context.Background(), map[string]Tool{"source_diff": tool}, calls)
	if differ.n != sourceDiffMaxDistinctRepos {
		t.Fatalf("cloned %d distinct repos, budget is %d", differ.n, sourceDiffMaxDistinctRepos)
	}
}

func TestNonGitSourceIsSaid(t *testing.T) {
	change := webChange("", "sha256:"+strings.Repeat("b", 64))
	change.Source.RepoURL = ""
	out, err := WhatChangedTool{GitOps: noDiff{clonedGitOps{changes: []providers.Change{change}}}}.Call(context.Background(), `{"namespace":"flux-system"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not a Git repository") {
		t.Fatalf("an unread source looks unchanged:\n%s", out)
	}
}

// noDiff answers an empty diff, as the engines do for a source that is not Git.
type noDiff struct{ clonedGitOps }

func (noDiff) Diff(context.Context, providers.Change) (providers.Diff, error) {
	return providers.Diff{}, nil
}

func TestNotTouchedNeedsACommitHash(t *testing.T) {
	d := providers.Diff{ToRev: strings.Repeat("a", 40), FromRev: strings.Repeat("b", 40), Files: []providers.FileDiff{{Path: "x"}}}
	var b strings.Builder
	renderChange(&b, webChange("", "v1.2.3"), d) // a tag may well be that commit
	if strings.Contains(b.String(), "did not touch") {
		t.Fatalf("claimed without knowing:\n%s", b.String())
	}
}

func TestSlowCloneIsAGap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(400 * time.Millisecond):
		}
	}))
	defer srv.Close()
	change := webChange("", strings.Repeat("a", 40))
	change.Source.RepoURL = strings.Replace(srv.URL, "://", "://tok3nuser:s3cretpass@", 1) + "/org/slow.git"
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), ToolTimeout: 100 * time.Millisecond}
	ctx := WithGaps(context.Background())
	res := li.dispatchTools(ctx, map[string]Tool{"what_changed": WhatChangedTool{GitOps: clonedGitOps{changes: []providers.Change{change}}}},
		[]providers.ToolCall{call("what_changed", `{"namespace":"flux-system"}`)})
	gaps := gapsFrom(ctx)
	if len(gaps) != 1 || !strings.Contains(gaps[0].What, "/org/slow.git") || !strings.Contains(gaps[0].Why, "timed out") {
		t.Fatalf("gaps = %+v, want one naming the repository", gaps)
	}
	for _, s := range []string{res[0].content, gaps[0].What, gaps[0].Why} {
		if strings.Contains(s, "tok3nuser") || strings.Contains(s, "s3cretpass") {
			t.Fatalf("credential leaked: %s", s)
		}
	}
}

func mustAllowRepos(t *testing.T) *sourcerepo.Allowlist {
	t.Helper()
	a, err := sourcerepo.New([]string{"github.com/acme/*"})
	if err != nil {
		t.Fatal(err)
	}
	return a
}
