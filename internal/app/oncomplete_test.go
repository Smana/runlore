// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/factory"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

// captureNotifier records the last Investigation it was asked to deliver, so a
// test can assert what the post-investigation pipeline stamped onto it.
type captureNotifier struct{ got providers.Investigation }

func (c *captureNotifier) Deliver(_ context.Context, inv providers.Investigation) error {
	c.got = inv
	return nil
}

// stubCurator stands in for *curator.Curator: it always "opens" the same KB link,
// so the test can prove the outcome open records the URL curate produced (i.e. that
// curate runs BEFORE the ledger open).
type stubCurator struct{ url string }

func (s stubCurator) Curate(context.Context, providers.Investigation) (providers.Ref, error) {
	return providers.Ref{URL: s.url}, nil
}

// failingCurator stands in for a curator whose forge write was ATTEMPTED and failed —
// the branch stubCurator can never reach. Both are needed: the fix for #506 turns on
// telling a failed write apart from a skipped one, and a stub that only ever succeeds
// leaves the whole distinction untested.
type failingCurator struct{ err error }

func (c failingCurator) Curate(context.Context, providers.Investigation) (providers.Ref, error) {
	return providers.Ref{}, c.err
}

// openLine is the subset of a ledger open event the recurrence pointers read back.
type openLine struct {
	Event      string    `json:"event"`
	TriggerKey string    `json:"trigger_key"`
	CuratedURL string    `json:"curated_url"`
	Verdict    string    `json:"verdict"`
	At         time.Time `json:"at"`
	StartedAt  time.Time `json:"started_at"`
}

// lastOpen scans the JSONL ledger file and returns the last "open" event.
func lastOpen(t *testing.T, path string) openLine {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open ledger file: %v", err)
	}
	defer func() { _ = f.Close() }()
	var last openLine
	found := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e openLine
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("decode ledger line: %v", err)
		}
		if e.Event == "open" {
			last, found = e, true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan ledger file: %v", err)
	}
	if !found {
		t.Fatal("no open event in ledger file")
	}
	return last
}

// TestOnCompleteStampsRecurrenceAndPersistsOpen pins the reordered pipeline: a
// TriggerKey seen once before must deliver Occurrences==2 with the prior KB link,
// and the freshly appended open must carry this run's TriggerKey + the KB link that
// curate produced (proving curate precedes the ledger open).
func TestOnCompleteStampsRecurrenceAndPersistsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	// Pre-seed one prior open for TriggerKey "k" with its KB link, 4h ago.
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fp0",
		TriggerKey:  "k",
		CuratedURL:  "https://kb/prev",
		At:          time.Now().Add(-4 * time.Hour),
	}); err != nil {
		t.Fatalf("seed open: %v", err)
	}

	sink := &captureNotifier{}
	notifier := notify.NewMulti(discardLog(), sink)
	cur := stubCurator{url: "https://kb/new"}

	found := providers.Investigation{
		Title:       "disk pressure",
		Fingerprint: "fp1",
		TriggerKey:  "k",
		Verdict:     providers.VerdictActionRequired,
	}
	onInvestigationComplete(context.Background(), found, ledger, nil, cur, notifier, nil, nil, nil, discardLog())

	// Delivered investigation carries the recurrence facts queried BEFORE this open.
	if sink.got.Occurrences != 2 {
		t.Errorf("delivered Occurrences = %d, want 2", sink.got.Occurrences)
	}
	if sink.got.PrevCuratedURL != "https://kb/prev" {
		t.Errorf("delivered PrevCuratedURL = %q, want %q", sink.got.PrevCuratedURL, "https://kb/prev")
	}
	if sink.got.LastOccurrence.IsZero() {
		t.Error("delivered LastOccurrence is zero, want the prior occurrence time")
	}
	if sink.got.CuratedURL != "https://kb/new" {
		t.Errorf("delivered CuratedURL = %q, want %q", sink.got.CuratedURL, "https://kb/new")
	}

	// The newly appended open durably records this run's trigger key + fresh KB link.
	last := lastOpen(t, path)
	if last.TriggerKey != "k" {
		t.Errorf("last open TriggerKey = %q, want %q", last.TriggerKey, "k")
	}
	if last.CuratedURL != "https://kb/new" {
		t.Errorf("last open CuratedURL = %q, want %q", last.CuratedURL, "https://kb/new")
	}
	if last.Verdict != string(providers.VerdictActionRequired) {
		t.Errorf("last open Verdict = %q, want %q", last.Verdict, providers.VerdictActionRequired)
	}
}

// TestOnCompleteCarriesCurateFailureToDelivery pins the WIRING #506's fix depends on,
// which nothing asserted: that the error branch stamps the reason onto the delivered
// investigation, and — the half that gives the field its meaning — that the success
// branch leaves it empty.
//
// Without the second assertion the field could be set unconditionally and every card
// would warn about a write that in fact landed, which is a worse failure than the
// silence it replaces: an operator who learns to ignore the warning has lost the signal
// permanently.
func TestOnCompleteCarriesCurateFailureToDelivery(t *testing.T) {
	newLedger := func(t *testing.T) *outcome.Ledger {
		t.Helper()
		l, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
		if err != nil {
			t.Fatalf("new ledger: %v", err)
		}
		return l
	}
	found := providers.Investigation{Title: "disk pressure", Fingerprint: "fp1", TriggerKey: "k"}

	t.Run("failed write is carried to the sink", func(t *testing.T) {
		sink := &captureNotifier{}
		cur := failingCurator{err: errors.New(
			"open PR: github GET /repos/o/kb/git/ref/heads/main: status 403: Resource not accessible by integration")}
		onInvestigationComplete(context.Background(), found, newLedger(t), nil, cur,
			notify.NewMulti(discardLog(), sink), nil, nil, nil, discardLog())

		if sink.got.CurateError == "" {
			t.Fatal("a failed curate write reached delivery with no reason: the card cannot " +
				"tell it apart from a write that was never attempted")
		}
		if !strings.Contains(sink.got.CurateError, "403") {
			t.Errorf("delivered CurateError = %q, want the forge's own reason", sink.got.CurateError)
		}
		// A failure must never also claim a link — the two are mutually exclusive states.
		if sink.got.CuratedURL != "" {
			t.Errorf("delivered CuratedURL = %q after a failed write, want empty", sink.got.CuratedURL)
		}
	})

	t.Run("successful write leaves it empty", func(t *testing.T) {
		sink := &captureNotifier{}
		onInvestigationComplete(context.Background(), found, newLedger(t), nil,
			stubCurator{url: "https://kb/new"}, notify.NewMulti(discardLog(), sink),
			nil, nil, nil, discardLog())

		if sink.got.CurateError != "" {
			t.Errorf("delivered CurateError = %q after a SUCCESSFUL write: the card would warn "+
				"about a write that landed", sink.got.CurateError)
		}
		if sink.got.CuratedURL != "https://kb/new" {
			t.Errorf("delivered CuratedURL = %q, want the link curate produced", sink.got.CuratedURL)
		}
	})
}

// TestOnCompleteRedactsTheCurateError pins the one thing this assignment does that no
// other field on the delivered Investigation does: it runs AFTER the single egress
// chokepoint.
//
// investigate.LoopInvestigator.deliver calls redactInvestigation and THEN OnComplete, so
// a string stamped on here has already missed it — silently giving CurateError the
// treatment of a redactionSkipField entry without being on that list, and falsifying
// notify/templated's "the Investigation is already secret-redacted before any notifier
// runs". No sink leaks it today only because each one redacts again at render; the leak
// arrives the moment anyone adds curate_error to notify.Payload, which is the natural
// answer to #506's second ask.
//
// The same redaction covers the log line, which until now wrote the raw forge body —
// credential included — into whatever aggregator collects RunLore's logs.
func TestOnCompleteRedactsTheCurateError(t *testing.T) {
	const token = "ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"
	ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))

	sink := &captureNotifier{}
	cur := failingCurator{err: fmt.Errorf("open PR: bad credentials %s", token)}
	onInvestigationComplete(context.Background(),
		providers.Investigation{Title: "t", Fingerprint: "fp1", TriggerKey: "k"},
		ledger, nil, cur, notify.NewMulti(discardLog(), sink), nil, nil, nil, log)

	if strings.Contains(sink.got.CurateError, token) {
		t.Errorf("CurateError reached the notifier unredacted — it is stamped AFTER "+
			"redactInvestigation, so nothing else will scrub it: %q", sink.got.CurateError)
	}
	if strings.Contains(logs.String(), token) {
		t.Errorf("the raw forge body, credential and all, was written to the log store:\n%s", logs.String())
	}
}

// TestOnCompleteCountsOneOccurrencePerInvestigation pins the coalesced-batch fix: an
// investigation carrying N constituent fingerprints records N per-fingerprint opens
// (for resolve-webhook pairing), but must contribute exactly ONE TriggerKey
// occurrence — not N. Otherwise a single investigation of a coalesced batch would
// inflate Occurrences by N and the recurrence line would over-count.
func TestOnCompleteCountsOneOccurrencePerInvestigation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}

	sink := &captureNotifier{}
	notifier := notify.NewMulti(discardLog(), sink)

	found := providers.Investigation{
		Title:        "coalesced batch",
		Fingerprints: []string{"f1", "f2", "f3"},
		TriggerKey:   "k",
	}
	onInvestigationComplete(context.Background(), found, ledger, nil, nil, notifier, nil, nil, nil, discardLog())

	// One investigation ⇒ exactly one TriggerKey occurrence, despite 3 opens.
	if n, _, _ := ledger.Occurrences("k"); n != 1 {
		t.Errorf("Occurrences(k) = %d, want 1 (one investigation, not per-fingerprint)", n)
	}
	if sink.got.Occurrences != 1 {
		t.Errorf("delivered Occurrences = %d, want 1 (first occurrence)", sink.got.Occurrences)
	}

	// A second investigation of the same key bumps the count to exactly 2.
	onInvestigationComplete(context.Background(), found, ledger, nil, nil, notifier, nil, nil, nil, discardLog())
	if n, _, _ := ledger.Occurrences("k"); n != 2 {
		t.Errorf("Occurrences(k) after 2nd run = %d, want 2", n)
	}
	if sink.got.Occurrences != 2 {
		t.Errorf("delivered Occurrences on 2nd run = %d, want 2", sink.got.Occurrences)
	}
}

// TestOnCompleteRecordsGitOpsIncident pins Defect 1's fix: a GitOps-failure incident
// (no external alert fingerprint, only a derived gitops:<hash> id) must record an
// outcome open and show up in Occurrences and Episodes — previously the open-emission
// guard skipped it entirely, so pure-GitOps patterns were invisible to the loop.
func TestOnCompleteRecordsGitOpsIncident(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	sink := &captureNotifier{}
	notifier := notify.NewMulti(discardLog(), sink)

	// What FromFailureEvent+the loop produce for a GitOps failure: a synthetic
	// fingerprint and a trigger key, no Alertmanager id.
	fp := outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, "argocd/airflow:Degraded")
	found := providers.Investigation{
		Title:        "airflow Degraded",
		Fingerprint:  fp,
		Fingerprints: []string{fp},
		TriggerKey:   "argocd/airflow:Degraded",
	}
	onInvestigationComplete(context.Background(), found, ledger, nil, nil, notifier, nil, nil, nil, discardLog())

	// The GitOps incident is now captured: an open was recorded (Occurrences ≥ 1) ...
	if n, _, _ := ledger.Occurrences("argocd/airflow:Degraded"); n != 1 {
		t.Fatalf("GitOps incident must record one occurrence, got %d", n)
	}
	// ... and appears in Episodes (so the Phase-2 Recurrence pass can see it).
	eps, err := ledger.Episodes()
	if err != nil {
		t.Fatalf("Episodes: %v", err)
	}
	if len(eps) != 1 || eps[0].Title != "airflow Degraded" {
		t.Fatalf("GitOps open must appear as one episode, got %+v", eps)
	}
}

// TestOnCompleteGitOpsRecallNotCountedTowardDecay pins Defect 2 at the emission site:
// a RECALL open for a GitOps incident (synthetic fingerprint, no resolve channel) is
// marked non-resolvable, so it does NOT increment the entry's Recalls (which could
// otherwise never be balanced by a Resolved and would decay a correct entry forever) —
// while an equivalent Alertmanager recall (real fingerprint) does count.
func TestOnCompleteGitOpsRecallNotCountedTowardDecay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	notifier := notify.NewMulti(discardLog(), &captureNotifier{})

	gitopsFP := outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, "argocd/airflow:Degraded")
	gitops := providers.Investigation{
		Title:         "airflow Degraded",
		Fingerprint:   gitopsFP,
		Fingerprints:  []string{gitopsFP},
		TriggerKey:    "argocd/airflow:Degraded",
		Recalled:      true,
		RecalledEntry: "airflow.md",
	}
	onInvestigationComplete(context.Background(), gitops, ledger, nil, nil, notifier, nil, nil, nil, discardLog())

	if c, _ := ledger.OpenCounts(); c["airflow.md"].Recalls != 0 {
		t.Fatalf("a non-resolvable GitOps recall must not count toward Recalls, got %+v", c["airflow.md"])
	}

	// An Alertmanager recall of a different entry (real fingerprint) DOES count.
	alert := providers.Investigation{
		Title:         "harbor down",
		Fingerprint:   "a1b2c3d4",
		Fingerprints:  []string{"a1b2c3d4"},
		Recalled:      true,
		RecalledEntry: "harbor.md",
	}
	onInvestigationComplete(context.Background(), alert, ledger, nil, nil, notifier, nil, nil, nil, discardLog())
	if c, _ := ledger.OpenCounts(); c["harbor.md"].Recalls != 1 {
		t.Fatalf("a resolvable Alertmanager recall must count toward Recalls, got %+v", c["harbor.md"])
	}
}

// fakePrior stubs the catalog's exact-identity lookup so the completion
// pipeline can be tested without building a bleve index.
type fakePrior struct {
	e  catalog.Entry
	ok bool
}

func (f fakePrior) FindFingerprint(string) (catalog.Entry, bool) { return f.e, f.ok }

// TestOnCompleteStampsPriorKnowledge: a recurring fresh investigation whose
// merged KB entry is findable by dup-fingerprint must deliver Prior with the
// entry's Cause/Resolution excerpts and its recall track record.
func TestOnCompleteStampsPriorKnowledge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	// Prior open for the same trigger key ⇒ this run is occurrence #2.
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fp0", TriggerKey: "k", CuratedURL: "https://kb/prev",
		At: time.Now().Add(-4 * time.Hour),
	}); err != nil {
		t.Fatalf("seed open: %v", err)
	}
	// Track record for the merged entry: one resolvable recall that resolved.
	rv := true
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fpr", Kind: "recall", Entry: "incidents/e.md",
		Resolvable: &rv, At: time.Now().Add(-3 * time.Hour),
	}); err != nil {
		t.Fatalf("seed recall open: %v", err)
	}
	if _, _, err := ledger.Resolve("fpr", time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatalf("seed resolve: %v", err)
	}

	entry := catalog.Entry{
		Path: "incidents/e.md",
		Body: "## Cause\n\n1. **bad kustomize bump** (85%)\n\n## Resolution\n\n- revert and pin 5.3.2\n",
	}
	sink := &captureNotifier{}
	notifier := notify.NewMulti(discardLog(), sink)
	found := providers.Investigation{Title: "disk pressure", Fingerprint: "fp1", TriggerKey: "k"}
	onInvestigationComplete(context.Background(), found, ledger, fakePrior{e: entry, ok: true}, nil, notifier, nil, nil, nil, discardLog())

	p := sink.got.Prior
	if p == nil {
		t.Fatal("Prior not stamped on a recurring fresh investigation")
	}
	if p.Cause != "1. bad kustomize bump (85%)" {
		t.Errorf("Prior.Cause = %q", p.Cause)
	}
	if p.Resolution != "- revert and pin 5.3.2" {
		t.Errorf("Prior.Resolution = %q", p.Resolution)
	}
	if p.EntryPath != "incidents/e.md" {
		t.Errorf("Prior.EntryPath = %q", p.EntryPath)
	}
	if p.Recalls != 1 || p.Resolved != 1 {
		t.Errorf("Prior track record = %d/%d, want 1/1", p.Resolved, p.Recalls)
	}
}

// Recalled investigations must NOT get Prior (the recalled entry IS the
// delivered answer), and a first sighting or a fingerprint miss leaves it nil.
func TestOnCompletePriorKnowledgeSkips(t *testing.T) {
	entry := catalog.Entry{Path: "incidents/e.md", Body: "## Cause\n\nc\n\n## Resolution\n\nr\n"}
	cases := []struct {
		label    string
		seed     bool // seed a prior open (⇒ Occurrences 2)
		recalled bool
		found    bool // FindFingerprint hit
	}{
		{"recall path", true, true, true},
		{"first sighting", false, false, true},
		{"no merged entry", true, false, false},
	}
	for _, c := range cases {
		path := filepath.Join(t.TempDir(), "outcomes.jsonl")
		ledger, err := outcome.New(path)
		if err != nil {
			t.Fatalf("%s: new ledger: %v", c.label, err)
		}
		if c.seed {
			if err := ledger.Open(outcome.Event{Fingerprint: "fp0", TriggerKey: "k", At: time.Now().Add(-time.Hour)}); err != nil {
				t.Fatalf("%s: seed: %v", c.label, err)
			}
		}
		sink := &captureNotifier{}
		notifier := notify.NewMulti(discardLog(), sink)
		found := providers.Investigation{Title: "t", Fingerprint: "fp1", TriggerKey: "k", Recalled: c.recalled}
		onInvestigationComplete(context.Background(), found, ledger, fakePrior{e: entry, ok: c.found}, nil, notifier, nil, nil, nil, discardLog())
		if sink.got.Prior != nil {
			t.Errorf("%s: Prior = %+v, want nil", c.label, sink.got.Prior)
		}
	}
}

// TestOnCompleteRecordsInvestigationStartTime pins the plumbing that makes
// resolve-before-open pairing exact, end to end.
//
// The ledger open is stamped at investigation COMPLETION, so it cannot by itself say
// when the run began — yet that start time is precisely what separates a resolve that
// landed WHILE this investigation ran (legitimate: the incident cleared mid-run, so its
// webhook beat the open to the ledger) from one that predates it entirely (a bygone,
// uninvestigated episode of the same fingerprint, which must never credit Resolved).
// The gap is not small: a request waits behind debounce, coalescing, the single
// sequential worker and rate-limit backoff before the loop even starts.
//
// So the completion pipeline must carry the loop's start time onto the open. This test
// proves both that it is persisted (started_at on the JSONL line) and that it actually
// governs the credit — the outcome ledger is what the learning loop trusts.
func TestOnCompleteRecordsInvestigationStartTime(t *testing.T) {
	started := time.Now().Add(-90 * time.Minute) // a long/queued investigation
	for _, tc := range []struct {
		label        string
		resolvedAt   time.Time
		wantResolved int
	}{
		// Cleared mid-investigation: the resolve is buffered, then pairs with this open.
		{"resolve lands during the investigation", started.Add(time.Minute), 1},
		// Self-resolved before the run began (e.g. while still queued): must not credit.
		{"resolve predates the investigation", started.Add(-time.Minute), 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "outcomes.jsonl")
			ledger, err := outcome.New(path)
			if err != nil {
				t.Fatalf("new ledger: %v", err)
			}
			notifier := notify.NewMulti(discardLog(), &captureNotifier{})

			// The resolve webhook arrives before the open is recorded ⇒ buffered.
			if _, _, err := ledger.Resolve("f1", tc.resolvedAt); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			found := providers.Investigation{
				Title:                  "recalled incident",
				Fingerprint:            "f1",
				Fingerprints:           []string{"f1"},
				TriggerKey:             "k",
				Recalled:               true,
				RecalledEntry:          "x.md",
				InvestigationStartedAt: started,
			}
			onInvestigationComplete(context.Background(), found, ledger, nil, nil, notifier, nil, nil, nil, discardLog())

			// The start time must reach the durable open — without it the ledger falls back
			// to the legacy age bound and this pairing decision silently changes.
			line := lastOpen(t, path)
			if !line.StartedAt.Equal(started) {
				t.Fatalf("open must persist started_at: got %v, want %v", line.StartedAt, started)
			}
			if !line.At.After(line.StartedAt) {
				t.Fatalf("open is stamped at completion, so at (%v) must follow started_at (%v)", line.At, line.StartedAt)
			}

			counts, err := ledger.OpenCounts()
			if err != nil {
				t.Fatalf("OpenCounts: %v", err)
			}
			if got := counts["x.md"]; got.Recalls != 1 || got.Resolved != tc.wantResolved {
				t.Fatalf("want recalls=1 resolved=%d, got recalls=%d resolved=%d",
					tc.wantResolved, got.Recalls, got.Resolved)
			}
		})
	}
}

// TestOnCompleteRedactsPriorKnowledge pins the second field stamped past the single
// egress chokepoint, alongside CurateError above.
//
// investigate.LoopInvestigator.deliver calls redactInvestigation and THEN OnComplete,
// so found.Prior — built here from a merged KB entry's Cause/Resolution sections —
// has already missed it. Those sections are a KB body: whatever the investigation
// wrote plus whatever a human edited in during review, and a pasted controller log
// or a kubectl transcript in either one carries whatever it carried. Chat scrubs the
// SAME excerpt (thread.chatSafe on catalog.Entry.Section), so the two egress paths
// disagreed; the webhook is the one that lost, since notify.NewPayload copies Cause
// and Resolution straight into PriorPayload's JSON under a comment promising an
// "(already-redacted) Investigation".
func TestOnCompleteRedactsPriorKnowledge(t *testing.T) {
	const token = "ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	// A prior open for the same trigger key makes this run occurrence #2, which is
	// the only condition under which Prior is stamped from the catalog.
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fp0", TriggerKey: "k", At: time.Now().Add(-4 * time.Hour),
	}); err != nil {
		t.Fatalf("seed open: %v", err)
	}

	entry := catalog.Entry{
		Path: "incidents/e.md",
		Body: "## Cause\n\nregistry auth failed with token " + token +
			"\n\n## Resolution\n\nrotate it and re-apply with password=hunter2horse\n",
	}
	sink := &captureNotifier{}
	onInvestigationComplete(context.Background(),
		providers.Investigation{Title: "t", Fingerprint: "fp1", TriggerKey: "k"},
		ledger, fakePrior{e: entry, ok: true}, nil, notify.NewMulti(discardLog(), sink),
		nil, nil, nil, discardLog())

	p := sink.got.Prior
	if p == nil {
		t.Fatal("Prior not stamped on a recurring fresh investigation")
	}
	if strings.Contains(p.Cause, token) {
		t.Errorf("Prior.Cause reached the notifier unredacted — it is stamped AFTER "+
			"redactInvestigation, so nothing else will scrub it: %q", p.Cause)
	}
	if strings.Contains(p.Resolution, "hunter2horse") {
		t.Errorf("Prior.Resolution reached the notifier unredacted — it is stamped AFTER "+
			"redactInvestigation, so nothing else will scrub it: %q", p.Resolution)
	}
	// The excerpt must still be an excerpt: masking the secret is not licence to drop
	// the sentence the on-call reads instead of clicking through to the forge.
	if !strings.Contains(p.Cause, "registry auth failed") {
		t.Errorf("Prior.Cause lost its non-secret text: %q", p.Cause)
	}
	if !strings.Contains(p.Resolution, "rotate it and re-apply") {
		t.Errorf("Prior.Resolution lost its non-secret text: %q", p.Resolution)
	}
	// EntryPath is a catalog path (a redactionSkipField entry inside the loop) and must
	// stay verbatim, or the notification's link to the merged entry breaks.
	if p.EntryPath != "incidents/e.md" {
		t.Errorf("Prior.EntryPath = %q, want the catalog path verbatim", p.EntryPath)
	}
}

// TestPriorPayloadCarriesNoSecret is the same fact asserted at the sink that actually
// serialises it. notify.NewPayload's doc calls its input an "(already-redacted)
// Investigation" and copies Prior.Cause/Resolution verbatim into JSON: unlike the
// Slack and Matrix renderers there is no second redaction pass at render, so the
// webhook body is the exact place an unscrubbed Prior escapes the process.
func TestPriorPayloadCarriesNoSecret(t *testing.T) {
	const token = "ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fp0", TriggerKey: "k", At: time.Now().Add(-4 * time.Hour),
	}); err != nil {
		t.Fatalf("seed open: %v", err)
	}
	entry := catalog.Entry{
		Path: "incidents/e.md",
		Body: "## Cause\n\ntoken " + token + " expired\n\n## Resolution\n\nrotate\n",
	}
	sink := &captureNotifier{}
	onInvestigationComplete(context.Background(),
		providers.Investigation{Title: "t", Fingerprint: "fp1", TriggerKey: "k"},
		ledger, fakePrior{e: entry, ok: true}, nil, notify.NewMulti(discardLog(), sink),
		nil, nil, nil, discardLog())

	body, err := json.Marshal(notify.NewPayload(sink.got))
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if strings.Contains(string(body), token) {
		t.Errorf("the webhook JSON carries a credential verbatim:\n%s", body)
	}
}

// failingExec stands in for a cluster executor whose write was rejected by the
// apiserver, so the test can reach Auto's FAILED annotation — the only branch that
// splices an externally-supplied string into a delivered Action.Description.
type failingExec struct{ err error }

func (f failingExec) Execute(context.Context, providers.Action) error { return f.err }

// TestOnCompleteDeliversNothingUnredacted is the guard that the post-chokepoint leaks
// have so far each lacked.
//
// investigate.redactInvestigation is called by LoopInvestigator.deliver BEFORE
// OnComplete, so every string this pipeline stamps afterwards is past the single
// egress chokepoint and will never be scrubbed by it. investigate's own reflection
// guard cannot see any of this: it tests the redactor, which has already run by the
// time this function starts. So both known leaks (CurateError, then Prior) were found
// by a human reading the ordering — which is not a control.
//
// This closes that: it feeds a secret in at EVERY external seam the pipeline reads
// from — the curator's error, the merged KB entry's body, the executor's error — then
// reflectively walks the Investigation actually handed to the notifier and fails if
// the secret is anywhere in it. A future field stamped here from an external source
// fails this test on the day it is added, without anyone re-deriving the ordering.
func TestOnCompleteDeliversNothingUnredacted(t *testing.T) {
	const marker = "hunter2horse"
	secret := "password=" + marker

	dir := t.TempDir()
	ledger, err := outcome.New(filepath.Join(dir, "outcomes.jsonl"))
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	// A prior open makes this occurrence #2, the only state in which Prior is stamped.
	if err := ledger.Open(outcome.Event{
		Fingerprint: "fp0", TriggerKey: "k", CuratedURL: "https://kb/prev",
		At: time.Now().Add(-4 * time.Hour),
	}); err != nil {
		t.Fatalf("seed open: %v", err)
	}

	// Seam 1: the merged KB entry's body — free text a human edited during review.
	entry := catalog.Entry{
		Path: "incidents/e.md",
		Body: "## Cause\n\ncause " + secret + "\n\n## Resolution\n\nresolution " + secret + "\n",
	}
	// Seam 2: the forge's own error body, which carries whatever it carries.
	cur := failingCurator{err: fmt.Errorf("open PR: %s", secret)}
	// Seam 3: the apiserver's rejection of an auto-executed remediation.
	auto := action.NewAuto(
		failingExec{err: fmt.Errorf("patch rejected: %s", secret)},
		config.AutoPolicy{MinConfidence: 0.5},
		action.New(config.ActionPolicy{
			Mode:  config.ActionAuto,
			Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}},
		}),
		nil, discardLog(),
	)
	auto.Resume() // NewAuto starts paused (fail closed)

	// The investigation itself arrives CLEAN: it has been through the chokepoint, so
	// anything secret-shaped in the delivered result came from a seam above.
	found := providers.Investigation{
		Title: "disk pressure", Fingerprint: "fp1", TriggerKey: "k", Confidence: 0.9, ActionConfidence: 0.9,
		Actions: []providers.Action{{
			Name: "suspend web", Description: "suspend the Kustomization", Op: "suspend",
			Reversible: true,
			Target:     providers.Workload{Kind: "Kustomization", Name: "web", Namespace: "apps"},
		}},
	}
	sink := &captureNotifier{}
	onInvestigationComplete(context.Background(), found, ledger, fakePrior{e: entry, ok: true},
		cur, notify.NewMulti(discardLog(), sink), auto, nil, nil, discardLog())

	// Every seam must actually have fired, or the walk below proves nothing.
	if sink.got.Prior == nil {
		t.Fatal("Prior was not stamped — the KB seam never fired, so this guard is vacuous")
	}
	if sink.got.CurateError == "" {
		t.Fatal("CurateError was not stamped — the curator seam never fired, so this guard is vacuous")
	}
	if len(sink.got.Actions) != 1 || !strings.Contains(sink.got.Actions[0].Description, "auto: FAILED") {
		t.Fatalf("the executor seam never fired, so this guard is vacuous: %+v", sink.got.Actions)
	}

	for path, val := range reachableStrings(sink.got) {
		if strings.Contains(val, marker) {
			t.Errorf("%s reached the notifier with a secret the egress chokepoint never saw: %q\n"+
				"It is stamped by onInvestigationComplete, which runs AFTER "+
				"investigate.redactInvestigation — redact it at its assignment, as CurateError "+
				"and Prior are.", path, val)
		}
	}
}

// reachableStrings collects every exported string reachable from inv, keyed by its
// full field path. Deliberately total: this pipeline's whole failure mode is a field
// nobody thought to check, so the walk prunes nothing.
func reachableStrings(inv providers.Investigation) map[string]string {
	out := map[string]string{}
	var walk func(path string, v reflect.Value)
	walk = func(path string, v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			out[path] = v.String()
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(path, v.Elem())
			}
		case reflect.Struct:
			tp := v.Type()
			for i := 0; i < v.NumField(); i++ {
				if tp.Field(i).PkgPath != "" {
					continue
				}
				walk(path+"."+tp.Field(i).Name, v.Field(i))
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				walk(path, v.Index(i))
			}
		case reflect.Map:
			for _, k := range v.MapKeys() {
				walk(path, v.MapIndex(k))
			}
		}
	}
	walk("Investigation", reflect.ValueOf(inv))
	return out
}

// countingCurator stands in for the curator under a Curation: it must never be called while the
// entry is held.
type countingCurator struct{ calls int }

func (c *countingCurator) Curate(context.Context, providers.Investigation) (providers.Ref, error) {
	c.calls++
	return providers.Ref{URL: "https://kb/should-not-open"}, nil
}

func (c *countingCurator) MeetsBar(providers.Investigation) bool { return true }

// openEvent is the subset of an open event the wiring tests read back.
type openEvent struct {
	Event      string `json:"event"`
	CuratedURL string `json:"curated_url"`
	Tokens     int    `json:"tokens"`
}

// openEvents returns every open event of the ledger file, in order.
func openEvents(t *testing.T, path string) []openEvent {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []openEvent
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var e openEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		if e.Event == "open" {
			out = append(out, e)
		}
	}
	return out
}

// TestOnCompleteWithCurationFilesOnceAndDraftsNothing: with a Curation in the curator's place the
// factory is asked once for the key, the open carries no KB link, and the curator is never called.
func TestOnCompleteWithCurationFilesOnceAndDraftsNothing(t *testing.T) {
	var tasks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/v2/token":
			_, _ = w.Write([]byte(`{"access_token":"t","expires_in":3600}`))
		case "/v1/tasks":
			tasks.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"task":"abcdefgh","room":"abcdefgh","issue":42}`))
		}
	}))
	t.Cleanup(srv.Close)
	env := map[string]string{"ID": "runlore", "SECRET": "s", "PROJ": "p"}
	client := factory.NewClient(config.Factory{URL: srv.URL, TokenURL: srv.URL + "/oauth/v2/token", ClientIDEnv: "ID",
		ClientSecretEnv: "SECRET", ProjectIDEnv: "PROJ", Repository: "Smana/cloud-native-ref", MaxCostUSD: 2}, // pragma: allowlist secret
		func(k string) string { return env[k] }, srv.Client(), time.Now)
	dir := t.TempDir()
	fl, err := factory.OpenLedger(filepath.Join(dir, "factory.jsonl"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "outcomes.jsonl")
	ledger, err := outcome.New(path)
	if err != nil {
		t.Fatal(err)
	}
	inner := &countingCurator{}
	cu := &factory.Curation{Inner: inner, Filer: &factory.Notifier{Client: client, Ledger: fl, Repository: "Smana/cloud-native-ref", MaxCostUSD: 2, Log: discardLog()},
		Ledger: fl, Log: discardLog()}

	found := providers.Investigation{
		Title: "disk pressure", Fingerprints: []string{"fp1", "fp2"}, TriggerKey: "k1", Verified: true, Confidence: 0.9, ActionConfidence: 0.9,
		Verdict: providers.VerdictActionRequired,
		Usage:   providers.UsageTotals{InputTokens: 1200, OutputTokens: 300},
	}
	onInvestigationComplete(context.Background(), found, ledger, nil, cu, notify.NewMulti(discardLog()), nil, nil, nil, discardLog())

	if tasks.Load() != 1 {
		t.Errorf("tasks posted = %d, want 1", tasks.Load())
	}
	if inner.calls != 0 {
		t.Errorf("the curator ran %d times while the entry is held", inner.calls)
	}
	opens := openEvents(t, path)
	if len(opens) != 2 {
		t.Fatalf("opens = %d, want one per fingerprint", len(opens))
	}
	if opens[0].CuratedURL != "" || opens[1].CuratedURL != "" {
		t.Errorf("a held entry has no KB link yet: %q %q", opens[0].CuratedURL, opens[1].CuratedURL)
	}
	if opens[0].Tokens != 1500 || opens[1].Tokens != 0 {
		t.Errorf("tokens: first %d (want 1500), later %d (want none)", opens[0].Tokens, opens[1].Tokens)
	}
	if r, ok := fl.Get("k1"); !ok || r.Curation == nil {
		t.Errorf("the entry must be held: %+v", r)
	}
}
