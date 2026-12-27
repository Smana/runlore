// SPDX-License-Identifier: Apache-2.0

package gitlab

// This file mirrors internal/forge/github/noteappend.go: one further commit
// onto a merge request RunLore itself opened, appending an operator note to the
// KB entry that merge request carries — because a comment lives in the forge's
// conversation, which the catalog never indexes, and only the entry becomes
// knowledge when the request merges.
//
// "Mirrors" is a claim about the SAFETY PROPERTIES, not only about the shape.
// Every guard the GitHub sibling has, this has; where GitLab spells one
// differently the difference is stated AT the guard rather than left for a
// reader to infer from its absence.
//
// That sentence has been false twice, both times because the sentence was
// cheaper to write than the guard, so it is worth naming what it now covers:
//
//   - last_commit_id, which an earlier version omitted outright, then sent only
//     when the read happened to return one — so an absent value silently
//     downgraded the Commits API to an unconditional overwrite, the very
//     read-modify-write revert the field exists to prevent. commitEntry now
//     refuses instead.
//   - the truncated-listing refusal, which had no GitLab spelling at all.
//     GitHub's is a full-page check; `/changes` is not paginated, so a full page
//     is not a signal here and its absence was not safety. Read `overflow` and
//     changes_count below.
//
// The rule this file works under: a guard the sibling has is either present
// here, or the sentence above is edited. Not the third thing.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// maxChangedPaths is the ceiling on how large a merge request this will commit
// into. Deliberately the same number as github.prFilesPerPage so the two forges
// refuse the identically shaped request, but it is NOT the same kind of number:
// GitHub's is a page size doing double duty, while `/changes` takes no page
// parameter, so this one is only the sanity ceiling. A RunLore curation request
// changes one file, or three if it predates entry-only PRs (index.md, log.md).
const maxChangedPaths = 100

// AppendToEntryOnPR appends body to the KB entry file carried by the merge
// request with this iid, as one further commit on that merge request's OWN
// source branch. It never touches the target branch and never merges.
//
// key identifies this note for idempotency (see okf.NoteMarker); an entry
// already carrying it makes this a no-op reporting success.
//
// Three calls where GitHub needs four, and the saving is real rather than paid
// for in safety: `/changes` returns the merge request AND its changed paths
// together, and the non-raw repository-files endpoint returns the entry's
// content AND the last_commit_id the write needs, so neither fact costs its own
// round trip.
//
// `/changes` is GitLab's older single-MR-changes endpoint, deprecated in 15.7 in
// favour of `/diffs` and still served (removal is scheduled for API v5, which
// does not exist). It is used deliberately: `/diffs` returns the diffs ALONE, so
// it would need a second call for source_branch and state. If v5 ever lands,
// this becomes four calls.
//
// Failures are returned rather than swallowed, and providers.ErrPRNotOpen is
// distinguished from the rest for the reason the GitHub sibling gives: it is the
// one failure on which the caller's comment fallback would be lost too.
func (c *Client) AppendToEntryOnPR(ctx context.Context, number int, body, key string) error {
	// neutralizeImages for the same reason renderEntry applies it to a first
	// draft — see github.Client.AppendToEntryOnPR for the full argument; the
	// appended block is untrusted text landing on a page a reviewer opens.
	block := okf.WithNoteMarker(neutralizeImages(body), key)
	_, err := c.editEntryOnPR(ctx, number, false, func(entry string) string { return "runlore: append operator note to " + entry },
		func(raw []byte) ([]byte, bool, error) {
			if okf.HasNoteMarker(raw, key) {
				// Already recorded: a replayed chat delivery, or a retry of a write whose
				// response was lost. Reporting success is honest — the note is in the entry
				// — and appending it again would duplicate it permanently.
				return raw, false, nil
			}
			return okf.AppendBlock(raw, block), true, nil
		})
	return err
}

// EditEntryOnPR runs edit over the entry an open merge request RunLore opened carries
// and, when edit reports a change, commits the result onto its source branch under
// message. It returns whether it pushed. Same guards as AppendToEntryOnPR, plus the
// request must be RunLore's (label and runlore/ branch). Unlike GitHub no label comes
// off first: no RunLore pass puts ready-to-merge on a merge request. An edit must be
// idempotent: after a failed commit it is run once more over what is on the branch,
// and "no change" means the write landed.
func (c *Client) EditEntryOnPR(ctx context.Context, number int, message string, edit func([]byte) ([]byte, bool, error)) (bool, error) {
	return c.editEntryOnPR(ctx, number, true, func(string) string { return message }, edit)
}

// editEntryOnPR is the shared read-edit-commit. ownOnly makes it refuse a merge
// request RunLore did not open.
func (c *Client) editEntryOnPR(ctx context.Context, number int, ownOnly bool, message func(entry string) string, edit func([]byte) ([]byte, bool, error)) (bool, error) {
	var mr struct {
		State           string   `json:"state"`
		Labels          []string `json:"labels"`
		SourceBranch    string   `json:"source_branch"`
		SourceProjectID int64    `json:"source_project_id"`
		TargetProjectID int64    `json:"target_project_id"`
		// Overflow is GitLab's truncation signal, and ChangesCount the count it
		// computed for itself — both read below, because a listing that was cut is
		// not a listing to choose a file to rewrite out of.
		Overflow     bool   `json:"overflow"`
		ChangesCount string `json:"changes_count"`
		Changes      []struct {
			NewPath string `json:"new_path"`
		} `json:"changes"`
	}
	if err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/projects/%s/merge_requests/%d/changes", c.projectSeg(), number), nil, &mr); err != nil {
		return false, err
	}
	// Re-checked out of a response this call already makes — see the GitHub
	// sibling for why the caller's check one round trip ago is not enough. GitLab
	// spells the open state "opened"; "closed", "merged" and "locked" all mean
	// finished.
	if mr.State != "opened" {
		return false, fmt.Errorf("gitlab MR %d is %q: %w", number, mr.State, providers.ErrPRNotOpen)
	}
	if mr.SourceBranch == "" {
		return false, fmt.Errorf("gitlab MR %d: no source branch to commit onto", number)
	}
	if ownOnly && (!slices.Contains(mr.Labels, "runlore") || !strings.HasPrefix(mr.SourceBranch, "runlore/")) {
		return false, fmt.Errorf("gitlab MR %d (branch %q, labels %v): %w", number, mr.SourceBranch, mr.Labels, providers.ErrNotRunLorePR)
	}
	// The GitLab spelling of GitHub's fork check. source_branch is a bare branch
	// name while every write below addresses c.projectPath, so for a merge
	// request opened from a FORK the branch named lives in another project —
	// commonly "main" — and this would commit onto the configured project's own
	// main. Comparing the two project ids needs no extra lookup and no knowledge
	// of either id: on a same-project merge request they are equal by
	// construction.
	// Two ids GitLab did not send compare EQUAL, which is the one input on which
	// "the ids match" stops meaning "same-project merge request" — and the branch
	// named would then be committed onto c.projectPath regardless of where it
	// lives. GitHub's fork guard fails closed on its missing field for free (an
	// absent full_name never equals the configured owner/repo); this comparison
	// does not, so the absence is refused explicitly.
	if mr.SourceProjectID == 0 || mr.TargetProjectID == 0 {
		return false, fmt.Errorf("gitlab MR %d: response names no source/target project (source %d, target %d); refusing to commit without knowing which project the source branch is in",
			number, mr.SourceProjectID, mr.TargetProjectID)
	}
	if mr.SourceProjectID != mr.TargetProjectID {
		return false, fmt.Errorf("gitlab MR %d: source branch is in project %d, not the target project %d (fork); refusing to commit",
			number, mr.SourceProjectID, mr.TargetProjectID)
	}
	// The GitLab spelling of GitHub's truncated-listing refusal, which is where
	// the two most needed stating apart: GitHub reads truncation off a FULL PAGE,
	// because its file listing is paginated. `/changes` takes no page parameter at
	// all (only access_raw_diffs and unidiff), so there is no full page to notice
	// and its absence is not safety. GitLab truncates on DIFF SIZE instead — max
	// files, max lines, max patch bytes — and reports that it did in `overflow`. A
	// merge request of five huge files can come back holding two changes, far under
	// any count ceiling, and okf.EntryFile would resolve "the one .md" out of that
	// fraction with no way to know it did — the outcome its own doc calls strictly
	// worse than refusing.
	if mr.Overflow {
		return false, fmt.Errorf("gitlab MR %d: the changes listing overflowed GitLab's diff limits and is truncated; refusing to pick an entry from it", number)
	}
	// The half that does not depend on `overflow` being emitted. changes_count is
	// the count GitLab computed for ITSELF, so it disagreeing with the array handed
	// over says the array is not the whole listing. It is a string because it is
	// capped: past the file limit GitLab answers "1000+", which does not parse.
	// Empty does not parse either, and is GitLab's documented "the diff is still
	// being computed" — not a statement that this listing is complete, so it is
	// refused rather than read as agreement.
	if n, err := strconv.Atoi(mr.ChangesCount); err != nil || n != len(mr.Changes) {
		return false, fmt.Errorf("gitlab MR %d: changes_count %q does not account for the %d changed paths returned; refusing to pick an entry from a listing that may be cut",
			number, mr.ChangesCount, len(mr.Changes))
	}
	// The other thing GitHub's full page refuses, independently of truncation: a
	// merge request this large is not a RunLore curation request, so whichever file
	// okf.EntryFile resolves is a file somebody else is changing.
	if len(mr.Changes) >= maxChangedPaths {
		return false, fmt.Errorf("gitlab MR %d: %d changed paths; not a curation merge request, refusing to pick an entry from it", number, len(mr.Changes))
	}
	changed := make([]string, 0, len(mr.Changes))
	for _, ch := range mr.Changes {
		changed = append(changed, ch.NewPath)
	}
	entry, err := okf.EntryFile(changed)
	if err != nil {
		return false, fmt.Errorf("gitlab MR %d: %w", number, err)
	}

	// Read the entry on the merge request's OWN branch: it does not exist on the
	// target branch until the request merges.
	raw, lastCommit, found, err := c.getEntryFile(ctx, entry, mr.SourceBranch)
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("gitlab MR %d: entry %s is not on branch %s", number, entry, mr.SourceBranch)
	}
	// Never write blind — okf.AppendBlock returns the block ALONE when what it is
	// appending to is empty, so a read that yields nothing while reporting success
	// would replace the entry with one note. See okf.HasFrontmatter.
	if !okf.HasFrontmatter(raw) {
		return false, fmt.Errorf("gitlab MR %d: %s on branch %s does not read as a catalog entry; refusing to rewrite it", number, entry, mr.SourceBranch)
	}
	edit = redact.EmailsEdit(edit)
	out, edited, err := edit(raw)
	if err != nil || !edited {
		return false, err
	}
	if err := c.commitEntry(ctx, entry, mr.SourceBranch, lastCommit, message(entry), string(out)); err != nil {
		return c.editLanded(ctx, entry, mr.SourceBranch, edit, err)
	}
	return true, nil
}

// getEntryFile reads a file's bytes AND the id of the last commit that touched
// it, at ref, via the non-raw repository-files endpoint.
//
// It reads the non-raw endpoint because of that second return value.
// The Commits API overwrites a file UNCONDITIONALLY unless the update action
// carries last_commit_id, and this whole call is a read-modify-write: without it
// a reviewer fixing a typo in the web IDE has their commit silently reverted by
// the next note in the thread, with nothing anywhere reporting that it happened.
// GitHub's sibling gets that property from the blob sha its contents API hands
// back; this file claims to mirror GitHub's guarantees, so it has to hold the
// property rather than resemble it.
//
// The cost over /raw is one base64 decode, and it buys the concurrency control
// AND the encoding check in the same call rather than a second round trip.
// A 404 is not an error: found=false says the file is absent.
func (c *Client) getEntryFile(ctx context.Context, path, ref string) (data []byte, lastCommit string, found bool, err error) {
	var out struct {
		Content      string `json:"content"`
		Encoding     string `json:"encoding"`
		LastCommitID string `json:"last_commit_id"`
	}
	err = c.do(ctx, http.MethodGet,
		fmt.Sprintf("/projects/%s/repository/files/%s?ref=%s", c.projectSeg(), url.PathEscape(path), url.QueryEscape(ref)), nil, &out)
	if isNotFound(err) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	// Checked, not assumed, for the reason github.getFile states at length: a
	// read that reports success while handing back nothing turns an append into a
	// replacement.
	if out.Encoding != "base64" {
		return nil, "", false, fmt.Errorf("gitlab GET %s: unsupported content encoding %q", path, out.Encoding)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return nil, "", false, err
	}
	return raw, out.LastCommitID, true, nil
}

// commitEntry writes content back to path on branch as one update action,
// refusing if anything committed to that file since lastCommit — and refusing
// outright if there is no lastCommit to write against.
//
// GitLab answers a stale last_commit_id with 400 ("You are attempting to update
// a file that has changed since you started editing it"), which is exactly the
// outcome wanted: the racing writer keeps their commit, and this note goes down
// the caller's comment fallback instead of overwriting them.
func (c *Client) commitEntry(ctx context.Context, path, branch, lastCommit, message, content string) error {
	// Refused rather than sent without it. An action carrying no last_commit_id is
	// not a weaker write, it is a different one: GitLab applies it unconditionally,
	// which turns this read-modify-write into exactly the silent revert the whole
	// file exists to avoid. The check lives here, at the only place that builds the
	// action, so no caller can reintroduce the downgrade by passing "".
	if lastCommit == "" {
		return fmt.Errorf("gitlab commit %s on %s: no last_commit_id to write against; refusing an unconditional overwrite", path, branch)
	}
	action := map[string]any{
		"action":         "update",
		"file_path":      path,
		"content":        content,
		"last_commit_id": lastCommit,
	}
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/projects/%s/repository/commits", c.projectSeg()), map[string]any{
		"branch":         branch,
		"commit_message": message,
		"actions":        []map[string]any{action},
	}, nil)
}

// editLanded turns "the commit reported an error" into "the commit reported an error
// AND the edit is not there", by looking. Same defect and same reasoning as
// github.Client.editLanded: a lost RESPONSE to a commit GitLab already applied would
// otherwise be reported as a failure. A failure to re-read returns the original error.
func (c *Client) editLanded(ctx context.Context, entry, branch string, edit func([]byte) ([]byte, bool, error), commitErr error) (bool, error) {
	raw, _, found, err := c.getEntryFile(ctx, entry, branch)
	if err != nil || !found {
		return false, commitErr
	}
	if _, changed, err := edit(raw); err != nil || changed {
		return false, commitErr
	}
	return true, nil
}
