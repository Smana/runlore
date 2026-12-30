// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

const (
	// seenWindow is how long a webhook-id is remembered: it covers every id a fresh
	// (within five minutes) timestamp can carry.
	seenWindow = 10 * time.Minute
	// maxEvents is how many event types a Record keeps.
	maxEvents = 20
	// maxLineBytes is the longest line Reload reads; a longer one is treated as torn.
	maxLineBytes = 4 << 20
	// compactFactor and compactFloor decide when the file is rewritten: once it holds
	// compactFactor times the live lines, and at least compactFloor lines.
	compactFactor = 4
	compactFloor  = 64
)

// Record is what RunLore knows about one incident handed to the factory, keyed by TriggerKey.
type Record struct {
	TriggerKey    string    `json:"trigger_key"`
	Alert         string    `json:"alert,omitempty"`
	Namespace     string    `json:"namespace,omitempty"`
	Workload      string    `json:"workload,omitempty"`
	Cluster       string    `json:"cluster,omitempty"`
	Environment   string    `json:"environment,omitempty"`
	Task          string    `json:"task,omitempty"`
	Room          string    `json:"room,omitempty"`
	Issue         int       `json:"issue,omitempty"`
	SlackRoot     string    `json:"slack_root,omitempty"`
	SlackChannel  string    `json:"slack_channel,omitempty"`
	FixRoom       string    `json:"fix_room,omitempty"`
	PR            int       `json:"pr,omitempty"`
	MergedAt      time.Time `json:"merged_at,omitzero"`
	FiringAtMerge bool      `json:"firing_at_merge,omitempty"`
	// FiringAssumed is why FiringAtMerge was not read from Alertmanager ("" when it was).
	FiringAssumed string    `json:"firing_assumed,omitempty"`
	SoakUntil     time.Time `json:"soak_until,omitzero"`
	Verdict       string    `json:"verdict,omitempty"`
	Outcome       string    `json:"outcome,omitempty"`
	Events        []string  `json:"events,omitempty"` // the last 20 event types seen
	// Repo is the fix's repository ("owner/name"), from any event that carried a valid one.
	Repo string `json:"repo,omitempty"`
	// Monitor is the factory monitor's verdict on the fix (healthy, regression or inconclusive).
	Monitor   string    `json:"monitor,omitempty"`
	MonitorAt time.Time `json:"monitor_at,omitzero"`
	// Evidence is one line: the soak's firing state and the first root cause's first evidence.
	Evidence string `json:"evidence,omitempty"`
	// Observed and Resolved are the outcome last observed and last written into the entry; they
	// travel with the generation across the reset.
	Observed string `json:"observed,omitempty"`
	Resolved string `json:"resolved,omitempty"`
	Reverted bool   `json:"reverted,omitempty"`
	// FixEnded is the state the fix room's task ended in ("done", "failed", "stopped"); empty while it runs.
	FixEnded string `json:"fix_ended,omitempty"`
	// Curation is the hold the deferral keeps for this incident; nil without one.
	Curation *Hold `json:"curation,omitempty"`
	// DraftFingerprint is the fingerprint of the first PR today's path opened for this incident. It
	// survives the reset and seeds a later hold, so that hold's draft adopts the PR.
	DraftFingerprint string `json:"draft_fingerprint,omitempty"`
}

// Generation is one fix attempt of an incident: what the soak, the factory's monitor and a revert
// said of it. Record.Generation is the current one; Hold.Generations archives the closed ones.
type Generation struct {
	Room      string    `json:"room,omitempty"`
	FixRoom   string    `json:"fix_room,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	PR        int       `json:"pr,omitempty"`
	MergedAt  time.Time `json:"merged_at,omitzero"`
	MonitorAt time.Time `json:"monitor_at,omitzero"`
	Verdict   string    `json:"verdict,omitempty"`
	Monitor   string    `json:"monitor,omitempty"`
	Evidence  string    `json:"evidence,omitempty"`
	Observed  string    `json:"observed,omitempty"`
	Resolved  string    `json:"resolved,omitempty"`
	Reverted  bool      `json:"reverted,omitempty"`
}

// Hold is the curation the deferral keeps for an incident until its window ends.
type Hold struct {
	AcceptedAt    time.Time       `json:"accepted_at,omitzero"`
	Investigation json.RawMessage `json:"investigation,omitempty"`
	Generations   []Generation    `json:"generations,omitempty"`
	Fingerprint   string          `json:"fingerprint,omitempty"`
	Entry         string          `json:"entry,omitempty"`
	Drafted       string          `json:"drafted,omitempty"`
	DraftedAt     time.Time       `json:"drafted_at,omitzero"`
	ObserveOnly   bool            `json:"observe_only,omitempty"`
	PromoteDue    bool            `json:"promote_due,omitempty"`
	// LinkDue is true from the draft until the outcome ledger links the trigger to the drafted PR.
	LinkDue bool `json:"link_due,omitempty"`
	// EntryDue is true from the moment a PR opens until its entry path has been read.
	EntryDue bool `json:"entry_due,omitempty"`
	// PastWindowFailures counts each step's failed attempts since the window passed; a success clears
	// its count. It lives here so a restart keeps it.
	PastWindowFailures map[string]int `json:"past_window_failures,omitempty"`
}

// fixEndedUnmerged reports whether the fix room's task is over with nothing left to merge. A task can end
// done with its PR still open, a human merge following later, so that alone keeps waiting.
func (r Record) fixEndedUnmerged() bool {
	return r.FixEnded != "" && r.MergedAt.IsZero() && (r.FixEnded != "done" || r.PR == 0)
}

// recordVerdict writes the soak's verdict on the generation of fix room room, current or archived: the
// record may have moved to a new generation while the verdict was being gathered.
func (r *Record) recordVerdict(room, verdict, evidence string) {
	if r.FixRoom == room {
		r.Verdict, r.Evidence = verdict, evidence
		return
	}
	if r.Curation != nil {
		for i := range r.Curation.Generations {
			if g := &r.Curation.Generations[i]; g.FixRoom == room {
				g.Verdict, g.Evidence = verdict, evidence
			}
		}
	}
}

// Generation is the record's current generation.
func (r Record) Generation() Generation {
	return Generation{
		Room: r.Room, FixRoom: r.FixRoom, Repo: r.Repo, PR: r.PR, MergedAt: r.MergedAt, MonitorAt: r.MonitorAt,
		Verdict: r.Verdict, Monitor: r.Monitor, Evidence: r.Evidence, Observed: r.Observed, Resolved: r.Resolved, Reverted: r.Reverted,
	}
}

// Outcome is "held" (the soak resolved, the monitor said healthy, no revert), "failed" (the soak
// persisted, the monitor saw a regression, or the fix was reverted) or "" while it is pending: an
// inconclusive or missing monitor verdict waits for the window.
func (g Generation) Outcome() string {
	switch {
	case g.Reverted, g.Verdict == "persisting", g.Monitor == "regression":
		return "failed"
	case g.Verdict == "resolved" && g.Monitor == "healthy":
		return "held"
	}
	return ""
}

// startGeneration resets r for a new generation of its TriggerKey (the incident re-fired after the
// old task ended), or a stale merge would trigger the old soak. The hold and the draft's fingerprint
// survive, the hold first archiving a generation that had a fix; the Slack root stays unless clearSlack.
func (r *Record) startGeneration(clearSlack bool) {
	hold := r.Curation
	if hold != nil && r.FixRoom != "" {
		hold.Generations = append(hold.Generations, r.Generation())
	}
	next := Record{TriggerKey: r.TriggerKey, Curation: hold, DraftFingerprint: r.DraftFingerprint}
	if !clearSlack {
		next.SlackRoot, next.SlackChannel = r.SlackRoot, r.SlackChannel
	}
	*r = next
}

// clone is a deep copy: nothing in it aliases r.
func (r Record) clone() Record {
	r.Events = slices.Clone(r.Events)
	if r.Curation != nil {
		h := *r.Curation
		h.Generations = slices.Clone(h.Generations)
		h.Investigation = slices.Clone(h.Investigation)
		h.PastWindowFailures = maps.Clone(h.PastWindowFailures)
		r.Curation = &h
	}
	return r
}

// line is one ledger line: a whole record, or a webhook-id seen at a time.
type line struct {
	Record *Record    `json:"record,omitempty"`
	Seen   string     `json:"seen,omitempty"`
	At     *time.Time `json:"at,omitempty"`
}

// Ledger is the append-only JSONL file of Records and seen webhook-ids, replayed on open and on
// Reload (each leadership). An empty path makes every method a no-op returning zero values.
type Ledger struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	records map[string]Record
	seen    map[string]time.Time
	claimed map[string]struct{} // webhook ids being handled right now
	lines   int
}

// OpenLedger opens (creating if needed) the ledger at path and replays it.
func OpenLedger(path string, now func() time.Time) (*Ledger, error) {
	l := &Ledger{path: path, now: now}
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("factory ledger: %w", err)
	}
	if err := l.Reload(); err != nil {
		return nil, err
	}
	return l, nil
}

// Reload replays the file, replacing the in-memory state: a replica that becomes leader must see
// what another replica appended. A failed read leaves that state as it was. A torn or oversized line
// is skipped with a warning and the file is rewritten clean, so the next append cannot fuse with the
// torn bytes and one line never costs the rest of the ledger.
func (l *Ledger) Reload() error {
	if l.path == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	records, seen, lines := map[string]Record{}, map[string]time.Time{}, 0
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		l.records, l.seen, l.lines = records, seen, lines
		return nil
	}
	if err != nil {
		return fmt.Errorf("factory ledger: %w", err)
	}
	defer func() { _ = f.Close() }()
	torn := false
	br := bufio.NewReaderSize(f, 64<<10)
	cutoff := l.now().Add(-seenWindow)
	for {
		raw, rerr := br.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return fmt.Errorf("factory ledger: read: %w", rerr)
		}
		if raw = bytes.TrimSpace(raw); len(raw) > 0 {
			var ln line
			switch {
			case len(raw) > maxLineBytes:
				slog.Warn("factory ledger: skipping an oversized line", "path", l.path, "bytes", len(raw))
				torn = true
			case json.Unmarshal(raw, &ln) != nil || (ln.Record == nil && ln.Seen == ""):
				slog.Warn("factory ledger: skipping an unreadable line", "path", l.path)
				torn = true
			default:
				lines++
				switch {
				case ln.Record != nil && ln.Record.TriggerKey != "":
					records[ln.Record.TriggerKey] = *ln.Record
				case ln.Seen != "" && ln.At != nil && ln.At.After(cutoff):
					seen[ln.Seen] = *ln.At
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	l.records, l.seen, l.lines = records, seen, lines
	if torn {
		return l.compactLocked()
	}
	return nil
}

// Upsert applies fn to the record of key (a new one when absent) and appends the result.
func (l *Ledger) Upsert(key string, fn func(*Record)) error {
	if l.path == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.records[key].clone() // fn works on a copy: a failed append leaves memory as it was
	fn(&r)
	r.TriggerKey = key
	if len(r.Events) > maxEvents {
		r.Events = r.Events[len(r.Events)-maxEvents:]
	}
	if err := l.appendLocked(line{Record: &r}); err != nil {
		return err
	}
	l.records[key] = r.clone() // the caller's fn may have kept pointers into r
	l.compactBestEffortLocked()
	return nil
}

// Get returns the record of key.
func (l *Ledger) Get(key string) (Record, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.records[key]
	return r.clone(), ok
}

// ByRoom returns the record whose task room or fix room is room, else the one that archived a
// generation whose fix room is room.
func (l *Ledger) ByRoom(room string) (Record, bool) {
	if room == "" {
		return Record{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.records {
		if r.Room == room || r.FixRoom == room {
			return r.clone(), true
		}
	}
	for _, r := range l.records {
		if r.Curation != nil && slices.ContainsFunc(r.Curation.Generations, func(g Generation) bool { return g.FixRoom == room }) {
			return r.clone(), true
		}
	}
	return Record{}, false
}

// Held returns clones of the records that carry a curation hold, in key order.
func (l *Ledger) Held() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Record
	for _, r := range l.records {
		if r.Curation != nil {
			out = append(out, r.clone())
		}
	}
	slices.SortFunc(out, func(a, b Record) int { return strings.Compare(a.TriggerKey, b.TriggerKey) })
	return out
}

// Due returns the records merged, whose soak ended at or before at, with no verdict and no
// terminal outcome.
func (l *Ledger) Due(at time.Time) []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Record
	for _, r := range l.records {
		if !r.MergedAt.IsZero() && !r.SoakUntil.IsZero() && !r.SoakUntil.After(at) && r.Verdict == "" && r.Outcome == "" {
			out = append(out, r.clone())
		}
	}
	slices.SortFunc(out, func(a, b Record) int { return a.SoakUntil.Compare(b.SoakUntil) })
	return out
}

// Unscheduled returns the records merged whose soak deadline was never written (the process died
// between the receiver recording the merge and OnMerged recording the deadline), with no verdict
// and no terminal outcome.
func (l *Ledger) Unscheduled() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Record
	for _, r := range l.records {
		if !r.MergedAt.IsZero() && r.SoakUntil.IsZero() && r.Verdict == "" && r.Outcome == "" {
			out = append(out, r.clone())
		}
	}
	return out
}

// Seen reports whether id was recorded within the last 10 minutes of at; when it was not, it
// records it (persisted) and returns false.
func (l *Ledger) Seen(id string, at time.Time) (bool, error) {
	if seen := l.HasSeen(id, at); seen {
		return true, nil
	}
	return false, l.MarkSeen(id, at)
}

// HasSeen reports whether id was recorded within the last 10 minutes of at, without recording it.
func (l *Ledger) HasSeen(id string, at time.Time) bool {
	if l.path == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.seen[id]
	return ok && at.Sub(t) < seenWindow
}

// Claim takes the right to handle webhook id: it is false when id was already seen or another
// request is handling it, so a broker resend that overlaps the first delivery cannot be handled
// twice. Pair a true Claim with Release; call MarkSeen first when the handling succeeded.
func (l *Ledger) Claim(id string, at time.Time) bool {
	if l.path == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.seen[id]; ok && at.Sub(t) < seenWindow {
		return false
	}
	if _, busy := l.claimed[id]; busy {
		return false
	}
	if l.claimed == nil {
		l.claimed = map[string]struct{}{}
	}
	l.claimed[id] = struct{}{}
	return true
}

// Release gives up a Claim, after MarkSeen on success or alone on failure (so a retry can claim).
func (l *Ledger) Release(id string) {
	l.mu.Lock()
	delete(l.claimed, id)
	l.mu.Unlock()
}

// MarkSeen records id as seen at at (persisted).
func (l *Ledger) MarkSeen(id string, at time.Time) error {
	if l.path == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.appendLocked(line{Seen: id, At: &at}); err != nil {
		return err
	}
	l.seen[id] = at
	for k, t := range l.seen {
		if at.Sub(t) >= seenWindow {
			delete(l.seen, k)
		}
	}
	l.compactBestEffortLocked()
	return nil
}

// Register records the Slack root of key's incident thread. It is notify.ThreadSink: best-effort,
// slack only, ignoring an empty key.
func (l *Ledger) Register(transport, root, channel string, inv providers.Investigation) {
	if l == nil || transport != "slack" || inv.TriggerKey == "" {
		return
	}
	if err := l.Upsert(inv.TriggerKey, func(r *Record) { r.SlackRoot, r.SlackChannel = root, channel }); err != nil {
		slog.Warn("factory ledger: recording the Slack root failed", "err", err)
	}
}

// appendLocked appends one line and fsyncs it.
func (l *Ledger) appendLocked(ln line) error {
	b, err := json.Marshal(ln)
	if err != nil {
		return fmt.Errorf("factory ledger: %w", err)
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: operator-configured ledger path
	if err != nil {
		return fmt.Errorf("factory ledger: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("factory ledger: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("factory ledger: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("factory ledger: %w", err)
	}
	l.lines++
	return nil
}

// compactBestEffortLocked compacts when due. The line it follows is already durable, so a failed
// compaction is a warning, never a failed write: reporting it as one would leave memory ahead of
// what the caller believes was stored.
func (l *Ledger) compactBestEffortLocked() {
	if err := l.maybeCompactLocked(); err != nil {
		slog.Warn("factory ledger: compaction failed; the file keeps growing until it succeeds", "err", err)
	}
}

// maybeCompactLocked rewrites the file once it holds compactFactor times the live lines.
func (l *Ledger) maybeCompactLocked() error {
	live := len(l.records) + len(l.seen)
	if l.lines < compactFloor || l.lines <= compactFactor*live {
		return nil
	}
	return l.compactLocked()
}

// compactLocked writes the live lines to a temp file, fsyncs it, renames it over the ledger and
// fsyncs the directory.
func (l *Ledger) compactLocked() error {
	dir := filepath.Dir(l.path)
	tmp, err := os.CreateTemp(dir, ".factory-*.tmp")
	if err != nil {
		return fmt.Errorf("factory ledger: compact: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	w := bufio.NewWriter(tmp)
	n := 0
	write := func(ln line) error {
		b, err := json.Marshal(ln)
		if err != nil {
			return err
		}
		n++
		_, err = w.Write(append(b, '\n'))
		return err
	}
	for _, r := range l.records {
		if err := write(line{Record: &r}); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("factory ledger: compact: %w", err)
		}
	}
	for id, at := range l.seen {
		if err := write(line{Seen: id, At: &at}); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("factory ledger: compact: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("factory ledger: compact: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("factory ledger: compact: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("factory ledger: compact: %w", err)
	}
	if err := os.Rename(name, l.path); err != nil {
		return fmt.Errorf("factory ledger: compact: %w", err)
	}
	if d, err := os.Open(dir); err == nil { //nolint:gosec // G304: parent of the operator-configured ledger path
		_ = d.Sync()
		_ = d.Close()
	}
	l.lines = n
	return nil
}
