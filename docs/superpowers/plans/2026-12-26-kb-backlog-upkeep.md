# KB Backlog Upkeep Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep the KB review queue short without losing knowledge: no false rejections, no conflicts between entry PRs, one comment per PR, and fewer paid repeats.

**Architecture:** Tasks B1 to B4 are independent fixes in `internal/curate`, `internal/okf` and the forge clients. Tasks B5 to B7 build on the same-cause comparison of the companion plan: closed PRs and unfiled findings become records it compares with, and the outcome ledger remembers repeats.

**Tech Stack:** Go 1.26, `httptest`, GitHub REST and Search APIs, GitLab REST API v4, the JSONL outcome ledger.

**Spec:** [`docs/superpowers/specs/2026-12-26-kb-backlog-upkeep-design.md`](../specs/2026-12-26-kb-backlog-upkeep-design.md)

## Global Constraints

- The Global Constraints of [the identity and recall plan](2026-12-26-kb-identity-and-recall.md) apply here unchanged.
- RunLore's own close is never read as a human decision.
- A new ledger event kind must be ignored by older binaries, survive compaction, and give the same state live and on replay.
- `curate.sweeps` keeps its 6-hour interval and first delay.
- Labels, verbatim: `runlore-auto-closed`, `runlore-upkeep`, `not-kb-worthy`, `needs-work`.

## Order

| Wave | Tasks | Needs |
|---|---|---|
| 1 | B1, B2, B3, B4 | nothing |
| 3 | B5 | A4, B1, B4 |
| 3 | B6 | A4 |
| 4 | B7 | B5, B6 |
| any | B8 (clean-up), B9 (platform backup) | the owner |

---

### Task B1: RunLore's own closes are not rejections

**Files:**
- Create: `internal/curate/autoclose.go`, `internal/curate/autoclose_test.go`
- Modify: `internal/curate/{lifecycle.go,dedup.go,suppression.go}`, `website/content/docs/concepts/reviewing-knowledge.md`
- Test: `internal/curate/{lifecycle_test.go,suppression_test.go,dedup_test.go}`

**Interfaces:**
- Consumes: `curate.Forge` (`Comment`, `ReplaceLabel`, `Close`, `ListPRsByLabel`).
- Produces:

```go
// autoClosedLabel marks a PR RunLore closed itself. GitHub's listing does not say who
// closed a PR, and without the label RunLore reads its own housekeeping as a human "no".
const autoClosedLabel = "runlore-auto-closed"

// closeAsRunLore comments, labels, then closes. It stops at the first failure, so a PR is
// never closed without its explanation or without the mark that says who closed it.
func closeAsRunLore(ctx context.Context, f Forge, number int, comment string) error
```

- [ ] **Step 1: Write the failing tests**

```go
func TestAutoClosedPRIsNotARejection(t *testing.T) {
	src := ClosedPRSuppression{Forge: closedLister{prs: []providers.CuratedIssue{{
		Number: 190, Labels: []string{"runlore", "triggered", "runlore-auto-closed"},
		Body: providers.FingerprintMarker("fp1"),
	}}}}
	got, err := src.Suppressed(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("a PR RunLore closed itself must not suppress anything, got %v (%v)", got, err)
	}
}

func TestCloseAsRunLoreStopsAtTheFirstFailure(t *testing.T) {
	for _, c := range []struct {
		name       string
		commentErr error
		labelErr   error
		wantClosed bool
	}{
		{"all good", nil, nil, true},
		{"no comment, no close", errors.New("x"), nil, false},
		{"no label, no close", nil, errors.New("x"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &closeRecorder{commentErr: c.commentErr, labelErr: c.labelErr}
			err := closeAsRunLore(context.Background(), f, 7, "why")
			if f.closed != c.wantClosed || (err == nil) != c.wantClosed {
				t.Fatalf("closed=%v err=%v, want closed=%v", f.closed, err, c.wantClosed)
			}
		})
	}
}
```

Write the two fakes in the test file. Add: a human `not-kb-worthy` label on an auto-closed PR still rejects; an **open** PR carrying `runlore-auto-closed` (someone reopened it) loses the label on the next `Lifecycle.Run` and is not closed in that run; dry-run writes nothing.

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/curate/ -run 'AutoClosed|CloseAsRunLore' -v`
- [ ] **Step 3: Implement.** Use `closeAsRunLore` in `Lifecycle`, `Dedup` and `Suppress`. In `classifyClose`, check in this order: revise labels, reject labels, `autoClosedLabel` (not a rejection), then the unlabelled default. Strip the label from reopened PRs before the staleness check and even when `StaleAfter` is 0.
- [ ] **Step 4: Run the full test suite and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `fix(curate): never read RunLore's own close as a human rejection`

---

### Task B2: Entry-only PRs and generated index files

**Files:**
- Create: `internal/okf/generate.go`, `internal/okf/generate_test.go`, `internal/app/kb_index.go`, `internal/app/kb_index_test.go`
- Modify: `internal/forge/github/{github.go,bundle.go,refresh.go}`, `internal/forge/gitlab/{gitlab.go,bundle.go}`, `internal/okf/bundle.go`, `internal/app/kb_cmd.go`, `website/content/docs/concepts/reviewing-knowledge.md`
- Test: `internal/forge/github/{github_test.go,refresh_test.go}`, `internal/forge/gitlab/gitlab_test.go`

**Interfaces:**
- Consumes: `catalog.Entry`, `linkText`.
- Produces:

```go
// BuildIndex replaces the generated block of index.md with one line per entry, grouped
// by type and sorted by title. ok is false, and existing comes back untouched, when the
// file has no block: its layout belongs to the owner.
func BuildIndex(existing []byte, entries []catalog.Entry) (out []byte, ok bool)

// BuildLog does the same for log.md: one line per dated entry, newest day first.
func BuildLog(existing []byte, entries []catalog.Entry) (out []byte, ok bool)

const (
	generatedStart = "<!-- runlore:generated:start -->"
	generatedEnd   = "<!-- runlore:generated:end -->"
)
```

- [ ] **Step 1: Write the failing tests**

```go
func TestBuildIndexReplacesOnlyItsBlock(t *testing.T) {
	in := "# My KB\n\nhand-written intro\n\n" + generatedStart + "\nold\n" + generatedEnd + "\n\nhand-written footer\n"
	out, ok := BuildIndex([]byte(in), []catalog.Entry{
		{Type: "Playbook", Title: "b", Path: "playbooks/b.md", Description: "d2"},
		{Type: "Incident", Title: "a [x]", Path: "incidents/a.md", Description: "d1"},
	})
	want := "# My KB\n\nhand-written intro\n\n" + generatedStart + "\n\n## Incidents\n\n- [a \\[x\\]](incidents/a.md) — d1\n\n## Playbooks\n\n- [b](playbooks/b.md) — d2\n\n" + generatedEnd + "\n\nhand-written footer\n"
	if !ok || string(out) != want {
		t.Fatalf("ok=%v\n%s", ok, out)
	}
	if again, _ := BuildIndex(out, []catalog.Entry{
		{Type: "Incident", Title: "a [x]", Path: "incidents/a.md", Description: "d1"},
		{Type: "Playbook", Title: "b", Path: "playbooks/b.md", Description: "d2"},
	}); !bytes.Equal(out, again) {
		t.Fatal("the result must not depend on the entry order")
	}
}
```

Add: no markers, an end marker before the start, and two blocks all return `ok=false` with the input untouched; commons and retired entries are left out; a description holding a newline or `<!-- runlore:generated:end -->` stays on one line and cannot close the block. For both forges, `OpenPR` writes **one** file. For `RebuildEntryPR`, the rebuilt branch holds only the entry.

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/okf/ ./internal/forge/... ./internal/app/ -run 'BuildIndex|BuildLog|OpenPR|Rebuild|KBIndex'`
- [ ] **Step 3: Implement**
  - Remove `maintainBundle`, `bundleActions`, `UpdateIndex`, `UpdateLog` and whatever only they used. Keep `EntryFile` and its reserved list: PRs opened before this change still carry the two files.
  - `RebuildEntryPR` keeps every check it has, and drops only the bundle step. Update its doc comment.
  - `lore kb index <dir>` loads the catalog in `<dir>`, rewrites both files and prints what changed. `--check` writes nothing and exits non-zero when a file is out of date. `--init` appends an empty block to a file that has none, then fills it.
  - Search the repository for text that says an entry PR also changes `index.md` or `log.md`, and correct it. `grep -rn 'index.md\|log.md' website plugins deploy examples` finds it.
- [ ] **Step 4: Run the full test suite and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `fix(forge): keep index.md and log.md out of entry PRs`

---

### Task B3: One comment per PR for repeats

**Files:**
- Create: `internal/providers/repeat.go`, `internal/providers/repeat_test.go`, `internal/forge/github/repeat.go`, `internal/forge/gitlab/repeat.go`, with tests beside each
- Modify: `internal/providers/providers_forge.go` (`CurationForge`), `internal/curator/curator.go` (`coalesceComment`), every `CurationForge` fake

**Interfaces:**
- Consumes: nothing.
- Produces:

```go
// Repeat is one more sighting of an incident that already has an open PR.
type Repeat struct {
	At         time.Time
	Resource   string  // the resource that alerted this time
	Cause      string  // the cause found this time
	Confidence float64
	SameCause  bool    // a comparison confirmed the cause; false when only the trigger matched
}

// RepeatState is what the single repeat comment remembers, in a hidden marker.
type RepeatState struct {
	Count     int       `json:"count"`
	First     time.Time `json:"first"`
	Last      time.Time `json:"last"`
	Resources []string  `json:"resources,omitempty"` // newest last, at most 20
}

func (s RepeatState) Add(r Repeat) RepeatState
func RenderRepeatComment(s RepeatState, r Repeat) string
func ParseRepeatComment(body string) (RepeatState, bool)

// CurationForge gains:
UpsertRepeatComment(ctx context.Context, number int, r Repeat) error
```

- [ ] **Step 1: Write the failing tests**

| Case | Expected |
|---|---|
| no repeat comment yet | one comment posted, count 1 |
| RunLore's comment from yesterday | the same comment edited, count 2, both resources listed |
| RunLore's comment is 30 days old | the same comment is edited |
| a human pasted the marker in a comment | not edited, and its state is not trusted |
| the marker is on the second page of comments | found and edited |
| a cause with `-->`, `![x](y)` or a newline | the comment still parses, and no image renders |
| listing comments fails | error returned, nothing posted |

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/providers/ ./internal/forge/... ./internal/curator/ -run Repeat -v`
- [ ] **Step 3: Implement**
  - GitHub: list `/issues/{n}/comments`, and keep comments with the marker whose `user.type` is `Bot`. Edit with `PATCH /repos/{o}/{r}/issues/comments/{id}`.
  - GitLab: list `/merge_requests/{iid}/notes`, and keep notes whose author id equals `GET /user`, read once and cached. Edit with `PUT .../notes/{id}`.
  - The visible text gives the count, the first and last sighting, the resources and the latest cause. When `SameCause` is false, keep today's warning that the cause may differ.
  - `internal/providers` imports no internal package, so the curator passes the cause through `redact.Secrets` before it builds the `Repeat`.
  - `Curate` calls `UpsertRepeatComment` where it called `CommentOnPR`. Keep `CommentOnPR` in the interface if anything else uses it.
- [ ] **Step 4: Run the full test suite and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `fix(curator): keep one updated comment for repeats`

---

### Task B4: Knowledge-gap issues that stay closed (#642)

**Files:**
- Modify: `internal/curate/recurrence.go`, `internal/curate/guard.go`, the file that declares `curate.Forge`, `internal/forge/github/github.go`, `internal/providers/providers_forge.go` (`CuratedIssue`), `internal/outcome/ledger.go` (`Episode`, `episodesOf`), `website/content/docs/concepts/learning-loop.md`
- Test: `internal/curate/recurrence_test.go`, `internal/forge/github/github_test.go`, `internal/outcome/ledger_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `providers.CuratedIssue.ClosedAt time.Time` (from `closed_at`), `outcome.Episode.Verdict string`, and `ListClosedIssuesByLabel(ctx context.Context, label string) ([]providers.CuratedIssue, error)` on the GitHub client, `curate.Forge` and `Guard`.

- [ ] **Step 1: Write the failing tests**

| Case | Expected |
|---|---|
| 3 GitOps episodes with verdict `no_action` | no issue |
| 3 unresolved episodes, latest verdict `action_suggested` | one issue |
| gap issue closed on day 10, episodes on days 1 to 9 | no issue |
| same, then 3 episodes on days 11 to 13 | one issue, whose text says 3 occurrences |
| two gap issues closed for one pattern | the latest close counts |
| open KB PR whose fingerprint matches an episode of the pattern | no issue |
| open KB PR with another fingerprint | one issue |
| episodes without a verdict, from an older ledger | counted as today |
| listing closed issues fails | the pass returns an error and opens nothing |

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/curate/ ./internal/outcome/ -run 'Recurrence|Episode' -v`
- [ ] **Step 3: Implement**

```go
// unanswered reports whether an episode is evidence of missing knowledge. Some sources
// (GitOps) never send a resolve, so "not resolved" alone would count an incident forever:
// a no_action verdict means that the investigation found nothing to fix.
func unanswered(e outcome.Episode) bool {
	return !e.Resolved && providers.Verdict(e.Verdict) != providers.VerdictNoAction
}
```

  - An episode counts only when `OpenedAt` is after the pattern's latest gap-issue close. Apply this to the suppressed path too.
  - Skip a pattern when any of its counted episodes has the fingerprint of an open `runlore` PR.
  - Fetch closed issues and open PRs only when a pattern reaches the threshold, so a quiet run costs no extra call.
  - Copy `Verdict` from the open event in `episodesOf`.
- [ ] **Step 4: Run the full test suite and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `fix(curate): respect closed knowledge-gap issues`, with `Closes #642` in the PR body.

---

### Task B5: Rejections with an end date

**Files:**
- Modify: `internal/curator/{candidates.go,bycause.go}`, `internal/providers/providers_forge.go`, `internal/curate/recurrence.go`, `internal/forge/github/github.go`, `internal/forge/gitlab/gitlab.go`, `internal/app/{curator.go,curate.go}`, `internal/config/{config_catalog.go,config_validate.go,load.go}`, `deploy/helm/runlore/{values.yaml,values.schema.json}`, `website/content/docs/concepts/reviewing-knowledge.md`
- Test: `internal/curator/bycause_test.go`, `internal/app/curate_test.go`, `internal/forge/gitlab/gitlab_test.go`

**Interfaces:**
- Consumes: A4 `curateByCause` and its candidates, B1 `autoClosedLabel`, B4 `CuratedIssue.ClosedAt`.
- Produces: `Curator.RejectionWindow time.Duration`, the config key `curate.rejection_window` (default `2160h`), and the optional interface `curator.ClosedPRLister` with `ListClosedUnmergedPRsByLabel`, which GitLab now implements (merge requests in state `closed`).

- [ ] **Step 1: Write the failing tests**

| Closed PR with the same cause | Expected |
|---|---|
| closed 10 days ago, no label | no PR |
| closed 100 days ago, no label | PR opened |
| closed 100 days ago, `not-kb-worthy` or `wontfix` | no PR |
| closed yesterday, `needs-work` | PR opened |
| closed yesterday, `runlore-auto-closed` | PR opened |
| closed yesterday, but a merged entry has the same cause | the merged entry wins: `Confirm` called |
| closed yesterday, the comparison is unsure | PR opened, marked as a possible duplicate of the closed one |
| closed yesterday, no identity marker | not a candidate |
| no known close time | treated as inside the window |

Also from section 7 of the spec: a pattern whose resource a merged, active entry blames opens no gap issue. Give `Recurrence` an optional `Entries func() []catalog.Entry`, set from the loaded catalog in the in-server sweep and left nil by `lore curate`, and test both.

For the wiring: with `model`, or `jev` with a usable decider, `BuildCurateAgent` has neither `Suppress` nor `Dedup`; with `bm25` it has both.

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/curator/ ./internal/app/ -run 'Reject|BuildCurateAgent' -v`
- [ ] **Step 3: Implement.** Compare in two steps, each capped at 8: first with merged entries and open PRs, then, only when that finds no known cause, with the rejected PRs, permanent rejections first. A merged entry then always wins over a closed duplicate of it, and a known cause costs no extra call. Export the label constants the curator needs from one place instead of copying the strings; if the import direction forbids it, move them to `providers`. A confident match on a closed PR logs its number at info and counts as `rejected` in `curations_total`. Rewrite the "Closing a PR" section of `reviewing-knowledge.md` around the three labels and the 90 days.
- [ ] **Step 4: Run the full test suite and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `feat(curator): let a plain close expire after 90 days`

---

### Task B6: Back-off for repeats

**Files:**
- Modify: `internal/outcome/ledger.go`, `internal/investigate/{recurrence.go,loop.go}`, `internal/curator/bycause.go`, `internal/app/{curator.go,investigate.go}`, `internal/config/{config_model.go,config_validate.go,load.go}`, `deploy/helm/runlore/{values.yaml,values.schema.json}`, `website/content/docs/configuration/configuration.md`, `website/content/docs/operations/observability.md`
- Test: `internal/outcome/ledger_test.go`, `internal/investigate/recurrence_test.go`, `internal/curator/bycause_test.go`

**Interfaces:**
- Consumes: A4's "same cause" result, `providers.LineNotifier`.
- Produces:

```go
// outcome
func (l *Ledger) Repeat(triggerKey string, at time.Time) error // event kind "repeat"
// TriggerRecurrence gains Streak int: how many looks in a row found a known cause.

// curator
type RepeatSink interface{ Repeat(triggerKey string, at time.Time) error }

// investigate: RecurrenceGate gains Max time.Duration
```

- [ ] **Step 1: Write the failing tests**

```go
func TestRecurrenceGateBacksOff(t *testing.T) {
	g := &RecurrenceGate{Cooldown: 30 * time.Minute, Max: 12 * time.Hour}
	for _, c := range []struct {
		streak   int
		severity string
		want     time.Duration
	}{
		{0, "warning", 30 * time.Minute}, {1, "warning", time.Hour}, {2, "warning", 2 * time.Hour},
		{4, "warning", 8 * time.Hour}, {5, "warning", 12 * time.Hour}, {500, "warning", 12 * time.Hour},
		{5, "critical", 30 * time.Minute},
	} {
		got := g.window(Request{Severity: c.severity}, outcome.TriggerRecurrence{Streak: c.streak})
		if got != c.want {
			t.Errorf("streak %d, %s: %s, want %s", c.streak, c.severity, got, c.want)
		}
	}
}
```

Ledger cases, each asserted live **and** after a reload **and** after a compaction: repeat then open gives streak 1; two such pairs give 2; an open without a repeat resets to 0; a gap over 24 hours resets to 0; a coalesced batch of three opens raises the streak once. Gate cases: a standing 👎 ends the quiet time at any streak; `Cooldown: 0` stays off. Loop case: three suppressed firings in one quiet period send **one** Slack line, and a firing with streak 0 sends none.

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/outcome/ ./internal/investigate/ -run 'Repeat|BacksOff|StillHappening' -v`
- [ ] **Step 3: Implement**

```go
// window is how long this trigger stays quiet: the cooldown, doubled for every look in a
// row that found a cause already on record. A critical alert never backs off, because a new
// cause behind it must be seen quickly.
func (g *RecurrenceGate) window(req Request, prior outcome.TriggerRecurrence) time.Duration {
	w := g.Cooldown
	if w <= 0 || req.IsCritical() {
		return w
	}
	for i := 0; i < prior.Streak && w < g.Max; i++ {
		w *= 2
	}
	if g.Max >= g.Cooldown {
		w = min(w, g.Max)
	}
	return w
}
```

  - `decide` compares with `g.window(req, prior)` instead of `g.Cooldown`.
  - The curator records the repeat on every "same cause" result, a rejected cause included. It runs before the open is recorded, so the ledger keeps a pending flag per trigger that the next open consumes.
  - Store the streak and the pending flag in the checkpoint, with `omitempty`.
  - Config: `investigation.recurrence_cooldown_max`, default `12h`, raised to the cooldown when the cooldown is larger. A negative value, or an explicit value below the cooldown, is an error.
  - The Slack line reads `Still happening: <title>. Same cause as before: <KB link>. Next look in <duration>.` The loop remembers in memory the last look it announced for each trigger.
- [ ] **Step 4: Run the full test suite with `-race` and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `feat(investigate): wait longer between looks that find the same cause`

---

### Task B7: Self-healed incidents are filed when they return

**Files:**
- Modify: `internal/investigate/tools.go`, `internal/providers/providers_investigation.go`, `internal/outcome/ledger.go`, `internal/curator/{bycause.go,candidates.go}`, `internal/app/{curator.go,investigate.go}`, `website/content/docs/concepts/learning-loop.md`
- Test: `internal/curator/bycause_test.go`, `internal/outcome/ledger_test.go`, `internal/investigate/tools_test.go`

**Interfaces:**
- Consumes: A4's comparison, B6's ledger pattern.
- Produces:

```go
// providers.Investigation gains SelfHealed bool: the fault ended without a fix.

// outcome
type Unfiled struct {
	Resource, AlertResource, Cause, TriggerKey string
	At                                         time.Time
}
func (l *Ledger) RecordUnfiled(u Unfiled) error           // event kind "unfiled"
func (l *Ledger) UnfiledSince(since time.Time) []Unfiled
func (l *Ledger) ResolvedSince(fingerprint string, since time.Time) bool

// curator
type UnfiledStore interface {
	RecordUnfiled(outcome.Unfiled) error
	UnfiledSince(time.Time) []outcome.Unfiled
}
```

- [ ] **Step 1: Write the failing tests**

| Case | Expected |
|---|---|
| self-healed, nothing known | no PR, recorded as unfiled |
| self-healed, same cause unfiled 10 days ago | PR opened, which says that it came back |
| self-healed, same cause unfiled 40 days ago | no PR, recorded again |
| self-healed, any comparison fails | no PR, recorded as unfiled: Slack already has the finding |
| self-healed, unsure whether an unfiled cause is the same | PR opened, which says that it may have come back |
| self-healed, merged entry has the cause | confirmed as usual |
| **not** self-healed, same cause unfiled | PR opened |
| self-healed, no ledger | PR opened, as today |
| top cause `transient`, second cause `change` | self-healed |
| alert resolved while the investigation ran | self-healed |
| all alerts of a batch resolved, or only some | self-healed only when all are |

The ledger cases must hold live, after a reload and after a compaction. Entries older than 30 days are dropped at compaction.

- [ ] **Step 2: Run them and see them fail.** Run: `go test ./internal/curator/ ./internal/outcome/ ./internal/investigate/ -run 'SelfHealed|Unfiled|ResolvedSince' -v`
- [ ] **Step 3: Implement.** Set `SelfHealed` in `tools.go` when the first root cause's category is `transient`, and in `onInvestigationComplete` when `ResolvedSince` holds for every fingerprint. Compare a self-healed finding with the unfiled causes of the last 30 days on the same resource in one more step, just before it would be filed: newest first, capped at 8. A finding that did not self-heal skips this step and is filed as usual. Redact the cause before it is written to the ledger. Under `factory.curation.defer`, check that the factory's hold still sees the finding, and list what you found in the report.
- [ ] **Step 4: Run the full test suite with `-race` and the quality gate.** Expected: PASS.
- [ ] **Step 5: Commit** `feat(curator): file a self-healed incident only when it returns`

---

### Task B8: Clean up the open PRs (with the owner, no code)

- [ ] Create the labels `needs-work`, `not-kb-worthy`, `runlore-auto-closed` and `runlore-upkeep` on `Smana/runlore-kb`.
- [ ] List the 29 PRs RunLore closed itself, and add `runlore-auto-closed` to them after the owner approves the list.
- [ ] Propose the groups from the spec, with one line of advice for each of the 15 other PRs. **Nothing is filed or closed before the owner approves.**
- [ ] Prepare one PR that files the three new entries, adds the affected resources to the entry from #124, and runs `lore kb index --init`. Needs A2 and B2.
- [ ] Close the grouped PRs with `needs-work` and a link to the entry that replaces them.

### Task B9: Keep RunLore's memory across clusters

This belongs to `cloud-native-ref` and gets its own plan there. First confirm that a rebuilt cluster really starts with an empty ledger. Then follow the bucket pattern in `security/base/openbao-snapshot/`: copy on a schedule and at the end of a session, restore only when no file exists, one object per cluster.
