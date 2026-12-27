// SPDX-License-Identifier: Apache-2.0

package github

// This file keeps the one pull request that edits merged entries: each proposal adds one
// `affected_resources` ref on the branch runlore/kb-upkeep, and one line to the description.
//
// Each line carries a hidden marker, and the markers are the whole memory: a line a marker
// names is not proposed again while its PR is open, nor for Window after it closed or
// merged. So deleting the line from the entry, or closing the PR, is a human's "no".
//
// The branch name is a constant, so it is reset with a forced ref update once its PR is gone,
// and only then: an open PR may hold a human's commits.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

const (
	upkeepBranch = "runlore/kb-upkeep"
	// upkeepLabel keeps every curate pass off the PR (curate.entryEditLabels).
	upkeepLabel = "runlore-upkeep"
	// autoClosedLabel is curate's mark on a PR RunLore closed itself, which refuses nothing.
	autoClosedLabel     = "runlore-auto-closed"
	defaultUpkeepWindow = 90 * 24 * time.Hour
	// maxAffectedRef is the longest namespace/name Kubernetes admits.
	maxAffectedRef = 63 + 1 + 253
)

var upkeepLabels = []string{"runlore", upkeepLabel}

// reUpkeepPath is a bundle-relative markdown path with nothing a URL, a code span or an HTML
// comment would read as syntax. No segment starts with a dot, so none is "..".
var reUpkeepPath = regexp.MustCompile(`^(?:[A-Za-z0-9_-][A-Za-z0-9._-]*/)*[A-Za-z0-9_-][A-Za-z0-9._-]*\.md$`)

var reUpkeepMarker = regexp.MustCompile(`<!-- runlore-affected: (\{[^\n]*?\}) -->`)

// Upkeep keeps the one shared PR that edits merged entries. Use one per process: its lock is
// what gives two proposals at once a single PR.
type Upkeep struct {
	Client  *Client
	Entries func() []catalog.Entry // the loaded catalog, for index.md and log.md
	Window  time.Duration          // how long closing the PR refuses its lines; 0 means 90 days
	Now     func() time.Time       // nil means time.Now
	mu      sync.Mutex
}

// upkeepLine is one proposed addition, as its marker spells it.
type upkeepLine struct {
	Entry    string `json:"entry"`
	Resource string `json:"resource"`
}

// normalized reduces the resource to the name AddAffectedResource writes, so a marker and a
// later sighting compare by identity.
func (l upkeepLine) normalized() upkeepLine {
	if ns, name, ok := strings.Cut(l.Resource, "/"); ok {
		l.Resource = ns + "/" + providers.NormalizeResourceName(name)
	}
	return l
}

// text is the line of the description: readable, then the marker. json.Marshal escapes "<" and
// ">", and both fields are validated, so neither half can be broken out of.
func (l upkeepLine) text() string {
	m, _ := json.Marshal(l) // two strings: it cannot fail
	return fmt.Sprintf("- `%s` also affects `%s` <!-- runlore-affected: %s -->", l.Entry, l.Resource, m)
}

// upkeepLines reads the markers of a description. Anyone who can edit the PR writes it, so a
// marker only ever refuses a line or names a path that is validated again before use.
func upkeepLines(body string) []upkeepLine {
	var out []upkeepLine
	for _, m := range reUpkeepMarker.FindAllStringSubmatch(body, -1) {
		var l upkeepLine
		if json.Unmarshal([]byte(m[1]), &l) == nil {
			out = append(out, l.normalized())
		}
	}
	return out
}

func upkeepEntryPath(p string) bool {
	return reUpkeepPath.MatchString(p) && catalog.IsEntryFile(path.Base(p)) && !strings.HasPrefix(p, "commons/")
}

type upkeepPRLabel struct {
	Name string `json:"name"`
}

// upkeepPR is one pull request from the upkeep branch.
type upkeepPR struct {
	Number   int             `json:"number"`
	HTMLURL  string          `json:"html_url"`
	State    string          `json:"state"`
	Body     string          `json:"body"`
	ClosedAt *time.Time      `json:"closed_at"`
	Labels   []upkeepPRLabel `json:"labels"`
	Head     struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

func (p upkeepPR) labelled(name string) bool {
	return slices.ContainsFunc(p.Labels, func(l upkeepPRLabel) bool { return l.Name == name })
}

// ProposeAffected adds ref to the merged entry at entryPath, on the shared upkeep PR, opening
// it when there is none. It writes nothing when the base already lists ref, or when a marker
// shows a human has been asked and did not take it. It never merges.
//
// The lock holds within one process. Only the leader replica investigates, so two replicas
// meet only across a leadership change: ref creation, the file's blob sha and GitHub's one
// open PR per branch then fail one of them, which the next sighting retries.
func (u *Upkeep) ProposeAffected(ctx context.Context, entryPath, ref string) error {
	if !upkeepEntryPath(entryPath) {
		return fmt.Errorf("upkeep: %q is not a catalog entry path", entryPath)
	}
	if len(ref) > maxAffectedRef {
		return fmt.Errorf("upkeep: affected resource is %d bytes long", len(ref))
	}
	u.mu.Lock()
	defer u.mu.Unlock()

	c := u.Client
	raw, _, found, err := c.getFile(ctx, entryPath, c.baseBranch)
	if err != nil {
		return err
	}
	if !found || !okf.HasFrontmatter(raw) {
		return fmt.Errorf("upkeep: %s is not an entry on %s", entryPath, c.baseBranch)
	}
	// The same rule as the edit itself validates ref, before anything is written.
	_, changed, err := okf.AddAffectedResource(raw, ref)
	if err != nil {
		return fmt.Errorf("upkeep: %s: %w", entryPath, err)
	}
	if !changed {
		return nil
	}
	line := upkeepLine{Entry: entryPath, Resource: ref}.normalized()

	prs, err := u.pulls(ctx)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if u.refuses(pr, line) {
			slog.Info("upkeep: already proposed, not asking again", "pr", pr.Number, "entry", entryPath, "resource", line.Resource)
			return nil
		}
	}
	if i := slices.IndexFunc(prs, func(pr upkeepPR) bool { return pr.State == "open" }); i >= 0 {
		return u.addToOpen(ctx, prs[i], line)
	}
	return u.open(ctx, line)
}

// refuses reports whether pr carried line and still speaks for it: it is open, or it was closed
// or merged within the window by someone other than RunLore. A merged one counts because the
// base does not list the ref, so a human removed it.
func (u *Upkeep) refuses(pr upkeepPR, line upkeepLine) bool {
	if pr.State != "open" {
		window, now := u.window(), time.Now
		if u.Now != nil {
			now = u.Now
		}
		if pr.labelled(autoClosedLabel) || pr.ClosedAt == nil || now().Sub(*pr.ClosedAt) > window {
			return false
		}
	}
	return slices.Contains(upkeepLines(pr.Body), line)
}

func (u *Upkeep) window() time.Duration {
	if u.Window > 0 {
		return u.Window
	}
	return defaultUpkeepWindow
}

// pulls lists every PR, in any state, whose head is the upkeep branch of this repository.
func (u *Upkeep) pulls(ctx context.Context) ([]upkeepPR, error) {
	c := u.Client
	var out []upkeepPR
	for page := 1; ; page++ {
		var raw []upkeepPR
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?state=all&head=%s&per_page=100&page=%d",
			c.owner, c.repo, url.QueryEscape(c.owner+":"+upkeepBranch), page), nil, &raw); err != nil {
			return nil, fmt.Errorf("upkeep: list pull requests: %w", err)
		}
		for _, pr := range raw {
			// GitHub ignores a head filter it cannot read and lists everything.
			if pr.Head.Ref == upkeepBranch && strings.EqualFold(pr.Head.Repo.FullName, c.owner+"/"+c.repo) {
				out = append(out, pr)
			}
		}
		if len(raw) < 100 {
			return out, nil
		}
	}
}

// addToOpen puts line on the open PR: the base merged in first, never a reset.
func (u *Upkeep) addToOpen(ctx context.Context, pr upkeepPR, line upkeepLine) error {
	c := u.Client
	if !pr.labelled("runlore") || !pr.labelled(upkeepLabel) {
		if err := c.addLabels(ctx, pr.Number, upkeepLabels); err != nil {
			return fmt.Errorf("upkeep: label PR %d: %w", pr.Number, err)
		}
	}
	// Every write below is a push nobody has seen: the labels earned on the old head come off
	// first, and a failed removal means no push.
	for _, label := range []string{"ready-to-merge", "accepted"} {
		if !pr.labelled(label) || (label == "accepted" && !c.RevokeAcceptedOnEdit) {
			continue
		}
		if err := c.ReplaceLabel(ctx, pr.Number, label, ""); err != nil {
			return fmt.Errorf("upkeep: PR %d: removing %s before the push: %w", pr.Number, label, err)
		}
	}
	// 201 merged and 204 nothing to merge are both success. 409 is a conflict a human resolves.
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/merges", c.owner, c.repo),
		map[string]any{"base": upkeepBranch, "head": c.baseBranch}, nil); err != nil {
		return fmt.Errorf("upkeep: merge %s into %s (resolve a conflict on PR %d): %w", c.baseBranch, upkeepBranch, pr.Number, err)
	}
	if err := u.commit(ctx, line); err != nil {
		return err
	}
	u.rebuild(ctx, append(upkeepLines(pr.Body), line))

	// Read again, so an edit made to the description during these calls is kept.
	var now upkeepPR
	at := fmt.Sprintf("/repos/%s/%s/pulls/%d", c.owner, c.repo, pr.Number)
	if err := c.do(ctx, http.MethodGet, at, nil, &now); err != nil {
		return err
	}
	if now.State != "open" {
		return fmt.Errorf("upkeep: PR %d is %q: %w", pr.Number, now.State, providers.ErrPRNotOpen)
	}
	if slices.Contains(upkeepLines(now.Body), line) {
		return nil
	}
	// The description may hold a human's words: they go back as they are, and only the line is new.
	body := redact.Verbatim(strings.TrimRight(now.Body, "\r\n") + "\n" + redact.Emails(line.text()))
	return c.do(ctx, http.MethodPatch, at, map[string]any{"body": body}, nil)
}

// open starts the branch over from the base and opens the PR.
func (u *Upkeep) open(ctx context.Context, line upkeepLine) error {
	c := u.Client
	if err := u.freshBranch(ctx); err != nil {
		return err
	}
	if err := u.commit(ctx, line); err != nil {
		return err
	}
	u.rebuild(ctx, []upkeepLine{line})

	body := fmt.Sprintf("Resources RunLore saw merged entries' causes affect. Each line below adds one.\n\n"+
		"To refuse one, delete it from the entry on this branch and leave this description as it is. "+
		"Closing this pull request refuses every line in it for %d days.\n\n%s",
		int(math.Ceil(u.window().Hours()/24)), line.text())
	var out upkeepPR
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls", c.owner, c.repo),
		map[string]any{"title": "KB upkeep: affected resources", "head": upkeepBranch, "base": c.baseBranch, "body": body}, &out); err != nil {
		return fmt.Errorf("upkeep: open PR: %w", err)
	}
	// Not best-effort: the label is what keeps the passes off it. The next new line labels it.
	if err := c.addLabels(ctx, out.Number, upkeepLabels); err != nil {
		return fmt.Errorf("upkeep: %s is open but unlabelled: %w", out.HTMLURL, err)
	}
	return nil
}

// freshBranch makes the upkeep branch the base: created, or a leftover one reset.
func (u *Upkeep) freshBranch(ctx context.Context) error {
	c := u.Client
	base, err := c.branchHead(ctx, c.baseBranch)
	if err != nil {
		return err
	}
	_, err = c.branchHead(ctx, upkeepBranch)
	if isNotFound(err) {
		return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/refs", c.owner, c.repo),
			map[string]any{"ref": "refs/heads/" + upkeepBranch, "sha": base}, nil)
	}
	if err != nil {
		return err
	}
	// Checked again right before the forced write, as RebuildEntryPR does: REST has no
	// compare-and-swap on a ref.
	prs, err := u.pulls(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(prs, func(pr upkeepPR) bool { return pr.State == "open" }) {
		return errors.New("upkeep: a pull request now uses the branch; not resetting it")
	}
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", c.owner, c.repo, upkeepBranch),
		map[string]any{"sha": base, "force": true}, nil)
}

// commit writes line's ref into the entry on the upkeep branch. An entry that lists it already
// is left as it is: an earlier call committed and then failed to write the description.
func (u *Upkeep) commit(ctx context.Context, line upkeepLine) error {
	c := u.Client
	raw, sha, found, err := c.getFile(ctx, line.Entry, upkeepBranch)
	if err != nil {
		return err
	}
	if !found || !okf.HasFrontmatter(raw) {
		return fmt.Errorf("upkeep: %s is not an entry on %s", line.Entry, upkeepBranch)
	}
	out, changed, err := okf.AddAffectedResource(raw, line.Resource)
	if err != nil {
		return fmt.Errorf("upkeep: %s on %s: %w", line.Entry, upkeepBranch, err)
	}
	if !changed {
		return nil
	}
	return c.putFile(ctx, line.Entry, upkeepBranch, sha, "runlore: "+line.Entry+" also affects "+line.Resource, out)
}

// rebuild regenerates index.md and log.md on the branch from the catalog, with the entries
// this PR edits read from the branch. Best-effort: a failure is logged and keeps the proposal.
func (u *Upkeep) rebuild(ctx context.Context, edited []upkeepLine) {
	if u.Entries == nil {
		return
	}
	entries := slices.Clone(u.Entries())
	// An empty catalog is one not loaded yet: rebuilding from it would empty both files.
	if !slices.ContainsFunc(entries, func(e catalog.Entry) bool { return !e.Commons }) {
		return
	}
	c := u.Client
	seen := map[string]bool{}
	for _, l := range edited {
		i := slices.IndexFunc(entries, func(e catalog.Entry) bool { return !e.Commons && e.Path == l.Entry })
		if i < 0 || seen[l.Entry] || !upkeepEntryPath(l.Entry) {
			continue
		}
		seen[l.Entry] = true
		raw, _, found, err := c.getFile(ctx, l.Entry, upkeepBranch)
		if err != nil || !found {
			slog.Warn("upkeep: entry not read from the branch; listing it as loaded", "entry", l.Entry, "err", err)
			continue
		}
		overlayListing(&entries[i], raw)
	}
	for _, f := range []struct {
		name  string
		build func([]byte, []catalog.Entry) ([]byte, bool)
	}{{"index.md", okf.BuildIndex}, {"log.md", okf.BuildLog}} {
		raw, sha, found, err := c.getFile(ctx, f.name, upkeepBranch)
		if err != nil {
			slog.Warn("upkeep: generated file not rebuilt", "file", f.name, "err", err)
			continue
		}
		if !found {
			continue
		}
		out, ok := f.build(raw, entries)
		out = redact.EmailsAdded(raw, out)
		if !ok || string(out) == string(raw) {
			continue
		}
		if err := c.putFile(ctx, f.name, upkeepBranch, sha, "runlore: rebuild "+f.name, out); err != nil {
			slog.Warn("upkeep: generated file not rebuilt", "file", f.name, "err", err)
		}
	}
}

// overlayListing sets on e what index.md and log.md show of an entry, as raw spells it.
func overlayListing(e *catalog.Entry, raw []byte) {
	fm, _ := catalog.SplitFrontmatter(raw)
	var meta struct {
		Type        string `yaml:"type"`
		Title       string `yaml:"title"`
		Description string `yaml:"description"`
		Timestamp   string `yaml:"timestamp"`
		Status      string `yaml:"status"`
	}
	if yaml.Unmarshal(fm, &meta) != nil {
		return
	}
	e.Type, e.Title, e.Description = meta.Type, meta.Title, meta.Description
	e.Timestamp, e.Status = meta.Timestamp, meta.Status
}
