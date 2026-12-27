// SPDX-License-Identifier: Apache-2.0

package argocd

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// appSource is one source of an Application and what status says about it.
type appSource struct {
	RepoURL, Path string
	Chart         string // set for a Helm repository source
	// Revision is the deployed one, from status.history. A Synced app with no record
	// of the source runs the compared revision. Empty when nothing shows a deploy.
	Revision     string
	PrevRevision string    // the different revision deployed before it (diff range start)
	DeployedAt   time.Time // when Revision was first deployed; zero when unrecorded
	Pending      string    // compared revision that is not deployed
}

// git reports whether the source is a Git repository. Helm charts and OCI
// artifacts are versions, not commits, so there is no diff to read.
func (s appSource) git() bool {
	return s.Chart == "" && !strings.HasPrefix(s.RepoURL, "oci://")
}

// name identifies the source in prose.
func (s appSource) name() string {
	switch {
	case s.Chart != "":
		return fmt.Sprintf("Helm chart %s from %s", s.Chart, s.RepoURL)
	case s.Path != "":
		return s.RepoURL + " path " + s.Path
	default:
		return s.RepoURL
	}
}

// appSources returns every source of the Application with its deployed, previous
// and pending revisions. spec.sources[] overrides spec.source, as in Argo CD.
func appSources(u *unstructured.Unstructured) []appSource {
	raw, multi, _ := unstructured.NestedSlice(u.Object, "spec", "sources")
	multi = multi && len(raw) > 0
	if !multi {
		one, _, _ := unstructured.NestedMap(u.Object, "spec", "source")
		raw = []any{one}
	}
	syncStatus, _, _ := unstructured.NestedString(u.Object, "status", "sync", "status")
	compared, _, _ := unstructured.NestedString(u.Object, "status", "sync", "revision")
	comparedAll, _, _ := unstructured.NestedSlice(u.Object, "status", "sync", "revisions")
	history, _, _ := unstructured.NestedSlice(u.Object, "status", "history")

	out := make([]appSource, len(raw))
	for i, r := range raw {
		out[i] = sourceFrom(r)
	}
	for i := range out {
		s := &out[i]
		current := compared
		if multi {
			current = stringAt(comparedAll, i)
		}
		current = parseRevision(current)
		s.deployed(history, out, i)
		switch {
		case syncStatus == "Synced":
			// Live matches the compared revision. History is not written for a commit
			// that changed no manifest, so a newer compared revision is not pending.
			if s.Revision == "" {
				s.Revision = current
			}
		case current != s.Revision:
			s.Pending = current
		}
	}
	return out
}

// deployed fills the deployed and previous revisions of all[i] from history,
// oldest first as Argo CD appends it.
func (s *appSource) deployed(history []any, all []appSource, i int) {
	for h := len(history) - 1; h >= 0; h-- {
		entry, ok := history[h].(map[string]any)
		if !ok {
			return
		}
		rev, path, found := historyRevision(entry, all, i)
		if !found {
			return
		}
		at := entryTime(entry)
		switch {
		case h == len(history)-1:
			s.Revision, s.DeployedAt = rev, at
			if path != "" {
				s.Path = path // diff what was deployed, not an unsynced spec edit
			}
		case rev != s.Revision:
			s.PrevRevision = rev
			return
		case path != s.Path:
			return
		default:
			s.DeployedAt = at // a resync: the revision arrived earlier
		}
	}
}

// historyRevision returns the revision and path a history entry recorded for
// all[i]. Sources are matched by identity, because the entry's list may differ
// from today's in length and order.
func historyRevision(entry map[string]any, all []appSource, i int) (rev, path string, found bool) {
	sources, _ := entry["sources"].([]any)
	revisions, _ := entry["revisions"].([]any)
	if len(sources) == 0 {
		if one, ok := entry["source"].(map[string]any); ok && one["repoURL"] != nil {
			sources, revisions = []any{one}, []any{entry["revision"]}
		}
	}
	if len(sources) == 0 {
		// The entry names no source: only an unchanged count can be lined up.
		if len(revisions) == 0 {
			revisions = []any{entry["revision"]}
		}
		if len(revisions) != len(all) {
			return "", "", false
		}
		rev = parseRevision(stringAt(revisions, i))
		return rev, all[i].Path, rev != ""
	}

	want := all[i]
	exact, sameRepo, repoMatches := -1, -1, 0
	for j, r := range sources {
		got := sourceFrom(r)
		if got.RepoURL != want.RepoURL || got.Chart != want.Chart {
			continue
		}
		sameRepo, repoMatches = j, repoMatches+1
		if got.Path == want.Path && (exact < 0 || j == i) {
			exact = j
		}
	}
	// A path edited since that deploy still matches when the repository is unambiguous.
	if exact < 0 && repoMatches == 1 {
		exact = sameRepo
	}
	if exact < 0 {
		return "", "", false
	}
	rev = parseRevision(stringAt(revisions, exact))
	return rev, sourceFrom(sources[exact]).Path, rev != ""
}

func sourceFrom(v any) appSource {
	m, _ := v.(map[string]any)
	repoURL, _ := m["repoURL"].(string)
	path, _ := m["path"].(string)
	chart, _ := m["chart"].(string)
	return appSource{RepoURL: repoURL, Path: path, Chart: chart}
}

func entryTime(entry map[string]any) time.Time {
	ts, _ := entry["deployedAt"].(string)
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Time{}
	}
	return t
}

func stringAt(s []any, i int) string {
	if i >= len(s) {
		return ""
	}
	str, _ := s[i].(string)
	return str
}
