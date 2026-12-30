// SPDX-License-Identifier: Apache-2.0

// Package revertpr implements the pure-Go, deterministic Git-revert Draft PR/MR
// executor for the approve-only "revert_pr" action. It constructs an exact
// inverse commit over the forge API (no git CLI binary) for a single
// server-observed GitOps commit on the default branch, failing closed on merge
// commits, root commits, oversized diffs (>50 files), protected paths, submodules,
// or later edits. It reads Git trees, never a file list the forge may cut.
package revertpr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

const (
	// maxRevertFiles bounds the blast radius of a single deterministic revert.
	maxRevertFiles = 50
	// maxNamed bounds the files a refusal names.
	maxNamed = 5
	// branchPrefix prefixes every branch created by revert_pr.
	branchPrefix = "runlore/revert-"
)

// OnOpenedFunc is an optional callback invoked after a Draft revert PR/MR is
// created or an existing open one is reused.
type OnOpenedFunc func(ctx context.Context, act providers.Action, prURL string, reused bool)

// Option configures an Executor.
type Option func(*Executor)

// WithAuditor attaches an audit logger for idempotency/reuse records.
func WithAuditor(aud audit.Auditor) Option {
	return func(e *Executor) { e.aud = aud }
}

// WithLogger attaches a structured logger.
func WithLogger(log *slog.Logger) Option {
	return func(e *Executor) { e.log = log }
}

// WithOnOpened registers a callback invoked with the opened (or reused) Draft PR URL.
func WithOnOpened(fn OnOpenedFunc) Option {
	return func(e *Executor) { e.onOpened = fn }
}

// Executor runs approved revert_pr actions deterministically over a forge API.
type Executor struct {
	forge          providers.RevertForge
	allowedRepos   []string
	protectedPaths []string
	aud            audit.Auditor
	log            *slog.Logger
	onOpened       OnOpenedFunc
}

var (
	_ action.Executor    = (*Executor)(nil)
	_ action.Preflighter = (*Executor)(nil)
)

// New builds a pure-Go revert_pr Executor. allowedRepos is enforced as defense
// in depth at execution time (empty permits nothing). protectedPaths are
// appended to the built-in protected path rules.
func New(forge providers.RevertForge, allowedRepos, protectedPaths []string, opts ...Option) *Executor {
	e := &Executor{
		forge:          forge,
		allowedRepos:   slices.Clone(allowedRepos),
		protectedPaths: slices.Clone(protectedPaths),
		aud:            audit.Nop{},
		log:            slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if e.aud == nil {
		e.aud = audit.Nop{}
	}
	if e.log == nil {
		e.log = slog.Default()
	}
	return e
}

// Preflight runs every check of Execute with reading requests only, so an action that would
// be refused is never offered for approval.
func (e *Executor) Preflight(ctx context.Context, a providers.Action) error {
	_, err := e.check(ctx, a)
	return err
}

// Execute validates all deterministic revert invariants and opens (or reuses) a
// Draft revert PR/MR for a single server-observed GitOps commit.
func (e *Executor) Execute(ctx context.Context, a providers.Action) error {
	p, err := e.check(ctx, a)
	if err != nil {
		return err
	}
	a.Revert.Branch = p.req.BaseBranch
	if p.openURL != "" {
		a.Revert.ResultURL = p.openURL
		if err := e.aud.Log(audit.Record{
			Actor:    "revert_pr",
			Op:       a.Op,
			Target:   p.req.Repo + "@" + p.short,
			Cluster:  a.Cluster,
			Decision: audit.DecisionExecuted,
			Reason:   "reused_existing_pr: " + p.openURL,
		}); err != nil {
			e.log.Error("revert_pr reuse not recorded", "repo", p.req.Repo, "url", p.openURL, "err", err)
		}
		e.log.Info("revert_pr reused existing open Draft PR", "repo", p.req.Repo, "branch", p.req.HeadBranch, "url", p.openURL)
		if e.onOpened != nil {
			e.onOpened(ctx, a, p.openURL, true)
		}
		return nil
	}

	subject := commitSubject(p.message, p.short)
	req := p.req
	req.CommitMessage = fmt.Sprintf("Revert %q\n\nThis reverts commit %s.", subject, p.sha)
	req.Title = fmt.Sprintf("Revert %q", subject)
	req.Body = renderPRBody(a, p.sha, subject)

	if !p.branchReady {
		if err := e.forge.CreateRevertBranch(ctx, req); err != nil {
			return e.unreadable("create the revert branch", err)
		}
		// Read back before asking anyone to review: a forge may change a mode or a line ending.
		written, found, err := e.forge.BranchHead(ctx, req.Repo, req.HeadBranch)
		if err != nil {
			return e.unreadable("read the revert branch", err)
		}
		if !found {
			return fmt.Errorf("revertpr: branch %s is missing after it was written", req.HeadBranch)
		}
		if err := e.verifyBranch(ctx, p, written); err != nil {
			return err
		}
	}
	prURL, _, err := e.forge.CreateRevertDraftPR(ctx, req)
	if err != nil {
		return e.unreadable("open the draft pull request", err)
	}
	a.Revert.ResultURL = prURL
	e.log.Info("revert_pr opened Draft PR", "repo", req.Repo, "branch", req.HeadBranch, "url", prURL)
	if e.onOpened != nil {
		e.onOpened(ctx, a, prURL, false)
	}
	return nil
}

// plan is what the checks found out: what Execute may write.
type plan struct {
	req         providers.RevertPRRequest // without its texts
	sha, short  string
	message     string
	changes     []change // what the reverted commit did
	openURL     string   // an open pull request that is exactly this revert
	branchReady bool     // a branch already holds the exact revert
}

// check holds every refusal and only reads. Preflight and Execute both go through it.
func (e *Executor) check(ctx context.Context, a providers.Action) (plan, error) {
	var p plan
	if a.Op != "revert_pr" {
		return p, fmt.Errorf("revertpr: unsupported op %q", a.Op)
	}
	if e.forge == nil {
		return p, fmt.Errorf("revertpr: revert forge client is not configured")
	}
	if a.Revert == nil || strings.TrimSpace(a.Revert.Repo) == "" || strings.TrimSpace(a.Revert.CommitSHA) == "" {
		return p, fmt.Errorf("revertpr: missing server-resolved revert target")
	}
	repo := strings.TrimSpace(a.Revert.Repo)
	sha := strings.TrimSpace(a.Revert.CommitSHA)
	if !repoAllowed(repo, e.allowedRepos) {
		return p, fmt.Errorf("revertpr: repo %q is not in allowed_repos", repo)
	}
	// owner/repo alone would match a repository of the same name on another forge.
	if !onHost(a.Revert.RepoURL, e.forge.WebHost(), repo) {
		return p, fmt.Errorf("revertpr: repo %q is not on the forge's host %q", repo, e.forge.WebHost())
	}
	if len(sha) < 7 {
		return p, fmt.Errorf("revertpr: commit SHA %q is too short", sha)
	}
	p.short = sha[:min(len(sha), 12)]
	p.req = providers.RevertPRRequest{Repo: repo, HeadBranch: branchPrefix + p.short}

	branch, head, err := e.forge.DefaultBranch(ctx, repo)
	if err != nil {
		return p, e.unreadable("read the default branch", err)
	}
	if head == "" {
		return p, fmt.Errorf("revertpr: default branch %s has no head commit", branch)
	}
	p.req.BaseBranch, p.req.BaseSHA = branch, head

	open, err := e.forge.FindOpenPRsByHead(ctx, repo, p.req.HeadBranch)
	if err != nil {
		return p, e.unreadable("look for an open pull request", err)
	}
	p, err = e.checkCommit(ctx, p, sha)
	if len(open) == 0 {
		return p, err
	}
	// A pull request is already open from the branch: it is this revert, or it is refused by name.
	i := max(0, slices.IndexFunc(open, func(pr providers.OpenPR) bool { return pr.BaseBranch == branch }))
	var unread *forgeError
	switch pr := open[i]; {
	case errors.As(err, &unread):
		return p, err
	case err != nil:
		return p, fmt.Errorf("%w; pull request %s is open from branch %s and is not used", err, pr.URL, p.req.HeadBranch)
	case !p.branchReady:
		return p, fmt.Errorf("revertpr: the open pull request %s is not used: its branch %s is missing", pr.URL, p.req.HeadBranch)
	case pr.BaseBranch != branch:
		return p, fmt.Errorf("revertpr: the open pull request %s is not used: it would merge into %s, not into the default branch %s; close it to try again",
			pr.URL, pr.BaseBranch, branch)
	default:
		p.openURL = pr.URL
		return p, nil
	}
}

// checkCommit checks the commit to revert, plans the inverse, and checks the revert branch
// when there is one.
func (e *Executor) checkCommit(ctx context.Context, p plan, sha string) (plan, error) {
	repo, branch, head := p.req.Repo, p.req.BaseBranch, p.req.BaseSHA
	detail, err := e.forge.CommitDetail(ctx, repo, sha)
	if err != nil {
		return p, e.unreadable("read commit "+p.short, err)
	}
	if !strings.HasPrefix(strings.ToLower(detail.SHA), strings.ToLower(sha)) {
		return p, fmt.Errorf("revertpr: %s does not name one commit", p.short)
	}
	switch len(detail.Parents) {
	case 0:
		return p, fmt.Errorf("revertpr: refusing commit %s with 0 parents (root commit)", p.short)
	case 1:
	default:
		return p, fmt.Errorf("revertpr: refusing merge commit %s (%d parents)", p.short, len(detail.Parents))
	}
	p.sha, p.message = detail.SHA, detail.Message
	onBranch, err := e.contains(ctx, repo, detail.SHA, head)
	if err != nil {
		return p, e.unreadable("compare commit "+p.short+" with "+branch, err)
	}
	if !onBranch {
		return p, fmt.Errorf("revertpr: commit %s is not on the default branch %s", p.short, branch)
	}

	trees := e.trees(ctx, repo)
	if p.changes, err = trees.diff(detail.Parents[0], detail.SHA); err != nil {
		return p, refusal("revertpr: refusing commit "+p.short, err)
	}
	if len(p.changes) == 0 {
		return p, fmt.Errorf("revertpr: refusing commit %s with no changed files", p.short)
	}
	for _, c := range p.changes {
		if reason, blocked := isProtectedPath(c.path, e.protectedPaths); blocked {
			return p, fmt.Errorf("revertpr: refusing commit %s: file %q matches protected path (%s)", p.short, c.path, reason)
		}
	}

	// No later edit: every file the commit touched is still as the commit left it.
	var edited []string
	for _, c := range p.changes {
		then, err := trees.at(detail.SHA, c.path)
		if err != nil {
			return p, refusal("revertpr", err)
		}
		now, err := trees.at(head, c.path)
		if err != nil {
			return p, refusal("revertpr", err)
		}
		if then != now {
			edited = append(edited, c.path)
		}
	}
	if len(edited) > 0 {
		more := ""
		if len(edited) > maxNamed {
			more = fmt.Sprintf(" and %d more", len(edited)-maxNamed)
			edited = edited[:maxNamed]
		}
		return p, fmt.Errorf("revertpr: refusing commit %s: later edits on %s for %s%s", p.short, branch, strings.Join(edited, ", "), more)
	}

	for _, c := range p.changes {
		f := providers.RevertFileAction{
			Path: c.path, Delete: c.before.SHA == "",
			Mode: c.before.Mode, SHA: c.before.SHA, BaseMode: c.after.Mode,
		}
		if err := e.forge.CheckRevertFile(f); err != nil {
			return p, fmt.Errorf("revertpr: refusing commit %s: %w", p.short, err)
		}
		p.req.Files = append(p.req.Files, f)
	}

	existing, found, err := e.forge.BranchHead(ctx, repo, p.req.HeadBranch)
	if err != nil {
		return p, e.unreadable("read the revert branch", err)
	}
	if found {
		if err := e.verifyBranch(ctx, p, existing); err != nil {
			return p, err
		}
		p.branchReady = true
	}
	return p, nil
}

func (e *Executor) contains(ctx context.Context, repo, commit, head string) (bool, error) {
	if strings.EqualFold(commit, head) {
		return true, nil
	}
	return e.forge.IsAncestor(ctx, repo, commit, head)
}

// verifyBranch accepts the revert branch only when it is one commit on the default branch's
// history that does exactly the inverse of the reverted commit. It never changes the branch.
func (e *Executor) verifyBranch(ctx context.Context, p plan, tip string) error {
	other := fmt.Errorf("revertpr: branch %s does not hold exactly this revert; it is left as it is, delete it to try again", p.req.HeadBranch)
	detail, err := e.forge.CommitDetail(ctx, p.req.Repo, tip)
	if err != nil {
		return e.unreadable("read the revert branch", err)
	}
	if len(detail.Parents) != 1 {
		return other
	}
	onBranch, err := e.contains(ctx, p.req.Repo, detail.Parents[0], p.req.BaseSHA)
	if err != nil {
		return e.unreadable("compare the revert branch with "+p.req.BaseBranch, err)
	}
	if !onBranch {
		return other
	}
	got, err := e.trees(ctx, p.req.Repo).diff(detail.Parents[0], tip)
	if err != nil {
		return refusal(other.Error(), err)
	}
	want := slices.Clone(p.changes)
	for i := range want {
		want[i].before, want[i].after = want[i].after, want[i].before
	}
	if !slices.Equal(got, want) {
		return other
	}
	return nil
}

// refusal prefixes a reason, except the forge's failures, which already read whole.
func refusal(prefix string, err error) error {
	var fe *forgeError
	if errors.As(err, &fe) {
		return fe
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// forgeError keeps the forge's answer, which is long and written by the server, out of what
// people read. The log has it.
type forgeError struct {
	what string
	err  error
}

func (e *forgeError) Error() string {
	return "revertpr: cannot " + e.what + " (the RunLore log has the forge's answer)"
}

func (e *forgeError) Unwrap() error { return e.err }

func (e *Executor) unreadable(what string, err error) error {
	e.log.Warn("revert_pr forge request failed", "what", what, "err", err)
	return &forgeError{what: what, err: err}
}

func renderPRBody(a providers.Action, sha, subject string) string {
	var b strings.Builder
	b.WriteString("## Deterministic GitOps Revert (Draft)\n\n")
	fmt.Fprintf(&b, "This Draft PR deterministically reverts commit `%s` (%s) by restoring each touched file to its exact parent blob.\n\n", sha, redact.Secrets(subject))
	if a.Revert != nil {
		if a.Revert.ProvenanceURL != "" {
			fmt.Fprintf(&b, "- **Reverted commit:** [%s](%s)\n", sha, a.Revert.ProvenanceURL)
		} else {
			fmt.Fprintf(&b, "- **Reverted commit:** `%s`\n", sha)
		}
		if a.Revert.IncidentTitle != "" {
			fmt.Fprintf(&b, "- **Incident:** %s\n", redact.Secrets(a.Revert.IncidentTitle))
		}
		if a.Revert.IncidentSummary != "" {
			fmt.Fprintf(&b, "- **Root cause summary:** %s\n", redact.Secrets(a.Revert.IncidentSummary))
		}
		if a.ApprovalID != "" {
			fmt.Fprintf(&b, "- **Approval ID:** `%s`\n", a.ApprovalID)
		}
		if a.Revert.AuditID != "" {
			fmt.Fprintf(&b, "- **Audit ID:** `%s`\n", a.Revert.AuditID)
		}
		if len(a.Revert.Evidence) > 0 {
			b.WriteString("\n### Evidence\n\n")
			for _, ev := range a.Revert.Evidence {
				fmt.Fprintf(&b, "- %s\n", redact.Secrets(ev))
			}
		}
	}
	b.WriteString("\n---\n*Opened by RunLore (`revert_pr`, approve-only). Review the diff carefully before marking ready and merging.*\n")
	return b.String()
}

func commitSubject(msg, fallback string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return fallback
	}
	return line
}

func repoAllowed(repo string, allowed []string) bool {
	target := providers.FoldASCII(strings.TrimSpace(repo))
	if target == "" {
		return false
	}
	for _, entry := range allowed {
		if providers.FoldASCII(strings.TrimSpace(entry)) == target {
			return true
		}
	}
	return false
}

// onHost reports whether repoURL is repo on host.
func onHost(repoURL, host, repo string) bool {
	u, err := url.Parse(repoURL)
	if err != nil || host == "" || u.Scheme != "https" || u.User != nil {
		return false
	}
	path := providers.FoldASCII(strings.Trim(u.Path, "/"))
	return providers.FoldASCII(u.Hostname()) == host && path != "" && path == providers.FoldASCII(repo)
}

func cleanSlashPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

// isProtectedPath checks built-in (non-shrinkable) and operator protected path
// rules against a repository-relative file path.
func isProtectedPath(filePath string, extra []string) (string, bool) {
	norm := cleanSlashPath(filePath)
	segs := strings.Split(norm, "/")
	for _, seg := range segs {
		if seg == "flux-system" || seg == "kube-system" {
			return "built-in " + seg, true
		}
	}
	if norm == ".github" || strings.HasPrefix(norm, ".github/") {
		return "built-in .github/**", true
	}
	if norm == ".gitlab-ci.yml" || norm == ".gitlab" || strings.HasPrefix(norm, ".gitlab/") {
		return "built-in .gitlab", true
	}
	for _, pat := range extra {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if matchGlob(cleanSlashPath(p), norm) {
			return "operator pattern " + pat, true
		}
	}
	return "", false
}

// matchGlob matches pattern against name using '/' as separator, supporting
// "**" to match zero or more path segments in addition to path.Match wildcards.
func matchGlob(pattern, name string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive "**".
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], segs[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		segs = segs[1:]
	}
	return len(segs) == 0
}
