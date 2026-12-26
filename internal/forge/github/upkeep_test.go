// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
)

const (
	upEntry  = "incidents/x.md"
	upBranch = "runlore/kb-upkeep"
	upBlock  = "<!-- runlore:generated:start -->\n<!-- runlore:generated:end -->\n"
	upRaw    = "---\ntype: Incident\ntitle: X breaks\ndescription: it broke\nresource: flux-system/source-controller\n---\nbody\n"
)

var upNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

type upPR struct {
	number   int
	state    string
	body     string
	labels   []string
	closedAt time.Time
	merged   bool
}

// upRepo is the slice of GitHub the upkeep PR uses: refs, one file tree per branch, merges and pulls.
type upRepo struct {
	mu     sync.Mutex
	files  map[string]map[string]string // branch -> path -> content
	prs    []*upPR
	events []string // every write, in order
	fail   func(r *http.Request) int
	hook   func(r *http.Request) // runs under mu before the request is served
}

func newUpRepo(t *testing.T) (*upRepo, *Upkeep) {
	t.Helper()
	f := &upRepo{files: map[string]map[string]string{"main": {upEntry: upRaw, "incidents/y.md": upRaw}}}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	u := &Upkeep{
		Client: New(srv.URL, "o", "r", "main", staticToken("tok")),
		Now:    func() time.Time { return upNow },
		Entries: func() []catalog.Entry {
			return []catalog.Entry{{Type: "Incident", Title: "X breaks", Description: "it broke", Path: upEntry}}
		},
	}
	return f, u
}

func (f *upRepo) sha(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

func (f *upRepo) head(branch string) string { return "head-of-" + branch }

func (f *upRepo) prJSON(p *upPR) map[string]any {
	labels := []map[string]string{}
	for _, l := range p.labels {
		labels = append(labels, map[string]string{"name": l})
	}
	out := map[string]any{"number": p.number, "state": p.state, "body": p.body, "labels": labels,
		"html_url": "u/" + strconv.Itoa(p.number),
		"head":     map[string]any{"ref": upBranch, "sha": "s", "repo": map[string]string{"full_name": "o/r"}}}
	if p.state == "closed" {
		out["closed_at"] = p.closedAt.Format(time.RFC3339)
		if p.merged {
			out["merged_at"] = p.closedAt.Format(time.RFC3339)
		}
	}
	return out
}

func (f *upRepo) pr(n string) *upPR {
	for _, p := range f.prs {
		if strconv.Itoa(p.number) == n {
			return p
		}
	}
	return nil
}

func (f *upRepo) handler() http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	body := func(r *http.Request) map[string]any {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		return m
	}
	str := func(v any) string { s, _ := v.(string); return s }
	mux.HandleFunc("GET /repos/o/r/git/ref/heads/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		b := r.PathValue("ref")
		if f.files[b] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reply(w, map[string]any{"object": map[string]string{"sha": f.head(b)}})
	})
	mux.HandleFunc("POST /repos/o/r/git/refs", func(w http.ResponseWriter, r *http.Request) {
		m := body(r)
		b := strings.TrimPrefix(str(m["ref"]), "refs/heads/")
		if f.files[b] != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.files[b] = maps.Clone(f.files[strings.TrimPrefix(str(m["sha"]), "head-of-")])
		f.events = append(f.events, "create "+b)
		reply(w, map[string]any{})
	})
	mux.HandleFunc("PATCH /repos/o/r/git/refs/heads/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		m := body(r)
		b := r.PathValue("ref")
		f.files[b] = maps.Clone(f.files[strings.TrimPrefix(str(m["sha"]), "head-of-")])
		f.events = append(f.events, fmt.Sprintf("reset %s force=%v", b, m["force"]))
		reply(w, map[string]any{})
	})
	mux.HandleFunc("POST /repos/o/r/merges", func(w http.ResponseWriter, r *http.Request) {
		m := body(r)
		f.events = append(f.events, "merge "+str(m["head"])+" into "+str(m["base"]))
		for p, c := range f.files[str(m["head"])] {
			if _, ok := f.files[str(m["base"])][p]; !ok {
				f.files[str(m["base"])][p] = c
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /repos/o/r/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		c, ok := f.files[r.URL.Query().Get("ref")][r.PathValue("path")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reply(w, map[string]string{"sha": f.sha(c), "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(c))})
	})
	mux.HandleFunc("PUT /repos/o/r/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		m := body(r)
		b, p := str(m["branch"]), r.PathValue("path")
		if cur, ok := f.files[b][p]; ok && str(m["sha"]) != f.sha(cur) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		raw, _ := base64.StdEncoding.DecodeString(str(m["content"]))
		f.files[b][p] = string(raw)
		f.events = append(f.events, "put "+b+" "+p)
		reply(w, map[string]any{})
	})
	mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		if r.URL.Query().Get("head") == "o:"+upBranch {
			for _, p := range f.prs {
				out = append(out, f.prJSON(p))
			}
		}
		reply(w, out)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/{n}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, f.prJSON(f.pr(r.PathValue("n"))))
	})
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		m := body(r)
		p := &upPR{number: len(f.prs) + 1, state: "open", body: str(m["body"])}
		f.prs = append(f.prs, p)
		f.events = append(f.events, "open "+str(m["head"])+" onto "+str(m["base"]))
		reply(w, f.prJSON(p))
	})
	mux.HandleFunc("PATCH /repos/o/r/pulls/{n}", func(w http.ResponseWriter, r *http.Request) {
		f.pr(r.PathValue("n")).body = str(body(r)["body"])
		f.events = append(f.events, "body "+r.PathValue("n"))
		reply(w, map[string]any{})
	})
	mux.HandleFunc("POST /repos/o/r/issues/{n}/labels", func(w http.ResponseWriter, r *http.Request) {
		p := f.pr(r.PathValue("n"))
		for _, l := range body(r)["labels"].([]any) {
			p.labels = append(p.labels, str(l))
		}
		f.events = append(f.events, "label "+r.PathValue("n"))
		reply(w, []any{})
	})
	mux.HandleFunc("DELETE /repos/o/r/issues/{n}/labels/{label}", func(w http.ResponseWriter, r *http.Request) {
		p := f.pr(r.PathValue("n"))
		p.labels = slices.DeleteFunc(p.labels, func(l string) bool { return l == r.PathValue("label") })
		f.events = append(f.events, "unlabel "+r.PathValue("label"))
		reply(w, []any{})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.hook != nil {
			f.hook(r)
		}
		if f.fail != nil {
			if code := f.fail(r); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func upMarker(entry, ref string) string {
	return `<!-- runlore-affected: {"entry":"` + entry + `","resource":"` + ref + `"} -->`
}

// openPR puts an upkeep PR and its branch in the repo, carrying the given lines.
func (f *upRepo) openPR(lines ...string) *upPR {
	f.files[upBranch] = maps.Clone(f.files["main"])
	p := &upPR{number: 1, state: "open", labels: []string{"runlore", "runlore-upkeep"}, body: "intro\n\n" + strings.Join(lines, "\n")}
	f.prs = append(f.prs, p)
	return p
}

func (f *upRepo) closedPR(age time.Duration, merged bool, lines ...string) *upPR {
	p := &upPR{number: len(f.prs) + 1, state: "closed", merged: merged, closedAt: upNow.Add(-age),
		labels: []string{"runlore", "runlore-upkeep"}, body: strings.Join(lines, "\n")}
	f.prs = append(f.prs, p)
	return p
}

func propose(t *testing.T, u *Upkeep, entry, ref string) {
	t.Helper()
	if err := u.ProposeAffected(context.Background(), entry, ref); err != nil {
		t.Fatalf("ProposeAffected: %v", err)
	}
}

func (f *upRepo) indexOf(t *testing.T, event string) int {
	t.Helper()
	i := slices.Index(f.events, event)
	if i < 0 {
		t.Fatalf("no %q in %q", event, f.events)
	}
	return i
}

func wantLines(t *testing.T, p *upPR, refs ...string) {
	t.Helper()
	if got := strings.Count(p.body, "<!-- runlore-affected: "); got != len(refs) {
		t.Fatalf("want %d markers, got %d in %q", len(refs), got, p.body)
	}
	for _, ref := range refs {
		if !strings.Contains(p.body, upMarker(upEntry, ref)) {
			t.Fatalf("no line for %s in %q", ref, p.body)
		}
	}
}

func TestUpkeepOpensTheSharedPR(t *testing.T) {
	f, u := newUpRepo(t)
	f.files["main"]["index.md"] = "# mine\n\n" + upBlock
	f.files["main"]["log.md"] = "# hand-written, no block\n"

	propose(t, u, upEntry, "apps/tooling")

	if len(f.prs) != 1 || !slices.Equal(f.prs[0].labels, []string{"runlore", "runlore-upkeep"}) {
		t.Fatalf("want one PR with both labels, got %+v", f.prs)
	}
	f.indexOf(t, "create "+upBranch)
	f.indexOf(t, "open "+upBranch+" onto main")
	if got := f.files[upBranch][upEntry]; !strings.Contains(got, "affected_resources:") || !strings.Contains(got, "apps/tooling") || !strings.HasSuffix(got, "body\n") {
		t.Fatalf("entry not edited: %q", got)
	}
	if f.files["main"][upEntry] != upRaw {
		t.Fatal("main was written")
	}
	wantLines(t, f.prs[0], "apps/tooling")
	if got := f.files[upBranch]["index.md"]; !strings.HasPrefix(got, "# mine\n") || !strings.Contains(got, "[X breaks](incidents/x.md)") {
		t.Fatalf("index.md not rebuilt: %q", got)
	}
	if f.files[upBranch]["log.md"] != "# hand-written, no block\n" {
		t.Fatalf("log.md has no block and was rewritten: %q", f.files[upBranch]["log.md"])
	}
}

func TestUpkeepAddsToTheOpenPR(t *testing.T) {
	f, u := newUpRepo(t)
	pr := f.openPR(upMarker(upEntry, "apps/one"))
	f.files["main"]["incidents/new.md"] = upRaw // main moved

	propose(t, u, upEntry, "apps/tooling")

	if len(f.prs) != 1 {
		t.Fatalf("a second PR was opened: %q", f.events)
	}
	if f.indexOf(t, "merge main into "+upBranch) > f.indexOf(t, "put "+upBranch+" "+upEntry) {
		t.Fatalf("main must be merged before the edit: %q", f.events)
	}
	wantLines(t, pr, "apps/one", "apps/tooling")
	if !strings.HasPrefix(pr.body, "intro\n") {
		t.Fatalf("the body was rewritten: %q", pr.body)
	}
}

// A line the open PR already carries is not written again, so removing it from the entry sticks.
func TestUpkeepDoesNotRestoreALineAHumanRemoved(t *testing.T) {
	f, u := newUpRepo(t)
	f.openPR(upMarker(upEntry, "apps/tooling"))

	propose(t, u, upEntry, "apps/tooling")

	if len(f.events) != 0 {
		t.Fatalf("want no write, got %q", f.events)
	}
}

func TestUpkeepRefusals(t *testing.T) {
	day := 24 * time.Hour
	line := upMarker(upEntry, "apps/tooling")
	for name, tc := range map[string]struct {
		age     time.Duration
		merged  bool
		lines   string
		label   string
		window  time.Duration
		propose bool
	}{
		"closed 10 days ago with the line":                {age: 10 * day, lines: line},
		"closed 100 days ago with the line":               {age: 100 * day, lines: line, propose: true},
		"a shorter window":                                {age: 10 * day, lines: line, window: day, propose: true},
		"closed without this line":                        {age: 10 * day, lines: upMarker(upEntry, "apps/other"), propose: true},
		"the same ref on another entry":                   {age: 10 * day, lines: upMarker("incidents/y.md", "apps/tooling"), propose: true},
		"merged without it: removed before the merge":     {age: 10 * day, merged: true, lines: line},
		"closed by RunLore itself is no human's decision": {age: day, lines: line, label: "runlore-auto-closed", propose: true},
		"marker text that is no JSON":                     {age: day, lines: "<!-- runlore-affected: {nope} -->", propose: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, u := newUpRepo(t)
			u.Window = tc.window
			p := f.closedPR(tc.age, tc.merged, tc.lines)
			if tc.label != "" {
				p.labels = append(p.labels, tc.label)
			}
			propose(t, u, upEntry, "apps/tooling")
			if opened := len(f.prs) == 2; opened != tc.propose {
				t.Fatalf("opened=%v, want %v: %q", opened, tc.propose, f.events)
			}
			if !tc.propose && len(f.events) != 0 {
				t.Fatalf("want no write, got %q", f.events)
			}
		})
	}
}

func TestUpkeepResetsALeftoverBranch(t *testing.T) {
	f, u := newUpRepo(t)
	f.closedPR(24*time.Hour, true, upMarker(upEntry, "apps/old"))
	f.files[upBranch] = map[string]string{upEntry: "stale\n"}

	propose(t, u, upEntry, "apps/tooling")

	if f.indexOf(t, "reset "+upBranch+" force=true") > f.indexOf(t, "put "+upBranch+" "+upEntry) {
		t.Fatalf("the reset must come first: %q", f.events)
	}
	if got := f.files[upBranch][upEntry]; !strings.HasPrefix(got, "---\n") {
		t.Fatalf("entry = %q", got)
	}
}

// A PR opened between the first listing and the reset owns the branch: it may hold a human's commit.
func TestUpkeepNeverResetsABranchAnOpenPRUses(t *testing.T) {
	f, u := newUpRepo(t)
	f.files[upBranch] = map[string]string{upEntry: "a human's commit\n"}
	listings := 0
	f.hook = func(r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls" {
			if listings++; listings == 2 {
				f.prs = append(f.prs, &upPR{number: 1, state: "open"})
			}
		}
	}

	if err := u.ProposeAffected(context.Background(), upEntry, "apps/tooling"); err == nil {
		t.Fatal("want an error")
	}
	if len(f.events) != 0 || f.files[upBranch][upEntry] != "a human's commit\n" {
		t.Fatalf("the branch was written: %q", f.events)
	}
}

func TestUpkeepStopsOnAMergeConflict(t *testing.T) {
	f, u := newUpRepo(t)
	pr := f.openPR(upMarker(upEntry, "apps/one"))
	f.fail = func(r *http.Request) int {
		if r.URL.Path == "/repos/o/r/merges" {
			return http.StatusConflict
		}
		return 0
	}

	err := u.ProposeAffected(context.Background(), upEntry, "apps/tooling")

	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("err = %v, want the 409", err)
	}
	if len(f.events) != 0 {
		t.Fatalf("something was written: %q", f.events)
	}
	wantLines(t, pr, "apps/one")
}

func TestUpkeepRemovesReadyToMergeBeforeAnyPush(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		f, u := newUpRepo(t)
		u.Client.RevokeAcceptedOnEdit = revoke
		pr := f.openPR()
		pr.labels = append(pr.labels, "ready-to-merge", "accepted")

		propose(t, u, upEntry, "apps/tooling")

		if f.indexOf(t, "unlabel ready-to-merge") > f.indexOf(t, "merge main into "+upBranch) {
			t.Fatalf("the label must come off before the push: %q", f.events)
		}
		if slices.Contains(pr.labels, "accepted") == revoke {
			t.Fatalf("revoke=%v, labels %v", revoke, pr.labels)
		}
	}
}

func TestUpkeepFailedLabelRemovalMeansNoPush(t *testing.T) {
	f, u := newUpRepo(t)
	f.openPR().labels = []string{"runlore", "runlore-upkeep", "ready-to-merge"}
	f.fail = func(r *http.Request) int {
		if r.Method == http.MethodDelete {
			return http.StatusInternalServerError
		}
		return 0
	}
	if err := u.ProposeAffected(context.Background(), upEntry, "apps/tooling"); err == nil {
		t.Fatal("want an error")
	}
	if len(f.events) != 0 {
		t.Fatalf("something was written: %q", f.events)
	}
}

func TestUpkeepTwoAtOnceGiveOnePR(t *testing.T) {
	f, u := newUpRepo(t)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, ref := range []string{"apps/one", "apps/two"} {
		wg.Go(func() { errs[i] = u.ProposeAffected(context.Background(), upEntry, ref) })
	}
	wg.Wait()

	if errs[0] != nil || errs[1] != nil || len(f.prs) != 1 {
		t.Fatalf("errs %v, %d PRs: %q", errs, len(f.prs), f.events)
	}
	wantLines(t, f.prs[0], "apps/one", "apps/two")
	for _, ref := range []string{"apps/one", "apps/two"} {
		if !strings.Contains(f.files[upBranch][upEntry], ref) {
			t.Fatalf("entry lacks %s: %q", ref, f.files[upBranch][upEntry])
		}
	}
}

func TestUpkeepSkipsWhatTheBaseAlreadyLists(t *testing.T) {
	f, u := newUpRepo(t)
	propose(t, u, upEntry, "flux-system/source-controller")
	if len(f.events) != 0 {
		t.Fatalf("want no write, got %q", f.events)
	}
}

func TestUpkeepRejectsPathsAndRefsBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct{ entry, ref string }{
		{"../secrets.md", "apps/x"},
		{"incidents/../../x.md", "apps/x"},
		{"/incidents/x.md", "apps/x"},
		{"incidents/x.yaml", "apps/x"},
		{"index.md", "apps/x"},
		{"incidents/README.md", "apps/x"},
		{".github/workflows/x.md", "apps/x"},
		{"commons/incidents/x.md", "apps/x"},
		{"incidents/x.md?ref=other", "apps/x"},
		{"incidents/x-->.md", "apps/x"},
		{"incidents/absent.md", "apps/x"},
		{upEntry, "apps/x -->\n- evil"},
		{upEntry, "apps"},
		{upEntry, "apps/x`<!--"},
		{upEntry, "apps/" + strings.Repeat("a", 400)},
	} {
		f, u := newUpRepo(t)
		f.files["main"]["index.md"] = "---\ntype: Index\n---\n"
		f.files["main"]["incidents/README.md"] = upRaw
		f.files["main"]["commons/incidents/x.md"] = upRaw
		if err := u.ProposeAffected(context.Background(), tc.entry, tc.ref); err == nil {
			t.Errorf("%q %q: want an error", tc.entry, tc.ref)
		}
		if len(f.events) != 0 {
			t.Errorf("%q %q: wrote %q", tc.entry, tc.ref, f.events)
		}
	}
}

func TestUpkeepKeepsTheProposalWhenTheIndexFails(t *testing.T) {
	f, u := newUpRepo(t)
	f.files["main"]["index.md"] = upBlock
	f.fail = func(r *http.Request) int {
		if strings.HasSuffix(r.URL.Path, "/index.md") {
			return http.StatusInternalServerError
		}
		return 0
	}
	propose(t, u, upEntry, "apps/tooling")
	wantLines(t, f.prs[0], "apps/tooling")
}

// With no catalog to list, or one not loaded yet, rebuilding would empty the block.
func TestUpkeepLeavesTheGeneratedFilesWithoutACatalog(t *testing.T) {
	listed := strings.Replace(upBlock, "<!-- runlore:generated:end -->", "- [an entry](incidents/a.md)\n<!-- runlore:generated:end -->", 1)
	for name, entries := range map[string]func() []catalog.Entry{
		"no catalog":   nil,
		"empty":        func() []catalog.Entry { return nil },
		"commons only": func() []catalog.Entry { return []catalog.Entry{{Path: "commons/a.md", Title: "a", Commons: true}} },
	} {
		t.Run(name, func(t *testing.T) {
			f, u := newUpRepo(t)
			u.Entries = entries
			f.files["main"]["index.md"] = listed
			propose(t, u, upEntry, "apps/tooling")
			if got := f.files[upBranch]["index.md"]; got != listed {
				t.Fatalf("index.md = %q", got)
			}
		})
	}
}

// The index shows the entry as the PR leaves it, not as the loaded catalog last saw it.
func TestUpkeepIndexShowsTheBranchEdits(t *testing.T) {
	f, u := newUpRepo(t)
	f.files["main"]["index.md"] = upBlock
	f.openPR()
	f.files[upBranch][upEntry] = strings.Replace(upRaw, "it broke", "a human's better words", 1)

	propose(t, u, upEntry, "apps/tooling")

	if got := f.files[upBranch]["index.md"]; !strings.Contains(got, "a human's better words") {
		t.Fatalf("index.md = %q", got)
	}
}

// The commit landed and the description did not: the next sighting adds the marker, not a commit.
func TestUpkeepRepairsAMissingMarker(t *testing.T) {
	f, u := newUpRepo(t)
	pr := f.openPR()
	f.fail = func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			return http.StatusInternalServerError
		}
		return 0
	}
	if err := u.ProposeAffected(context.Background(), upEntry, "apps/tooling"); err == nil {
		t.Fatal("want an error")
	}
	f.fail, f.events = nil, nil

	propose(t, u, upEntry, "apps/tooling")

	wantLines(t, pr, "apps/tooling")
	if slices.Contains(f.events, "put "+upBranch+" "+upEntry) {
		t.Fatalf("committed twice: %q", f.events)
	}
}

// A PR whose labelling failed has no protection from the passes until it is labelled.
func TestUpkeepLabelsAnUnlabelledOpenPR(t *testing.T) {
	f, u := newUpRepo(t)
	pr := f.openPR()
	pr.labels = nil
	propose(t, u, upEntry, "apps/tooling")
	if !slices.Contains(pr.labels, "runlore") || !slices.Contains(pr.labels, "runlore-upkeep") {
		t.Fatalf("labels %v", pr.labels)
	}
}

// A refresh would force-push the branch, so RebuildEntryPR refuses it whoever asks.
func TestRebuildEntryPRRefusesTheUpkeepBranch(t *testing.T) {
	f, u := newUpRepo(t)
	f.openPR()
	mux := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/pulls/1" {
			_, _ = w.Write([]byte(`{"state":"open","head":{"ref":"runlore/kb-upkeep","sha":"abc","repo":{"full_name":"o/r"}}}`))
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	u.Client.baseURL = srv.URL
	err := u.Client.RebuildEntryPR(context.Background(), 1, "abc")
	if !errors.Is(err, providers.ErrNotRunLorePR) || len(f.events) != 0 {
		t.Fatalf("err = %v, writes %q", err, f.events)
	}
}
