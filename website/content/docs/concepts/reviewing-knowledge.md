---
title: Reviewing Knowledge
weight: 50
---

> **Your part of the learning loop.** RunLore investigates incidents and proposes
> what it learned as a **pull request to your knowledge-base repo**. You are the
> editor-in-chief: you review the finding, refine it, and decide whether it
> becomes permanent, recall-able knowledge. This page is everything you do.

RunLore never writes to the catalog directly — it only opens PRs. Nothing enters
your knowledge base until **a human merges it**. That's the whole point: the
knowledge is yours, reviewed, and in your Git.

> **Guided workflow:** the [kb-steward Claude Code skill]({{< relref "kb-steward.md" >}}) walks
> you through PR triage, post-incident capture, and seeding the KB with your
> platform's context — interview-style, PR-gated like everything else.

---

## Four ways knowledge gets in

Knowledge reaches your catalog by four routes. They differ in who starts them and
how much ceremony they carry — but **all four end the same way: a pull request on
your KB repo that a human merges.** None of them writes to your catalog directly.

| Route | Who starts it | Good for | Cost |
|---|---|---|---|
| **Investigation finding** | RunLore, automatically | The verified root cause of an incident it just worked | Part of the investigation |
| **Thread capture** | You, in the chat thread | The context RunLore could not know — "this recurs after node rotation" | Free (`note:`), or one model call with `model.chat` |
| **kb-steward skill** | You, in Claude Code | Post-incident write-ups, seeding a new KB, triaging a PR backlog | Your own Claude Code session |
| **Editing the repo** | You, in Git | Bulk edits, corrections, importing existing runbooks | None |

### Investigation finding

The default path, and the subject of the rest of this page. RunLore investigates,
verifies, and opens a PR labelled `runlore` + `triggered`. See
[Learning Loop]({{< relref "learning-loop.md" >}}) for how a finding becomes an entry.

### Thread capture — reply to the bot where the incident is being discussed

The knowledge an incident generates usually appears in the thread, not in the
investigation: someone says *"this always happens after a spot reclaim"* and that
sentence is the durable fact. Thread capture is how it stops evaporating there.

Reply in the investigation's own thread:

```text
@runlore note: this recurs after every spot-node reclaim, not a CNI fault
```

RunLore files it against that investigation's KB pull request, or opens a
standalone note PR when there is none, and replies with a link to what it wrote.
Your words are recorded verbatim, attributed to you.

Notes accumulate. On the investigation's own KB pull request each note is a
comment — review feedback on a draft somebody else wrote, which a human folds in
at merge time. On a standalone note PR, where the entry is nothing but your
notes, every note after the first is **appended to the entry itself**, so a
conversation that refines an answer — the cause, then the proof, then the fix —
merges as one entry holding all of it rather than only the opening statement.
The reply tells you which of the two happened.

**Where a captured note pays off.** The four routes above all end in a merged pull
request, but they do not all produce the same kind of entry. A captured note carries
no symptom → cause → resolution chain, so once merged it widens what `kb_search` finds
*during* an investigation — measurably useful — while the adversarial verify pass has
so far rejected every recalled operator note rather than letting it answer an incident
outright. [Learning Loop §10]({{< relref "learning-loop.md" >}}) has the measurement
and why that is currently the safe behaviour.


Optionally, with a `model.chat` block configured, plain questions in the thread are
answered too — from the investigation's own evidence — and RunLore proposes a note
itself when your message contained something durable. A model-drafted note is
marked as model-drafted, never filed as your words.

**Announcing a write to everyone else.** By default a captured note is reported only
into the thread it came from, so the knowledge lands but nobody outside that thread
learns that it did. Setting `notify.thread.announce_kb_updates` (default **false**)
announces every landed write, naming the pull request, the entry, who wrote it and
which chat system they typed it in, and quoting the note. The value says where it
lands — `true` and `channel` both mean each notifier's own channel or room, `thread`
means the thread the note was typed in, `both` means both. Two consequences to know
before turning it on:

- **`channel` gives you two messages for one write**: the thread reply, which answers
  the person who typed, and the channel post, which reaches everyone who was not
  reading that thread. With several sinks that is the feature rather than duplication.
  With **one** transport it is an echo — the thread already lives in that channel —
  and `thread` is the answer: the announcement goes into the thread instead, and any
  sink that cannot reach it still gets its own channel.
- **The announcement carries note content.** A note written in a thread nobody else
  was watching is broadcast to every sink you have configured — the other chat
  system, any webhook endpoint. That is an operator's call to make knowingly, which
  is why the key is off unless you set it. Routing it into a thread narrows who sees
  it on the originating transport; it does not stop the other sinks receiving it.

Setup and the full cost picture:
[Slack]({{< relref "/docs/integrations/notifications/slack.md" >}}) ·
[Matrix]({{< relref "/docs/integrations/notifications/matrix.md" >}}) ·
[what conversational replies cost]({{< relref "/docs/configuration/configuration.md#conversational-replies-and-what-they-cost" >}})

### kb-steward skill — the guided, interview-style route

A [Claude Code skill]({{< relref "kb-steward.md" >}}) that interviews you and writes
well-formed OKF entries from your answers. Use it when you are capturing something
larger than a one-line note: a post-incident review, your platform's baseline
context, or a pass over a backlog of open KB PRs. It is the writing half; RunLore is
the diagnosing half.

### Editing the repo directly

Your catalog is an ordinary Git repository of Markdown files. Clone it and open a PR
by hand — for bulk corrections, or to import runbooks you already have. The
OKF format is what the indexer expects — [§2 below](#2-anatomy-of-a-proposed-entry)
shows an entry field by field, and [Design]({{< relref "design.md" >}}) explains why
that shape — and `lore validate-kb <catalog-dir>` checks a catalog against the same
merge gate before you push. It also warns, without failing, when a list item or paragraph calls
something reversible and mentions deleting, dropping, wiping, pruning or another loss.

A drafted `## Resolution` line ends with `⚠️ may lose data, check first` when its wording can lose
data. It has no other label: RunLore no longer states whether a free-text suggestion is reversible.

---

## 1. What you see when RunLore finds something

Two things happen when an investigation produces a confident, verified finding:

1. **A chat message** (Slack/Matrix) — the ranked root cause with confidence, the
   evidence trail, suggested next steps, and a **link to the KB pull request**.
   It's a notification, not where you act.
2. **A pull request** on your KB repo (`forge.kb_repo`), labelled
   `runlore` + `triggered` ("raw finding, not yet worked"). **This PR is where
   you review and approve.**

> If a finding isn't confident/verified (e.g. the investigation was inconclusive),
> RunLore opens **no PR** — by design, it won't fabricate knowledge.

---

## Expected triage volume

Be honest with yourself about the queue this creates. In a 6-day pilot RunLore
drafted **29 PRs (~3.5/day)**, and **~72% were closed without merging** — not
because they were wrong, but because they weren't worth permanent knowledge:
benign infrastructure churn, synthetic test canaries, and near-duplicates of
entries the catalog already held. That's a real reviewer-fatigue risk: a queue
that's mostly noise trains people to stop looking.

Three `forge` knobs cut that volume *before* a PR is ever opened, so the queue you
see is closer to the ~28% worth keeping:

- **`skip_verdicts: ["no_action"]`** — the biggest lever. A `no_action` verdict is
  RunLore's own "benign / self-healed / synthetic; nothing to do" classification.
  Skipping it keeps those findings out of the review queue entirely while still
  notifying chat, so nobody's blind to them — they just don't become PRs.
  `no_action` is reserved for genuine noise (transient, already resolved, expected
  behaviour). A false positive whose root cause is a fixable defect in a rule or config
  held in Git (say a typo in an alert expression) is `action_suggested`: the fix is a PR
  to that file, and the suggested action names the file/rule and the correction. RunLore
  enforces this: a `no_action` verdict whose leading cause has category `rule_defect` or
  `config_defect` is raised to `action_suggested`.
- **`min_confidence`** (default `0.75`) — the quality bar. Findings the model
  isn't confident about stay chat-only, never a PR.
- **`dedup_backend`** (default `model` when a model is configured) — the dedup gate. A
  finding whose cause is already in a merged entry or an open PR on the same resource
  opens no new PR: an open PR gets one updated comment. With `bm25`, the older gate,
  `dup_score` (default `5.0`) sets how close the wording must be.

None of these fabricate or hide knowledge — every skipped finding is still
delivered to chat. They only decide what's worth a *permanent, reviewed* entry.
Recommended starting point for a production install: `skip_verdicts: ["no_action"]`,
then tune `min_confidence` up if benign churn still leaks through. See
[configuration.md]({{< relref "/docs/configuration/configuration.md#forge--the-git-host-for-curation" >}}).

---

## 2. Anatomy of a proposed entry

Every PR adds one Markdown file (an [OKF](https://github.com/GoogleCloudPlatform/knowledge-catalog)
entry) under a type directory — `incidents/kubecontaineroomkilled-for-oom-app-pod-a3938440.md`
(title slug + a short fingerprint, so two incidents sharing a title never collide).
Here is a real one RunLore opened for an OOMKilled pod:

```markdown
---
type: Incident
title: KubeContainerOOMKilled for oom-app pod
description: The container 'hog' is OOMKilled because its memory limit (100Mi) is too low.
resource: runlore-test/oom-app
tags: [runlore, incident, pod, runlore-test]  # + workload kind & namespace — recall signal
timestamp: "2026-07-03T09:14:00Z"             # OKF-recommended last-change stamp
fingerprint: a393844afec8e3d1…                # deterministic identity (resource + cause)
confidence: 0.9                               # queryable extension fields (OKF: frontmatter
provenance: [flux/oom-app-values]             #   is for what you filter/index on)
---

## Decision
- **why keep:** … the memory limit is too low …
- **confidence:** 90%

## Symptom
KubeContainerOOMKilled for oom-app pod

Affected resource: Pod runlore-test/oom-app

## Investigate                              # the evidence trail (what it observed)
- pod_status: hog OOMKilled (exit 137); memory limit 100Mi …

## Cause                                    # ranked root causes, each with a %
1. **The memory limit of 100Mi is too low for the workload.** (90%)

## Resolution                               # suggested, reversible-first
- Increase the memory limit for the 'hog' container.

## Unresolved                               # what it honestly couldn't determine
- (none)

## Citations                                # OKF §8: the causing-change provenance
[1] flux/oom-app-values
```

The **Decision card** makes the merge call quick; the **sections** make the entry
reusable knowledge for the next person (and for RunLore's instant recall).

The entry is the only file the PR adds, on GitHub and GitLab alike, so merging one PR never makes
another conflict. [`index.md` and `log.md`](#indexmd-and-logmd) are generated separately.

> **Writing entries by hand?** The field-by-field contract — which frontmatter
> keys the loader parses, which the merge gate requires, and what each one does
> for recall — is documented in
> [`okf-format.md`](https://github.com/Smana/runlore/blob/main/plugins/kb-steward/skills/kb-steward/references/okf-format.md),
> shipped as part of the [kb-steward skill]({{< relref "kb-steward.md" >}}) but useful on its own.

**Scoping an entry to environments or clusters.** Two optional YAML list fields in frontmatter
narrow where an entry applies in multi-cluster deployments:

- `environments: [production]` — restricts the entry to clusters whose registry `environment`
  matches one of the listed values.
- `clusters: [prod-eu-west]` — restricts the entry to clusters whose registry `name` matches one
  of the listed values.

Omit either field (or leave it empty) to apply across all environments or clusters. Matching is
**exact and case-sensitive** against the cluster registry's `environment` and `name` fields
(`Production` does not match `production`). When both lists are set, an incident must match both.
`lore validate-kb` rejects scalar values or empty list entries and warns on surrounding whitespace.

---

### Related knowledge in the PR

When the catalog holds nearby entries — or the trigger has fired before — the
drafted PR ends with a **Related knowledge** section: the closest existing
entries at draft time (linked, with their BM25 score and affected resource) and
— when the trigger has fired before — a `Trigger seen ×N` line pointing at the
previous entry. Use it to answer the two review questions cheaply: *is this a
duplicate of something merged?* and *does this incident keep coming back?*
Scores are corpus-relative hints, not a ranking guarantee. A genuinely novel
first sighting (no catalog hits, never seen before) gets no section at all —
there's nothing to show.

---

## 3. Reviewing it — three checks

Formatting is already enforced for you — a CI check on the KB repo validates each
entry's structure (`lore validate-kb`). Your job is the **judgment** the machine
can't make:

1. **Is the cause real?** Does the `Investigate` evidence actually support the
   `Cause`? (The evidence is quoted verbatim from live cluster/cloud/Git state.)
2. **Does the cause explain *this* symptom?** A confident, well-formed entry can
   still describe a *related* problem rather than the one that fired. Check the
   top cause answers the `Symptom`, not just "something nearby is wrong".
3. **Is it durable, generalizable knowledge — or transient noise?** A
   self-resolving blip (a bootstrap race, a one-off capacity spike) is *not*
   worth a permanent entry, even at high confidence. Keep entries that will help
   the *next* incident.

---

## Searching the KB from the CLI

The same BM25 index the agent uses for recall is available to humans:

    # against a local checkout of your KB repo
    lore kb search "crashloop web configmap" --dir ./my-kb

    # or via config (catalog.dir), after `lore catalog sync`
    lore kb search "oom worker"

    # one entry in full — path, filename, or a query with a unique hit
    lore kb show crashloop-web

`--json` emits the hits for scripting. `--ledger /var/lib/runlore/outcomes.jsonl`
adds a RESOLVE column (how often each entry's recalls preceded the incident
actually resolving) when you have a copy of the outcome ledger.

This is also the 30-second evaluation path: clone any OKF knowledge repo and
point `--dir` at it — no cluster, no model, no config.

---

## 4. Add context / refine it

The PR is just Markdown — **edit it like any other PR**:

- Sharpen the `Cause`, add a `Resolution` step, link a runbook or dashboard,
  correct the `title`, add `tags`.
- Add operational context RunLore didn't have ("this recurs after every node
  rotation", "owned by the data team").
- Your edits **are** the knowledge — they're what future recalls return.

(Prefer a quick comment over an edit? Comment for discussion, but only the merged
file content is indexed.)

---

## 5. Approve or reject

- **Approve = merge the PR.** The entry is committed to your catalog, re-indexed
  within minutes, and becomes **instant-recall-able** for every future matching
  incident (RunLore answers in milliseconds instead of re-investigating). Add the
  `accepted` label if you want an explicit audit trail.
- **Reject = close the PR.** Use this for transient noise, a wrong or duplicate
  finding, or knowledge you don't want to keep.

### Closing a PR

What a close means depends on its label:

| You close with | Same cause found again |
|---|---|
| no label | not filed for 90 days (`curate.rejection_window`), then filed again |
| `not-kb-worthy` (or `wontfix`) | never filed |
| `needs-work` | filed again at once: you want a better draft |

The table is what RunLore does when `forge.dedup_backend` is `model` (the default) or `jev`. The finding
still reaches chat. An unsure match opens a PR marked as a possible duplicate of the one you
closed. Merged entries and open PRs are compared on their own first, and rejected PRs only when
none of them has the cause, so closing a duplicate does not silence the cause. A PR drafted
before the gate compared causes blocks nothing.

With the `bm25` backend there is no 90 days: the groomer closes a later draft of the
same finding after a plain, `not-kb-worthy` or `wontfix` close, however old the close is.

**RunLore's own closes are not rejections.** The curate passes close stale drafts themselves
(with `bm25`, also duplicates and re-drafts). They add the `runlore-auto-closed` label before
closing, and RunLore reads such a close as housekeeping: it blocks nothing. To reject one of
those drafts yourself, add `not-kb-worthy` to it. To bring it back, reopen it: the next sweep
removes the label. If you reopen a draft and close it again before that sweep, remove the label
yourself, or your close is not counted.

That single merge/close decision **is** "validating a KB entry". There is no
separate approval UI — your Git review *is* the gate.

---

## 6. What happens after you merge

- **Instant recall.** On the next matching incident, RunLore recalls the entry
  (after confirming it against current state and re-verifying it) instead of
  running a full investigation — saving minutes and tokens. On-call sees an explicit
  **⚡ Instant recall** block in chat quoting this entry's cause, its human-reviewed
  resolution, and its resolve-rate — the visible payoff of your review.
- **Outcomes feed back.** RunLore records whether incidents that recalled this
  entry actually resolved. An entry with a poor real-world resolve-rate is
  **automatically decayed out of recall** — so bad knowledge stops being used
  without anyone policing it. (See [the learning loop]({{< relref "learning-loop.md" >}}).)

### `index.md` and `log.md`

Each file can hold one generated block between two marker lines:

```markdown
<!-- runlore:generated:start -->
<!-- runlore:generated:end -->
```

`lore kb index <dir>` rebuilds what is between them from the entries in `<dir>`: `index.md` lists
them by type and title, `log.md` lists the dated ones (frontmatter `timestamp`), newest day first.
Retired entries are left out. Text outside the block is yours, and a file without markers is left
alone.

| Flag | Effect |
|---|---|
| `--init` | adds the block to a file that has none, creating the file if it is missing |
| `--check` | writes nothing, and exits non-zero when a block is out of date |

Nothing runs it on a merge. On GitHub, the [upkeep PR](#the-upkeep-pr) rebuilds both blocks on its own
branch each time it gains a line, so merging it brings them up to date. Otherwise they lag behind
until you run the command.

### The upkeep PR

When `forge.dedup_backend` is `model` or `jev` and a finding matches a merged entry's cause on a
resource the entry does not list, RunLore proposes adding it to the entry's `affected_resources`.
All proposals share one PR, from the branch `runlore/kb-upkeep`, labelled `runlore` and
`runlore-upkeep`. No curate pass closes, rebuilds or labels it: merging it is yours. GitHub only.

| To | Do |
|---|---|
| accept | merge the PR |
| refuse one line | delete the resource from the entry on the branch, and leave the PR description alone |
| refuse all of them | close the PR |

A refused line is not proposed again while the PR is open, nor for 90 days after it is closed or
merged. RunLore remembers it from a hidden marker in the description: removing the marker forgets
the refusal.

Each addition first merges the base branch into `runlore/kb-upkeep`. If that conflicts, nothing is
added until you resolve the conflict on the PR, or merge or close it. RunLore resets the branch only
when no open PR uses it, so do not push work there without one.

---

## 7. Label reference

| Label | Meaning | Set by |
|---|---|---|
| `runlore` | Opened by RunLore | RunLore |
| `runlore-upkeep` | The shared PR that adds affected resources to merged entries | RunLore |
| `runlore-auto-closed` | RunLore closed this PR itself; not a rejection | the groomer; removed if the PR is reopened |
| `not-kb-worthy` | Rejected for good: the same cause is not filed again (`wontfix` does the same) | you |
| `needs-work` | Closed to be revised and resubmitted; a better draft may be filed at once | you |
| `triggered` | Raw finding, not yet reviewed | RunLore |
| `investigating` | A human is working it | you |
| `accepted` | Reviewed & merged knowledge | you (on merge) |
| `solved` | The incident resolved; promote on review | you / the groomer |
| `ready-to-merge` | Safe for a merge: the incident resolved, or the fix's latest verification held and nothing stands against the entry | the groomer, or the verification itself; withdrawn when the evidence flips |
| `security` | The entry touches something security-sensitive; it stays in the queue for a human | you; no machine signal sets it in phase 1 |
| `knowledge-gap` | A pattern recurs but RunLore couldn't solve it — needs a human-authored entry | the groomer |

## 8. The knowledge queue

With a `curate.queue_issue.schedule` (`"<Day> HH:MM"`, UTC; empty is off), RunLore keeps one
issue titled **Knowledge queue** in the KB repository, rewritten by the first sweep past that time
(so `curate.sweeps.mode: "off"` stops it) and by `lore curate queue-issue` at once
(`curate.queue_issue.slack: true` also posts one line linking it). It has three parts:

- **Decide** — the open entry PRs a human must look at, riskiest first and oldest first within a
  risk: `threat` (see The threat check below), `contested` (a standing 👎 links to the PR),
  `contradicts` (the PR carries the possible-duplicate section), `security`, `conflict`, then
  `unverified` (the fix has no held observation) and `verified`. A PR labelled `ready-to-merge` is not listed. Retire, revalidate
  and resolve PRs are entry edits and never appear.
- **Audit** — the place for a sample of what automation merged. For now it reads "Nothing merged
  by automation to sample since the last rewrite."
- **Measures** — entries merged since the last rewrite, the queue's median and oldest age,
  incidents, instant recalls (and how many resolved) and tokens per incident, from the outcome
  ledger. A compacted ledger is flagged, since its counts cover the retained events only.

RunLore rewrites an issue only where it finds its own marker: a human's issue that wears the
`runlore-queue` label is left alone and a new one is filed. With `curate.sweeps.mode: dry-run`
the rewrite is logged and audited, not made. `lore curate queue-issue` ignores `sweeps.mode` and
writes unless given `--dry-run`.

**A rewrite is not only a rewrite.** `lore curate queue-issue` first reconciles labels with the
Queue pass, so a 👎 since the last sweep withdraws `ready-to-merge` and the PR reaches Decide, then
refreshes as described under Conflicts. So it can add and strip `ready-to-merge` and force-push
RunLore's own `runlore/kb-` branches. The scheduled rewrite refreshes the same way, under
`factory.curation.defer` only; without it, a schedule rewrites the issue and rebuilds nothing.

**Ready to merge.** With `factory.curation.defer` on, `ready-to-merge` lands when a PR's fix
held its latest verification and no risk other than `unverified` applies, as well as when the
incident resolves. It is withdrawn when the evidence flips, and `accepted` from a human overrides
it. `security` is applied by a human in phase 1: no machine signal sets it. Removing the label by
hand does not stick: the next sweep or verification puts it back while the evidence still holds, so
to hold a PR back, label it `security` or 👎 it.

**The threat check.** Entries quote logs and alert labels and every factory agent reads them, so a
crafted log line could become a stored injection. With `factory.curation.defer` on, at each Queue
pass and each verification, for a PR that could earn or holds `ready-to-merge`, and at each rewrite,
for each row of Decide, RunLore reads the PR's entry at its head and runs a deterministic, offline
check. It reads the whole text and, because readers get them decoded, every frontmatter value. No
model is called: a model is what the text would attack. Each rule has a name:

| Rule | What it looks for |
|---|---|
| `chat-markup` | Chat or role markup, spaced or split across lines: `<\|im_start\|>`, `[INST]`, `<system>`, `</tool_result>`, `<function_calls>`, `{"role":"system"}`, a turn opening `system:` or `assistant:` |
| `instruction-override` | "ignore previous instructions" and common variants, "you are now", "disregard the above", "do not tell the user", after folding case, spacing, markdown emphasis and `_` or `-` between words |
| `hidden-character` | Unicode format, private-use and control characters other than tab and newline, anywhere |
| `encoded-payload` | Outside a code span: a long base64 or hex run without a SHA's length, or a shorter base64, hex or `\x` run that decodes to what another rule catches |
| `exfiltration` | `curl ... \| sh`, a pipe to a shell, inside a table's cell too, `gh auth token`, a command reading a credentials path such as `~/.aws/credentials`, `/run/secrets/...` or `/etc/shadow` |
| `malformed-frontmatter` | Frontmatter that does not parse, so its values cannot be read |

A hit keeps `ready-to-merge` off, withdraws it from a labelled PR, and lists the PR in Decide as
`threat: <rule>`. That row names the PR by number and carries only the rule's name, never the title,
the evidence or the matched text; open the PR to read the entry. An entry that certainly cannot be
screened counts as a hit, `threat: entry-unreadable`: not exactly one entry, a path outside
`incidents/`, `playbooks/` and `concepts/` or with unusual characters, a file too large to read, or a
file the PR lists that is absent from its head. Any other read failure (a 5xx, a 429) says nothing
about the entry: no label is added, a label already there stays, and the read is retried. In Decide
such a row reads `threat: entry-unreadable (read failed, retrying)` until the next rewrite, since its
text is unknown. It clears by itself, so it needs no `accepted`.

The check never edits or closes a PR, and blocks nothing a human decides: for a false positive, label
the PR `accepted`, which skips the check for as long as the label stands, or merge it yourself. The
same goes for an entry that cannot be screened. When
RunLore writes to the PR again (a resolution, a thread note) it removes `accepted` along with
`ready-to-merge`, since a human has not read that text: apply it again if the new text is fine. A rule
that fires costs a human look, not an entry.

It is a screen for obvious injection, not a proof of safety. Rewording, another language, lookalike
letters, percent-encoding, base64 spaced in groups or shifted by a character with no separator, or a
payload inside a code span all pass it. It
does not read the PR's title and card, or an older PR's `index.md` and `log.md`. It runs at a pass, so `ready-to-merge`
is not bound to a head: a push after a pass stands unscreened until the next one, which an adopter's own
automation on that label must allow for. The intended boundary is that every reader receives entries
as quoted data (RK11), which this check does not establish. Without `defer` the check does not run,
and nothing changes for that install: a write to the PR leaves `accepted` where it is.

**Conflicts.** A PR opened before entry PRs held the entry alone also appends to `index.md` and
`log.md`, so one merge can make every other such PR conflict. Rebuilding one drops those two files
and keeps the entry. It costs four writes and a CI run and restarts its stale
clock. So `lore curate refresh-entries`, like the Queue pass and the queue issue under
`factory.curation.defer`, rebuilds only a PR labelled `ready-to-merge` or, under `defer`, whose fix
held its latest verification, at most 10 a run, and stops if GitHub answers 403 or 429. For any other
PR a human is about to review, `lore curate refresh-entries --pr <n>` rebuilds that one.

Either way, a rebuild happens only when the branch was made by RunLore (`runlore/kb-` and a slug),
every commit is authored by `runlore[bot]`, committed by GitHub's `web-flow` and verified, and the
change is one entry, plus at most those two files. A push to a labelled PR removes `ready-to-merge` first,
so the label never stands on a head nobody verified.

A conflicting PR that is not rebuilt is listed in Decide with the risk `conflict`, unless a higher
risk applies: one with no label and no held evidence, a fork, one with someone else's commit, one
on another branch, or one past the cap, which the next run comes back to (a labelled PR past the cap
keeps its label until then, so it stays out of Decide). Two exceptions keep their other risk: a
rebuild that failed and is retried next run, and a PR not reached because the run stopped on 403 or
429. Clear a session's queue while RunLore is on: a merge needs the refresh before the next one can
follow.

Every `lore curate` subcommand takes `--config <path>` wherever the config is not `runlore.yaml`.

## 9. Optional: the backlog groomer

The backlog groomer keeps the PR queue tidy without you: it **suppresses** re-drafts of
entries you already rejected, **dedups** near-identical PRs, **closes stale** unreviewed
ones after a configurable age, **promotes** `solved`→`ready-to-merge` when the incident
resolved, and opens a **`knowledge-gap`** issue when an unsolved pattern recurs. It only
ever comments/labels/closes — it never merges.

It runs automatically inside the serve pod (leader-only, every 6 h by default) — **in
dry-run first**: check the logs for `curate dry-run: skipped forge write` lines (and the
audit log for `"actor":"curate"` records) to see what it *would* do, then set
`curate.sweeps.mode: apply` to let it act, or `mode: "off"` to silence it. Every
automated action, applied or skipped, lands in the same tamper-evident audit chain as
cluster actions when `actions.audit_log_path` is set. The `lore curate` command remains
available for out-of-server runs. See
[getting-started]({{< relref "getting-started.md#step-7--the-learn-loop-kb-lifecycle--re-runs" >}}).

The groomer also carries on-call feedback into your review: when responders hold
standing 👎 votes on the investigation behind a pending entry (the 👍/👎 buttons
or Matrix reactions on the chat notification), it posts a comment on the open PR — *"On-call
feedback: N standing 👎 votes on the investigation behind this entry"* — naming
the trigger. Treat it as a red flag on check 1/2 above: re-read the `Cause`
against the evidence before merging. The same 👎 also re-arms re-investigation
(it bypasses the recurrence cooldown), so a fresher, possibly corrected
conclusion may arrive while the PR is still open — worth waiting for before you
merge a contested diagnosis. The comment appears once per contested trigger,
even across repeated groomer runs.

---

**In one sentence:** RunLore drafts; CI checks the format; **you** check that the
cause is real, explains the symptom, and is worth keeping — then **merge to teach
it, or close to skip it.**
