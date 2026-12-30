// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

// writeKBFixture materializes a small OKF catalog: two entries whose lexical
// overlap with the test queries is deliberately asymmetric.
func writeKBFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ts := time.Now().Add(-12 * 24 * time.Hour).UTC().Format(time.RFC3339)
	entries := map[string]string{
		"incidents/crashloop-web.md": "---\ntype: Incident\ntitle: CrashLoop web ConfigMap truncated\ndescription: web pods crashloop after kustomize bump\nresource: apps/web\ntags: [runlore, incident]\ntimestamp: \"" + ts + "\"\n---\n## Cause\n\nConfigMap truncated\n\n## Resolution\n\nrevert the patch\n",
		"incidents/oom-worker.md":    "---\ntype: Incident\ntitle: OOM worker limits too low\ndescription: worker OOMKilled under load\nresource: apps/worker\n---\n## Cause\n\nlimits too low\n",
	}
	for path, content := range entries {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestKBSearchTable(t *testing.T) {
	dir := writeKBFixture(t)
	var out strings.Builder
	err := runKBSearch([]string{"--dir", dir, "crashloop", "web", "configmap"}, &out)
	if err != nil {
		t.Fatalf("runKBSearch: %v", err)
	}
	got := out.String()
	for _, want := range []string{"SCORE", "ENTRY", "TITLE", "RESOURCE", "LAST SEEN",
		"incidents/crashloop-web.md", "apps/web", "12d ago"} {
		if !strings.Contains(got, want) {
			t.Errorf("table missing %q:\n%s", want, got)
		}
	}
	// The lexically-distant entry may or may not appear, but the best match must
	// be the FIRST data row.
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) < 2 || !strings.Contains(lines[1], "crashloop-web") {
		t.Errorf("best hit is not the first row:\n%s", got)
	}
	// No RESOLVE column without --ledger.
	if strings.Contains(got, "RESOLVE") {
		t.Errorf("RESOLVE column must be absent without --ledger:\n%s", got)
	}
}

func TestKBSearchNoResultsIsError(t *testing.T) {
	dir := writeKBFixture(t)
	var out strings.Builder
	if err := runKBSearch([]string{"--dir", dir, "zzz-nothing-matches-this"}, &out); err == nil {
		t.Fatal("want error on zero hits (non-zero exit for scripting)")
	}
}

func TestKBSearchUsageErrors(t *testing.T) {
	var out strings.Builder
	if err := runKBSearch([]string{"--dir", t.TempDir()}, &out); err == nil {
		t.Fatal("want usage error when the query is empty")
	}
	if err := RunKB([]string{"frobnicate"}); err == nil {
		t.Fatal("want usage error on unknown subcommand")
	}
	if err := RunKB(nil); err == nil {
		t.Fatal("want usage error with no subcommand")
	}
}

func TestKBShow(t *testing.T) {
	dir := writeKBFixture(t)
	cases := []struct{ label, arg string }{
		{"exact path", "incidents/crashloop-web.md"},
		{"filename slug", "crashloop-web"},
		{"search fallback unique", "configmap truncated kustomize"},
	}
	for _, c := range cases {
		var out strings.Builder
		if err := runKBShow([]string{"--dir", dir, c.arg}, &out); err != nil {
			t.Fatalf("%s: runKBShow: %v", c.label, err)
		}
		got := out.String()
		for _, want := range []string{"CrashLoop web ConfigMap truncated", "type: Incident",
			"resource: apps/web", "## Cause", "revert the patch"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: output missing %q:\n%s", c.label, want, got)
			}
		}
	}
}

func TestKBShowNoMatchIsError(t *testing.T) {
	dir := writeKBFixture(t)
	var out strings.Builder
	if err := runKBShow([]string{"--dir", dir, "zzz-nothing"}, &out); err == nil {
		t.Fatal("want error when nothing matches")
	}
	if err := runKBShow([]string{"--dir", dir}, &out); err == nil {
		t.Fatal("want usage error when the entry argument is missing")
	}
}

func TestRelAge(t *testing.T) {
	now := time.Now()
	cases := []struct {
		ts   string
		want string
	}{
		{now.Add(-30 * time.Minute).Format(time.RFC3339), "30m ago"},
		{now.Add(-5 * time.Hour).Format(time.RFC3339), "5h ago"},
		{now.Add(-26 * time.Hour).Format(time.RFC3339), "1d ago"},
		{"", ""},           // hand-written entry without a timestamp
		{"not-a-date", ""}, // malformed
		{now.Add(time.Hour).Format(time.RFC3339), ""}, // future: clock skew, say nothing
	}
	for _, c := range cases {
		if got := relAge(c.ts); got != c.want {
			t.Errorf("relAge(%q) = %q, want %q", c.ts, got, c.want)
		}
	}
}

func TestKBSearchLedgerResolveColumn(t *testing.T) {
	dir := writeKBFixture(t)
	// Build a real ledger: the crashloop entry was recalled twice, resolved once.
	ledgerPath := filepath.Join(t.TempDir(), "outcomes.jsonl")
	l, err := outcome.New(ledgerPath)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	rv := true
	for _, fp := range []string{"a", "b"} {
		if err := l.Open(outcome.Event{
			Fingerprint: fp, Kind: "recall", Entry: "incidents/crashloop-web.md",
			Resolvable: &rv, At: time.Now().Add(-time.Hour),
		}); err != nil {
			t.Fatalf("seed open: %v", err)
		}
	}
	if _, _, err := l.Resolve("a", time.Now()); err != nil {
		t.Fatalf("seed resolve: %v", err)
	}

	var out strings.Builder
	if err := runKBSearch([]string{"--dir", dir, "--ledger", ledgerPath, "crashloop", "web"}, &out); err != nil {
		t.Fatalf("runKBSearch: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "RESOLVE") {
		t.Errorf("RESOLVE header missing:\n%s", got)
	}
	if !strings.Contains(got, "1/2") {
		t.Errorf("resolve-rate 1/2 missing:\n%s", got)
	}
}

func TestKBSearchJSON(t *testing.T) {
	dir := writeKBFixture(t)
	var out strings.Builder
	if err := runKBSearch([]string{"--dir", dir, "--json", "crashloop", "web"}, &out); err != nil {
		t.Fatalf("runKBSearch --json: %v", err)
	}
	var hits []struct {
		Path     string  `json:"path"`
		Type     string  `json:"type"`
		Title    string  `json:"title"`
		Resource string  `json:"resource"`
		Score    float64 `json:"score"`
		LastSeen string  `json:"last_seen"`
	}
	if err := json.Unmarshal([]byte(out.String()), &hits); err != nil {
		t.Fatalf("output is not a JSON array: %v\n%s", err, out.String())
	}
	if len(hits) == 0 || hits[0].Path != "incidents/crashloop-web.md" {
		t.Fatalf("unexpected hits: %+v", hits)
	}
	if hits[0].Score <= 0 || hits[0].Type != "Incident" || hits[0].Resource != "apps/web" {
		t.Errorf("hit fields not mapped: %+v", hits[0])
	}
}

// The usage strings promise query-first invocations; stdlib flag alone would
// silently swallow trailing flags into the query.
func TestKBSearchFlagsAfterQuery(t *testing.T) {
	dir := writeKBFixture(t)
	var out strings.Builder
	if err := runKBSearch([]string{"crashloop", "web", "--dir", dir}, &out); err != nil {
		t.Fatalf("flags after query must parse: %v", err)
	}
	if !strings.Contains(out.String(), "incidents/crashloop-web.md") {
		t.Errorf("expected hit missing:\n%s", out.String())
	}
}

func TestKBShowFlagsAfterArg(t *testing.T) {
	dir := writeKBFixture(t)
	var out strings.Builder
	if err := runKBShow([]string{"crashloop-web", "--dir", dir}, &out); err != nil {
		t.Fatalf("flags after arg must parse: %v", err)
	}
	if !strings.Contains(out.String(), "CrashLoop web ConfigMap truncated") {
		t.Errorf("expected entry missing:\n%s", out.String())
	}
}

func TestKBSearchLedgerMissingWarnsAndOmits(t *testing.T) {
	dir := writeKBFixture(t)
	missing := filepath.Join(t.TempDir(), "nope.jsonl")

	// The warning itself is exercised directly against ledgerCounts's warn
	// writer — the seam that keeps it off stdout/the JSON stream.
	var warn strings.Builder
	if counts := ledgerCounts(missing, &warn); counts != nil {
		t.Errorf("missing ledger must yield nil counts, got %+v", counts)
	}
	if !strings.Contains(warn.String(), "warning: ledger") {
		t.Errorf("missing warning line:\n%s", warn.String())
	}
	// Stat-before-open: the warning path must not have created the file.
	if _, err := os.Stat(missing); err == nil {
		t.Error("--ledger must never create the ledger file")
	}

	// Through the search path, stdout (w) carries ONLY the table — no warning
	// text mixed in; diagnostics go to stderr instead.
	var out strings.Builder
	if err := runKBSearch([]string{"--dir", dir, "--ledger", missing, "crashloop"}, &out); err != nil {
		t.Fatalf("a missing ledger must not fail the search: %v", err)
	}
	got := out.String()
	if strings.Contains(got, "warning:") {
		t.Errorf("stdout must not contain the ledger warning:\n%s", got)
	}
	if !strings.Contains(got, "SCORE") {
		t.Errorf("stdout must still contain the results table:\n%s", got)
	}

	// --json must be a clean stream: nothing before the opening bracket.
	var jsonOut strings.Builder
	if err := runKBSearch([]string{"--dir", dir, "--json", "--ledger", missing, "crashloop"}, &jsonOut); err != nil {
		t.Fatalf("--json with a missing ledger must not fail: %v", err)
	}
	jsonGot := jsonOut.String()
	if trimmed := strings.TrimLeft(jsonGot, " \t\n"); !strings.HasPrefix(trimmed, "[") {
		t.Errorf("--json output must start with '[' (no warning text mixed in):\n%s", jsonGot)
	}
	var hits []map[string]any
	if err := json.Unmarshal([]byte(jsonGot), &hits); err != nil {
		t.Fatalf("output is not a clean JSON array: %v\n%s", err, jsonGot)
	}
}

// The usage strings promise both orders around `--`; a literal `--` must stop
// flag parsing for good, so a query token that looks like a flag (e.g. "-k")
// stays a literal search term instead of colliding with -k/--json/etc.
func TestKBSearchDashDashTerminator(t *testing.T) {
	dir := writeKBFixture(t)

	var out strings.Builder
	if err := runKBSearch([]string{"--dir", dir, "--", "crashloop"}, &out); err != nil {
		t.Fatalf("post-`--` query must parse: %v", err)
	}
	if !strings.Contains(out.String(), "incidents/crashloop-web.md") {
		t.Errorf("expected hit missing:\n%s", out.String())
	}

	var out2 strings.Builder
	err := runKBSearch([]string{"--dir", dir, "--", "-k"}, &out2)
	if err == nil {
		t.Fatal("want the no-match error for literal query \"-k\", not a flag parse")
	}
	if !strings.Contains(err.Error(), `no entries match "-k"`) {
		t.Errorf("want the literal no-match error, got: %v", err)
	}
}

// findEntry must not silently guess between two entries sharing a basename —
// runKBShow should surface both candidates instead of picking the first one.
func TestKBShowAmbiguousBasename(t *testing.T) {
	dir := t.TempDir()
	entries := map[string]string{
		"incidents/foo.md": "---\ntype: Incident\ntitle: Foo from incidents\n---\nbody\n",
		"runbooks/foo.md":  "---\ntype: Runbook\ntitle: Foo from runbooks\n---\nbody\n",
	}
	for path, content := range entries {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	err := runKBShow([]string{"--dir", dir, "foo"}, &out)
	if err == nil {
		t.Fatal("want a disambiguation error for a duplicate basename")
	}
	for _, want := range []string{"incidents/foo.md", "runbooks/foo.md"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("candidates must list %q:\n%v", want, err)
		}
	}
}

// TestKBSearchReadsCommonsWithEmptyOwnCatalog is the regression this whole
// feature exists to prevent. The commons ships knowledge for operators who have
// curated NOTHING yet, so an empty own-catalog is its designed state — and
// `lore kb search` is the most natural way someone verifies it worked.
//
// loadKBCatalog used to call catalog.New(catalog.dir) directly, bypassing the
// commons wiring that BuildCatalog does. The CLI answered "catalog has no
// entries" while a fully-indexed commons root sat one directory over: the same
// two-hand-wired-paths divergence as #414, in a different file.
func TestKBSearchReadsCommonsWithEmptyOwnCatalog(t *testing.T) {
	own := t.TempDir() // deliberately empty — the day-one state
	commons := t.TempDir()
	writeEntryFile(t, commons, "playbooks/pod-unschedulable.md",
		"---\ntype: Playbook\ntitle: Pod stuck Pending, scheduler finds no node\n"+
			"description: FailedScheduling with insufficient cpu or an untolerated taint\n"+
			"tags: [scheduling, pending, FailedScheduling]\n---\n# Symptom\n\nPending with FailedScheduling.\n")

	cfg := filepath.Join(t.TempDir(), "runlore.yaml")
	if err := os.WriteFile(cfg, []byte(
		"catalog:\n  dir: "+own+"\n  commons:\n    url: https://github.com/Smana/runlore-kb-commons\n"+
			"    dir: "+commons+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := runKBSearch([]string{"--config", cfg, "pod", "pending", "FailedScheduling"}, &out); err != nil {
		t.Fatalf("search with an empty own-catalog must fall back to the commons, got: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "pod-unschedulable.md") {
		t.Errorf("commons entry not returned:\n%s", got)
	}
	// Provenance must be visible: a reader has to be able to tell shared knowledge
	// from their own at a glance, because the two warrant different trust.
	if !strings.Contains(got, "commons/") {
		t.Errorf("commons entries must be visibly marked as such in the ENTRY column:\n%s", got)
	}
}

// TestKBSearchExplicitDirIgnoresCommons: --dir is the escape hatch for pointing
// at an arbitrary checkout. Folding a configured commons into it would make the
// flag lie about what it read.
func TestKBSearchExplicitDirIgnoresCommons(t *testing.T) {
	own := writeKBFixture(t)
	commons := t.TempDir()
	writeEntryFile(t, commons, "playbooks/only-in-commons.md",
		"---\ntype: Playbook\ntitle: Crashloop web configmap generic playbook\n"+
			"description: crashloop web configmap\ntags: [crashloop]\n---\n# Symptom\n\ncrashloop web configmap\n")

	cfg := filepath.Join(t.TempDir(), "runlore.yaml")
	if err := os.WriteFile(cfg, []byte(
		"catalog:\n  dir: "+own+"\n  commons:\n    url: https://github.com/Smana/runlore-kb-commons\n"+
			"    dir: "+commons+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := runKBSearch([]string{"--config", cfg, "--dir", own, "crashloop", "web", "configmap"}, &out); err != nil {
		t.Fatalf("runKBSearch: %v", err)
	}
	if strings.Contains(out.String(), "only-in-commons") {
		t.Errorf("--dir must read exactly that directory, not a configured commons:\n%s", out.String())
	}
}

func writeEntryFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestKBServeDefaultAddrIsLoopback(t *testing.T) {
	if defaultKBServeAddr != "127.0.0.1:8081" {
		t.Fatalf("defaultKBServeAddr = %q, want 127.0.0.1:8081", defaultKBServeAddr)
	}
}

func TestKBServeServesCatalogAndLedger(t *testing.T) {
	dir := writeKBFixture(t)
	ledgerPath := filepath.Join(t.TempDir(), "outcomes.jsonl")
	l, err := outcome.New(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Open(outcome.Event{
		Fingerprint: "fp-serve-1",
		Kind:        "recall",
		Entry:       "incidents/crashloop-web.md",
		TriggerKey:  "tk-serve-1",
		At:          time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Resolve("fp-serve-1", time.Now()); err != nil {
		t.Fatal(err)
	}

	h, err := buildLocalKBServeHandler("runlore.yaml", dir, ledgerPath, &strings.Builder{})
	if err != nil {
		t.Fatalf("buildLocalKBServeHandler: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kb", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /kb = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"CrashLoop web ConfigMap truncated", "1/1"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /kb missing %q:\n%s", want, body)
		}
	}
}

func TestKBCmdJSONHasByCluster(t *testing.T) {
	hits := []catalog.ScoredEntry{
		{
			Entry: catalog.Entry{
				Path:  "incidents/crashloop-web.md",
				Type:  "Incident",
				Title: "CrashLoop web",
			},
			Score: 4.5,
		},
		{
			Entry: catalog.Entry{
				Path:  "incidents/oom-worker.md",
				Type:  "Incident",
				Title: "OOM worker",
			},
			Score: 2.0,
		},
		{
			Entry: catalog.Entry{
				Path:  "incidents/dns-timeout.md",
				Type:  "Incident",
				Title: "DNS timeout",
			},
			Score: 1.5,
		},
	}
	counts := map[string]outcome.Aggregate{
		"incidents/crashloop-web.md": {
			Recalls:  2,
			Resolved: 1,
			ByCluster: map[string]outcome.ClusterCounts{
				"prod-a": {Recalls: 1, Resolved: 1},
				"prod-b": {Recalls: 1, Resolved: 0},
			},
		},
		"incidents/oom-worker.md": {
			Recalls:   1,
			Resolved:  1,
			ByCluster: map[string]outcome.ClusterCounts{}, // empty map -> omitted
		},
		"incidents/dns-timeout.md": {
			Recalls:   1,
			Resolved:  0,
			ByCluster: nil, // nil map -> omitted
		},
	}

	var buf strings.Builder
	if err := writeHitsJSON(&buf, hits, counts); err != nil {
		t.Fatalf("writeHitsJSON: %v", err)
	}

	// Verify typed decoding for the populated entry.
	var decoded []kbHit
	if err := json.Unmarshal([]byte(buf.String()), &decoded); err != nil {
		t.Fatalf("unmarshal kbHit: %v\n%s", err, buf.String())
	}
	if len(decoded) != 3 {
		t.Fatalf("len(decoded) = %d, want 3", len(decoded))
	}
	wantByCluster := map[string]outcome.ClusterCounts{
		"prod-a": {Recalls: 1, Resolved: 1},
		"prod-b": {Recalls: 1, Resolved: 0},
	}
	if !maps.Equal(decoded[0].ByCluster, wantByCluster) {
		t.Fatalf("decoded[0].ByCluster = %+v, want %+v", decoded[0].ByCluster, wantByCluster)
	}

	// Verify raw JSON key presence/omission.
	var raw []map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	if _, ok := raw[0]["by_cluster"]; !ok {
		t.Fatalf("raw[0] missing by_cluster key:\n%s", buf.String())
	}
	if _, ok := raw[1]["by_cluster"]; ok {
		t.Errorf("raw[1] must omit by_cluster when empty:\n%s", buf.String())
	}
	if _, ok := raw[2]["by_cluster"]; ok {
		t.Errorf("raw[2] must omit by_cluster when nil:\n%s", buf.String())
	}
}

func TestOnInvestigationCompleteClusterStamping(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *config.Config
		wantStamped bool
	}{
		{
			name:        "nil config omits cluster and environment",
			cfg:         nil,
			wantStamped: false,
		},
		{
			name:        "single-cluster config omits cluster and environment",
			cfg:         &config.Config{},
			wantStamped: false,
		},
		{
			name: "multi-cluster config stamps cluster and environment",
			cfg: &config.Config{
				Clusters: config.Clusters{
					Registry: []config.ClusterEntry{{Name: "prod-a"}},
				},
			},
			wantStamped: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ledgerPath := filepath.Join(t.TempDir(), "outcomes.jsonl")
			ledger, err := outcome.New(ledgerPath)
			if err != nil {
				t.Fatalf("outcome.New: %v", err)
			}
			found := providers.Investigation{
				Title:         "web crashloop",
				Fingerprint:   "fp-1",
				Recalled:      true,
				RecalledEntry: "incidents/crashloop-web.md",
				Cluster:       "prod-a",
				Environment:   "prod",
			}
			onInvestigationCompleteWithConfig(
				context.Background(), tc.cfg, found, ledger, nil, nil,
				notify.NewMulti(discardLog()), nil, nil, nil, discardLog(),
			)

			rawBytes, err := os.ReadFile(ledgerPath)
			if err != nil {
				t.Fatalf("read ledger: %v", err)
			}
			var rawLine map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(string(rawBytes))), &rawLine); err != nil {
				t.Fatalf("unmarshal ledger line: %v\n%s", err, string(rawBytes))
			}

			counts, err := ledger.OpenCounts()
			if err != nil {
				t.Fatalf("OpenCounts: %v", err)
			}
			agg := counts["incidents/crashloop-web.md"]

			if !tc.wantStamped {
				if _, ok := rawLine["cluster"]; ok {
					t.Errorf("single-cluster open must omit cluster, got line: %s", string(rawBytes))
				}
				if _, ok := rawLine["environment"]; ok {
					t.Errorf("single-cluster open must omit environment, got line: %s", string(rawBytes))
				}
				if agg.ByCluster != nil {
					t.Errorf("single-cluster ByCluster = %+v, want nil", agg.ByCluster)
				}
				return
			}

			if got := rawLine["cluster"]; got != "prod-a" {
				t.Errorf("cluster = %v, want prod-a (line: %s)", got, string(rawBytes))
			}
			if got := rawLine["environment"]; got != "prod" {
				t.Errorf("environment = %v, want prod (line: %s)", got, string(rawBytes))
			}
			wantByCluster := map[string]outcome.ClusterCounts{
				"prod-a": {Recalls: 1, Resolved: 0},
			}
			if !maps.Equal(agg.ByCluster, wantByCluster) {
				t.Errorf("ByCluster = %+v, want %+v", agg.ByCluster, wantByCluster)
			}
		})
	}
}
