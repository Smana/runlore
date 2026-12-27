// SPDX-License-Identifier: Apache-2.0

package argocd

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/whatchanged"
)

const (
	nine       = "2026-07-01T09:00:00Z"
	eightThen  = "2026-06-30T08:00:00Z"
	gitRepo    = "https://github.com/org/repo"
	valuesRepo = "https://github.com/org/values"
)

func appWith(spec, status map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "shop", "namespace": "argocd"},
		"spec":       spec,
		"status":     status,
	}}
}

func providerFor(u *unstructured.Unstructured) *Provider {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			applicationGVR: "ApplicationList",
			eventsGVR:      "EventList",
		}, u)
	return New(NewDynamicReader(client), &whatchanged.Differ{})
}

func changesOf(t *testing.T, u *unstructured.Unstructured) []providers.Change {
	t.Helper()
	changes, err := providerFor(u).Changes(context.Background(), providers.TimeWindow{}, providers.Selector{})
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	return changes
}

func refsOf(t *testing.T, u *unstructured.Unstructured) map[string]string {
	t.Helper()
	rs, err := providerFor(u).ResourceStatus(context.Background(),
		providers.Workload{Kind: "Application", Name: "shop", Namespace: "argocd"})
	if err != nil {
		t.Fatalf("ResourceStatus: %v", err)
	}
	return rs.Refs
}

func single(sync string, compared string, history ...any) *unstructured.Unstructured {
	status := map[string]any{
		"sync":   map[string]any{"status": sync, "revision": compared},
		"health": map[string]any{"status": "Healthy"},
	}
	if history != nil {
		status["history"] = history
	}
	return appWith(map[string]any{"source": map[string]any{"repoURL": gitRepo, "path": "apps/shop"}}, status)
}

func deploy(rev, at string) map[string]any {
	return map[string]any{
		"revision": rev, "deployedAt": at,
		"source": map[string]any{"repoURL": gitRepo, "path": "apps/shop"},
	}
}

func notesOf(changes []providers.Change) string {
	var all []string
	for _, c := range changes {
		all = append(all, c.Notes...)
	}
	return strings.Join(all, "\n")
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestArgoPendingIsNotDeployed(t *testing.T) {
	u := single("OutOfSync", "c3", deploy("c1", eightThen), deploy("c2", nine))

	changes := changesOf(t, u)
	if len(changes) != 1 {
		t.Fatalf("want 1 change, got %+v", changes)
	}
	c := changes[0]
	if c.FromRev != "c1" || c.ToRev != "c2" || !c.When.Equal(mustTime(t, nine)) {
		t.Errorf("change = %s..%s at %v, want c1..c2 at %s", c.FromRev, c.ToRev, c.When, nine)
	}
	if n := notesOf(changes); !strings.Contains(n, "c3") || !strings.Contains(n, "pending, not deployed") {
		t.Errorf("notes = %q, want c3 pending, not deployed", n)
	}
	refs := refsOf(t, u)
	if !strings.Contains(refs["deployedRevision"], "c2") || !strings.Contains(refs["deployedRevision"], nine) {
		t.Errorf("deployedRevision = %q", refs["deployedRevision"])
	}
	if refs["pendingRevision"] != "c3 (pending, not deployed)" {
		t.Errorf("pendingRevision = %q", refs["pendingRevision"])
	}
}

// A revision that is live is never called pending: it equals the compared one, or
// Argo CD reports the app Synced although the newer commit needed no sync.
func TestArgoNothingPending(t *testing.T) {
	for name, u := range map[string]*unstructured.Unstructured{
		"deployed equals compared, drifted": single("OutOfSync", "c2", deploy("c1", eightThen), deploy("c2", nine)),
		"synced past an unrelated commit":   single("Synced", "c3", deploy("c1", eightThen), deploy("c2", nine)),
	} {
		t.Run(name, func(t *testing.T) {
			changes := changesOf(t, u)
			if len(changes) != 1 || changes[0].ToRev != "c2" {
				t.Fatalf("changes = %+v, want one ending at c2", changes)
			}
			if n := notesOf(changes); n != "" {
				t.Errorf("notes = %q, want none", n)
			}
			if p := refsOf(t, u)["pendingRevision"]; p != "" {
				t.Errorf("pendingRevision = %q, want none", p)
			}
		})
	}
}

func TestArgoNeverSynced(t *testing.T) {
	u := single("OutOfSync", "c1")
	changes, lk, err := providerFor(u).ChangesLookup(context.Background(), providers.TimeWindow{}, providers.Selector{})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 || lk.Reason != providers.LookupUndiffable {
		t.Errorf("changes = %+v (%q), want none, undiffable", changes, lk.Reason)
	}
	refs := refsOf(t, u)
	if refs["deployedRevision"] != "" || refs["pendingRevision"] != "c1 (pending, not deployed)" {
		t.Errorf("refs = %v", refs)
	}
}

// Synced with no history (revisionHistoryLimit: 0, or adopted resources): the
// compared revision is live, but nothing says since when.
func TestArgoSyncedWithoutHistory(t *testing.T) {
	changes := changesOf(t, single("Synced", "c1"))
	if len(changes) != 1 || changes[0].ToRev != "c1" || changes[0].FromRev != "" || !changes[0].When.IsZero() {
		t.Errorf("changes = %+v, want c1 undated", changes)
	}
}

// A resync of the same revision is not a new change: the diff and its time are
// those of the deploy that brought the revision.
func TestArgoResyncKeepsFirstDeployTime(t *testing.T) {
	changes := changesOf(t, single("Synced", "c2",
		deploy("c1", "2026-06-29T08:00:00Z"), deploy("c2", eightThen), deploy("c2", nine)))
	if len(changes) != 1 || changes[0].FromRev != "c1" || changes[0].ToRev != "c2" ||
		!changes[0].When.Equal(mustTime(t, eightThen)) {
		t.Errorf("changes = %+v, want c1..c2 at %s", changes, eightThen)
	}
}

func TestArgoWindowStopsAtDeployed(t *testing.T) {
	dir, head := buildMultiCommitRepo(t) // two commits, at t=1000 and t=2000
	changes := changesOf(t, single("Synced", head))
	if len(changes) != 1 {
		t.Fatalf("setup: %+v", changes)
	}
	first := firstCommit(t, dir)
	u := appWith(
		map[string]any{"source": map[string]any{"repoURL": dir, "path": "apps/harbor"}},
		map[string]any{
			"sync":    map[string]any{"status": "OutOfSync", "revision": head},
			"history": []any{map[string]any{"revision": first, "deployedAt": nine}},
		})
	got, err := providerFor(u).Changes(context.Background(),
		providers.TimeWindow{Start: time.Unix(500, 0), End: time.Unix(2500, 0)}, providers.Selector{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ToRev != first {
		t.Errorf("changes = %+v, want only the deployed commit %s", got, first)
	}
}

func TestArgoEveryGitSource(t *testing.T) {
	sources := []any{
		map[string]any{"repoURL": "https://charts.example.com", "chart": "redis", "targetRevision": "1.2.3"},
		map[string]any{"repoURL": valuesRepo, "ref": "values"},
	}
	u := appWith(map[string]any{"sources": sources}, map[string]any{
		"sync": map[string]any{"status": "Synced", "revisions": []any{"1.2.3", "v2"}},
		"history": []any{
			map[string]any{"sources": sources, "revisions": []any{"1.2.3", "v1"}, "deployedAt": eightThen},
			map[string]any{"sources": sources, "revisions": []any{"1.2.3", "v2"}, "deployedAt": nine},
		},
	})
	changes := changesOf(t, u)
	if len(changes) != 1 || changes[0].Source.RepoURL != valuesRepo || changes[0].FromRev != "v1" || changes[0].ToRev != "v2" {
		t.Fatalf("changes = %+v, want one v1..v2 on the values repo", changes)
	}
	for where, got := range map[string]string{"notes": notesOf(changes), "refs": refsOf(t, u)["notExamined"]} {
		if !strings.Contains(got, "redis") || !strings.Contains(got, "https://charts.example.com") {
			t.Errorf("%s = %q, want the Helm source named", where, got)
		}
	}
}

// Three sources, and a history whose first entry knew only two of them, in another
// order: each revision still goes with its own source.
func TestArgoMultiSourceRevisions(t *testing.T) {
	a := map[string]any{"repoURL": "https://github.com/org/a", "path": "a"}
	b := map[string]any{"repoURL": "https://github.com/org/b", "path": "b"}
	c := map[string]any{"repoURL": "https://github.com/org/c", "path": "c"}
	u := appWith(map[string]any{"sources": []any{a, b, c}}, map[string]any{
		"sync": map[string]any{"status": "Synced", "revisions": []any{"a2", "b1", "c1"}},
		"history": []any{
			map[string]any{"sources": []any{b, a}, "revisions": []any{"b1", "a1"}, "deployedAt": eightThen},
			map[string]any{"sources": []any{a, b, c}, "revisions": []any{"a2", "b1", "c1"}, "deployedAt": nine},
		},
	})
	var got []string
	for _, ch := range changesOf(t, u) {
		got = append(got, ch.Source.Path+" "+ch.FromRev+".."+ch.ToRev+" "+ch.When.UTC().Format(time.RFC3339))
	}
	want := []string{
		"a a1..a2 " + nine,
		"b ..b1 " + eightThen, // unchanged since the older deploy
		"c ..c1 " + nine,      // new with the latest deploy
	}
	if !slices.Equal(got, want) {
		t.Errorf("changes = %q, want %q", got, want)
	}
}

func failedSync(sync, health string) *unstructured.Unstructured {
	return appWith(map[string]any{"source": map[string]any{"repoURL": gitRepo}}, map[string]any{
		"sync":   map[string]any{"status": sync, "revision": "c1"},
		"health": map[string]any{"status": health},
		"operationState": map[string]any{
			"phase": "Failed", "message": "hook failed", "finishedAt": "2026-06-10T09:00:00Z",
		},
	})
}

func watchedFailures(t *testing.T, u *unstructured.Unstructured) int {
	t.Helper()
	p := New(fakeReader{events: []ApplicationEvent{{Application: applicationFromUnstructured(u)}}}, nil)
	ch, err := p.WatchFailures(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for range ch {
		n++
	}
	return n
}

func TestArgoOldFailedSync(t *testing.T) {
	u := failedSync("Synced", "Healthy")
	if n := watchedFailures(t, u); n != 0 {
		t.Errorf("failure events = %d, want none", n)
	}
	p := providerFor(u)
	listed, err := p.ListFailures(context.Background(), "")
	if err != nil || len(listed) != 0 {
		t.Errorf("ListFailures = %+v, %v, want none", listed, err)
	}
	rs, err := p.ResourceStatus(context.Background(),
		providers.Workload{Kind: "Application", Name: "shop", Namespace: "argocd"})
	if err != nil {
		t.Fatal(err)
	}
	if rs.Ready != "True" || rs.Reason != "Healthy" {
		t.Errorf("Ready/Reason = %q/%q, want True/Healthy", rs.Ready, rs.Reason)
	}
	if !strings.Contains(rs.Message, "earlier sync operation failed") || !strings.Contains(rs.Message, "hook failed") {
		t.Errorf("Message = %q, want the old failure said as past", rs.Message)
	}
}

func TestArgoFailedSyncStillFires(t *testing.T) {
	for name, u := range map[string]*unstructured.Unstructured{
		"out of sync": failedSync("OutOfSync", "Healthy"),
		"not healthy": failedSync("Synced", "Progressing"),
		"unknown":     failedSync("Unknown", "Healthy"),
	} {
		t.Run(name, func(t *testing.T) {
			if n := watchedFailures(t, u); n != 1 {
				t.Errorf("failure events = %d, want 1", n)
			}
			rs, err := providerFor(u).ResourceStatus(context.Background(),
				providers.Workload{Kind: "Application", Name: "shop", Namespace: "argocd"})
			if err != nil {
				t.Fatal(err)
			}
			if rs.Ready != "False" || !strings.Contains(rs.Reason, "SyncFailed") {
				t.Errorf("Ready/Reason = %q/%q, want False/…SyncFailed", rs.Ready, rs.Reason)
			}
		})
	}
}

// firstCommit returns the root commit of the repository at dir.
func firstCommit(t *testing.T, dir string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	c, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := c.Parent(0)
	if err != nil {
		t.Fatal(err)
	}
	return parent.Hash.String()
}

// Two repositories often use the same path. A history entry is then told apart by its
// repository, whatever the order of today's sources.
func TestArgoSourcesWithTheSamePath(t *testing.T) {
	a := map[string]any{"repoURL": "https://github.com/org/a", "path": "deploy"}
	b := map[string]any{"repoURL": "https://github.com/org/b", "path": "deploy"}
	u := appWith(map[string]any{"sources": []any{a, b}}, map[string]any{
		"sync": map[string]any{"status": "Synced", "revisions": []any{"a1", "b1"}},
		"history": []any{
			map[string]any{"sources": []any{b, a}, "revisions": []any{"b1", "a1"}, "deployedAt": nine},
		},
	})
	var got []string
	for _, ch := range changesOf(t, u) {
		got = append(got, ch.Source.RepoURL+" "+ch.ToRev)
	}
	if want := []string{"https://github.com/org/a a1", "https://github.com/org/b b1"}; !slices.Equal(got, want) {
		t.Errorf("changes = %q, want %q", got, want)
	}
}
