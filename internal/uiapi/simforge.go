// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/kbvalidate"
	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/threatcheck"
)

// SimForge implements providers.CurationForge for the local workbench while
// optionally forwarding PR writes to a real GitHub/GitLab forge when configured.
type SimForge struct {
	LiveForge providers.CurationForge
	Catalog   *catalog.Catalog
	KBDir     string

	mu     sync.Mutex
	nextID int
	prs    map[int]*PullRequestView
	byPath map[string]int
	byURL  map[string]int
}

// NewSimForge initializes a simulated/hybrid knowledge-base forge backed by kbDir.
func NewSimForge(kbDir string, cat *catalog.Catalog, live providers.CurationForge) *SimForge {
	return &SimForge{
		LiveForge: live,
		Catalog:   cat,
		KBDir:     kbDir,
		prs:       make(map[int]*PullRequestView),
		byPath:    make(map[string]int),
		byURL:     make(map[string]int),
	}
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "incident"
	}
	if len(s) > 56 {
		s = strings.TrimRight(s[:56], "-")
	}
	return s
}

// OpenPR renders the OKF entry, screens it with threatcheck and kbvalidate,
// forwards to LiveForge if configured, and records the PR for UI inspection.
func (f *SimForge) OpenPR(ctx context.Context, entry providers.KBEntry) (providers.Ref, error) {
	now := time.Now().UTC()
	meta := okf.Meta{
		Timestamp:     now.Format(time.RFC3339),
		Status:        "active",
		LastValidated: now.Format("2006-01-02"),
	}
	rendered := okf.Render(entry, meta)
	tcHits := threatcheck.Check(rendered)
	catEntry := okf.AsEntry(entry, meta, "")
	issues := kbvalidate.ValidateStructural(catEntry)
	var warnings []string
	for _, iss := range issues {
		warnings = append(warnings, fmt.Sprintf("%s (%s): %s", iss.Field, iss.Severity.String(), iss.Message))
	}

	labels := []string{"runlore", "triggered"}
	if len(tcHits) == 0 && len(issues) == 0 {
		labels = append(labels, "ready-to-merge")
	} else if len(tcHits) > 0 {
		labels = append(labels, "threatcheck-flagged")
	}
	labels = append(labels, entry.ExtraLabels...)

	var liveRef providers.Ref
	liveUsed := false
	if f.LiveForge != nil {
		ref, err := f.LiveForge.OpenPR(ctx, entry)
		if err != nil {
			return providers.Ref{}, fmt.Errorf("live forge open PR: %w", err)
		}
		liveRef = ref
		liveUsed = true
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	num := f.nextID
	slug := slugify(entry.Title)
	entryPath := fmt.Sprintf("incidents/%s.md", slug)
	prURL := fmt.Sprintf("https://github.com/runlore-kb/catalog/pull/%d", num)
	if liveRef.URL != "" {
		prURL = liveRef.URL
	}
	pr := &PullRequestView{
		ID:                  fmt.Sprintf("pr-%d", num),
		Number:              num,
		Title:               fmt.Sprintf("kb: %s", entry.Title),
		URL:                 prURL,
		EntryPath:           entryPath,
		State:               "open",
		LiveForge:           liveUsed,
		Labels:              labels,
		ThreatCheckPassed:   len(tcHits) == 0,
		ThreatCheckFindings: tcHits,
		ValidationWarnings:  warnings,
		MarkdownBody:        rendered,
		Comments:            []PRComment{},
		CreatedAt:           now.Format(time.RFC3339),
	}
	f.prs[num] = pr
	f.byPath[entry.Fingerprint] = num
	f.byURL[prURL] = num
	return providers.Ref{URL: prURL}, nil
}

// ListPRsByLabel returns open PRs matching the requested label.
func (f *SimForge) ListPRsByLabel(ctx context.Context, label string) ([]providers.CuratedIssue, error) {
	if f.LiveForge != nil {
		return f.LiveForge.ListPRsByLabel(ctx, label)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []providers.CuratedIssue
	for _, pr := range f.prs {
		if pr.State != "open" {
			continue
		}
		if label != "" && !hasLabel(pr.Labels, label) {
			continue
		}
		out = append(out, providers.CuratedIssue{
			Number: pr.Number,
			URL:    pr.URL,
			Title:  pr.Title,
			Body:   pr.MarkdownBody,
			Labels: append([]string(nil), pr.Labels...),
		})
	}
	return out, nil
}

// CommentOnPR appends a review or Slack-thread-captured note to PR number.
func (f *SimForge) CommentOnPR(ctx context.Context, number int, body string) error {
	if f.LiveForge != nil {
		if err := f.LiveForge.CommentOnPR(ctx, number, body); err != nil {
			return fmt.Errorf("live forge comment on PR #%d: %w", number, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[number]
	if !ok {
		return fmt.Errorf("pull request #%d not found", number)
	}
	pr.Comments = append(pr.Comments, PRComment{
		Author:    "runlore-bot",
		Body:      redact.Secrets(body),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
	return nil
}

// AppendThreadNote adds a human Slack thread note to the PR markdown and comments.
func (f *SimForge) AppendThreadNote(number int, author, note string) (*PullRequestView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[number]
	if !ok {
		return nil, fmt.Errorf("pull request #%d not found", number)
	}
	clean := redact.Secrets(note)
	pr.Comments = append(pr.Comments, PRComment{
		Author:    author,
		Body:      fmt.Sprintf("Captured from Slack thread:\n\n> %s", clean),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
	if pr.State == "open" {
		pr.MarkdownBody = strings.TrimRight(pr.MarkdownBody, "\n") +
			fmt.Sprintf("\n\n### Operator Note (@%s)\n\n%s\n", author, clean)
	}
	cp := *pr
	return &cp, nil
}

// Get returns a copy of PR by number.
func (f *SimForge) Get(number int) (*PullRequestView, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[number]
	if !ok {
		return nil, false
	}
	cp := *pr
	return &cp, true
}

// GetByURL returns a copy of PR by its URL.
func (f *SimForge) GetByURL(rawURL string) (*PullRequestView, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	num, ok := f.byURL[rawURL]
	if !ok {
		return nil, false
	}
	pr, ok := f.prs[num]
	if !ok {
		return nil, false
	}
	cp := *pr
	return &cp, true
}

// Merge marks PR as merged, persists the OKF entry into KBDir, and reloads Catalog
// so subsequent matching incidents trigger Instant Recall.
func (f *SimForge) Merge(ctx context.Context, number int) (*PullRequestView, error) {
	f.mu.Lock()
	pr, ok := f.prs[number]
	if !ok {
		f.mu.Unlock()
		return nil, fmt.Errorf("pull request #%d not found", number)
	}
	if !pr.ThreatCheckPassed {
		f.mu.Unlock()
		return nil, fmt.Errorf("cannot merge PR #%d: threatcheck flagged potential injection", number)
	}
	pr.State = "merged"
	pr.MergedAt = time.Now().UTC().Format(time.RFC3339)
	entryPath := pr.EntryPath
	body := pr.MarkdownBody
	f.mu.Unlock()

	if f.KBDir != "" {
		dest := filepath.Join(f.KBDir, filepath.FromSlash(entryPath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
			return nil, fmt.Errorf("create kb dir: %w", err)
		}
		if err := os.WriteFile(dest, []byte(body), 0o600); err != nil {
			return nil, fmt.Errorf("write merged kb entry: %w", err)
		}
		if f.Catalog != nil {
			if _, err := f.Catalog.ReloadContext(ctx, f.KBDir); err != nil {
				return nil, fmt.Errorf("reload catalog: %w", err)
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *pr
	return &cp, nil
}

// Close closes an open PR without merging it into the catalog.
func (f *SimForge) Close(number int) (*PullRequestView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[number]
	if !ok {
		return nil, fmt.Errorf("pull request #%d not found", number)
	}
	pr.State = "closed"
	cp := *pr
	return &cp, nil
}

func hasLabel(labels []string, target string) bool {
	for _, l := range labels {
		if l == target {
			return true
		}
	}
	return false
}

// SimExecutor implements action.Executor for local dry-run previews and
// human-approved remediation execution when no live cluster executor is wired.
type SimExecutor struct {
	Real action.Executor
}

// Execute runs the approved action via Real if configured, otherwise executes
// a deterministic simulation returning a reversible Draft PR or GitOps result URL.
func (e SimExecutor) Execute(ctx context.Context, a providers.Action) error {
	if e.Real != nil {
		return e.Real.Execute(ctx, a)
	}
	if a.Op == "revert_pr" && a.Revert != nil && a.Revert.ResultURL == "" {
		a.Revert.ResultURL = fmt.Sprintf("https://github.com/%s/pull/revert-%s",
			nonEmpty(a.Revert.Repo, "online-boutique/gitops"), shortSHA(a.ChangeRef))
	}
	return nil
}

// DryRunPreview returns a human-inspectable diff/command preview before any system change.
func DryRunPreview(a providers.Action) string {
	target := a.Target.Ref()
	if a.Target.Kind != "" && target != "" {
		target = a.Target.Kind + " " + target
	}
	switch a.Op {
	case "revert_pr":
		ref := nonEmpty(a.ChangeRef, "HEAD")
		return fmt.Sprintf("[DRY-RUN] git revert --no-commit %s\nTarget: %s\nAction: Open Draft revert PR (reversible=%t, blast_radius=%d)\nCluster state: UNCHANGED until PR is reviewed and merged.", ref, target, a.Reversible, a.BlastRadius)
	case "suspend":
		return fmt.Sprintf("[DRY-RUN] flux suspend kustomization %s --namespace=%s\nAction: Pause GitOps reconciliation (reversible=%t, blast_radius=%d)\nCluster workloads remain untouched.", a.Target.Name, nonEmpty(a.Target.Namespace, "default"), a.Reversible, a.BlastRadius)
	case "resume":
		return fmt.Sprintf("[DRY-RUN] flux resume kustomization %s --namespace=%s", a.Target.Name, nonEmpty(a.Target.Namespace, "default"))
	case "reconcile":
		return fmt.Sprintf("[DRY-RUN] flux reconcile kustomization %s --namespace=%s --with-source", a.Target.Name, nonEmpty(a.Target.Namespace, "default"))
	default:
		return fmt.Sprintf("[DRY-RUN] Advisory step only (no cluster write): %s", a.Description)
	}
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func shortSHA(s string) string {
	if s == "" {
		return "head"
	}
	if len(s) > 7 {
		return s[len(s)-7:]
	}
	return s
}

// AuditTrail records tamper-evident hash-chained audit entries for UI inspection.
type AuditTrail struct {
	mu      sync.Mutex
	entries []AuditEntry
	prev    string
}

// NewAuditTrail creates a hash-chained in-memory audit log.
func NewAuditTrail() *AuditTrail {
	return &AuditTrail{prev: "genesis"}
}

// Record appends an audit event and computes its chained SHA-256 digest.
func (t *AuditTrail) Record(actor, op, target, decision, reason string) AuditEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	seq := len(t.entries) + 1
	ts := time.Now().UTC().Format(time.RFC3339)
	payload := fmt.Sprintf("%s|%d|%s|%s|%s|%s|%s|%s", t.prev, seq, ts, actor, op, target, decision, reason)
	sum := sha256.Sum256([]byte(payload))
	hash := hex.EncodeToString(sum[:8])
	t.prev = hash
	entry := AuditEntry{
		Seq:       seq,
		Timestamp: ts,
		Actor:     actor,
		Op:        op,
		Target:    target,
		Decision:  decision,
		Reason:    reason,
		Hash:      hash,
	}
	t.entries = append(t.entries, entry)
	return entry
}

// List returns all recorded audit entries in reverse chronological order.
func (t *AuditTrail) List() []AuditEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]AuditEntry, len(t.entries))
	for i := range t.entries {
		out[i] = t.entries[len(t.entries)-1-i]
	}
	return out
}
