// SPDX-License-Identifier: Apache-2.0

// Package audit provides an append-only, tamper-evident record of every action
// the agent attempts — the accountability backbone for the autonomy ladder.
//
// Records are written as JSON lines, each carrying the SHA-256 hash of the
// previous record (a hash chain). Any insertion, deletion, or edit of a past
// record breaks the chain and is detectable via Verify. The chain is seeded on
// open from the last record already on disk, so it survives process restarts.
//
// Writers lock the file and read what others added before they append, so two processes
// on one file keep one chain. A write that fails is undone. A last line cut by a crash is
// moved to its own file. What the chain cannot detect: someone who can write the file can
// recompute it, and the removal of the last records leaves a valid chain.
//
// An autonomous cluster-mutator cannot rely on best-effort stdout logging: this
// is the durable, ordered, complete record of what it did and why.
package audit

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Decision is the outcome of an action attempt.
type Decision string

// Action-attempt outcomes.
const (
	DecisionExecuted Decision = "executed" // the op was applied to the cluster
	DecisionDryRun   Decision = "dry-run"  // auto dry-run: would have executed
	DecisionSkipped  Decision = "skipped"  // a safety gate withheld it (paused, low confidence, rate-limited…)
	DecisionDenied   Decision = "denied"   // outside the policy envelope
	DecisionFailed   Decision = "failed"   // execution was attempted and errored
	DecisionRejected Decision = "rejected" // a person turned the action down
)

// DecisionAttempting is written before an action runs. An action whose attempt cannot be
// recorded does not run.
const DecisionAttempting Decision = "attempting"

// Outcomes about the log itself and about attempts that were never answered.
const (
	DecisionInterrupted Decision = "interrupted" // an attempt with no recorded result
	DecisionNote        Decision = "note"        // RunLore changed the log itself (repair, archive)
)

// Bounds on the text of one record: a line too long for the verifier would make the
// whole log look edited.
const (
	maxReason = 8 << 10
	maxField  = 1 << 10
	maxLine   = 1 << 20
)

// Record is one audited action attempt. Hash and PrevHash are filled by Log.
type Record struct {
	Time     time.Time `json:"time"`
	Actor    string    `json:"actor"`             // "auto" | "approve:<user>" | "suggest"
	Op       string    `json:"op"`                // suspend | resume | reconcile | ""
	Target   string    `json:"target"`            // kind/namespace/name
	Cluster  string    `json:"cluster,omitempty"` // target cluster in multi-cluster mode; omitted when empty
	Decision Decision  `json:"decision"`          // attempting | executed | failed | denied | …
	Reason   string    `json:"reason,omitempty"`  // why skipped/denied/failed
	PrevHash string    `json:"prev_hash"`
	Hash     string    `json:"hash"`
}

// Auditor records action attempts. Implementations must be safe for concurrent use.
type Auditor interface {
	Log(r Record) error
}

// Logger is a file-backed, hash-chained Auditor.
type Logger struct {
	mu       sync.Mutex
	w        io.Writer
	f        *os.File // nil for NewWriter
	path     string
	size     int64        // how much of the file this Logger has read or written
	syncFn   func() error // fsync the backing file after each write; nil for NewWriter
	strict   bool         // records added by others must chain (OpenVerified)
	broken   error        // why nothing can be written any more; never cleared
	lastErr  error        // the last write's failure, cleared by the next success
	lastHash string
	now      func() time.Time
}

// Open opens (creating if needed) an append-only audit log at path and seeds the
// hash chain from the last record already present, without verifying the chain.
func Open(path string) (*Logger, error) { return open(path, false) }

// OpenVerified opens the audit log like Open, but first re-walks the existing
// chain and refuses to open a chain whose integrity is broken (insertion, edit,
// or mid-chain deletion). An empty or absent file is a valid (zero-record) chain.
// Callers that must fail closed against an untrustworthy chain (executing action
// modes) should use this instead of Open; the mode-based fail/warn policy lives at
// the call site where the config is available.
//
// The verification and the seed hash come from the same read of the same handle,
// under the file lock, so there is no verify→append gap. A refused file is left as
// it is.
func OpenVerified(path string) (*Logger, error) { return open(path, true) }

func open(path string, strict bool) (*Logger, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // G304: path is the operator-configured audit log
	if err != nil {
		return nil, fmt.Errorf("audit: open %s: %w", path, err)
	}
	l := &Logger{w: f, f: f, path: path, syncFn: f.Sync, strict: strict, now: time.Now}
	unlock, err := lockFile(f, true)
	if err == nil {
		err = l.catchUp()
		unlock()
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return l, nil
}

// NewWriter builds a Logger over an arbitrary writer (tests).
func NewWriter(w io.Writer) *Logger {
	return &Logger{w: w, now: time.Now}
}

// Close closes the underlying file, if any.
func (l *Logger) Close() error {
	if l.f != nil {
		return l.f.Close()
	}
	return nil
}

// Usable reports why no action may run now, or nil.
func (l *Logger) Usable() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken == nil && l.f != nil {
		if _, err := l.current(); err != nil {
			return err
		}
	}
	return l.broken
}

// healthy is false while the log cannot be written, including after a failure that
// the next write may not repeat (a full disk).
func (l *Logger) healthy() bool {
	if l.Usable() != nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastErr == nil
}

// Log appends a record, chaining it to the previous one. Safe for concurrent use.
func (l *Logger) Log(r Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.lockedLog(r)
	l.lastErr = err
	return err
}

func (l *Logger) lockedLog(r Record) error {
	if l.broken != nil {
		return l.broken
	}
	if l.f != nil {
		unlock, err := lockFile(l.f, true)
		if err != nil {
			return err
		}
		defer unlock()
		if err := l.catchUp(); err != nil {
			return err
		}
	}
	return l.append(r)
}

// append writes one record at the end. The caller holds the mutex and the file lock.
func (l *Logger) append(r Record) error {
	if r.Time.IsZero() {
		r.Time = l.now().UTC()
	}
	r = bounded(r)
	r.PrevHash = l.lastHash
	r.Hash = hashRecord(r)
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("audit: marshal: %w", err)
	}
	line = append(line, '\n')
	n, err := l.w.Write(line)
	if err == nil && n < len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return l.undo(fmt.Errorf("audit: write: %w", err))
	}
	// fsync so the tail of the tamper-evident chain survives an unclean crash.
	// nil for NewWriter (an arbitrary writer can't be synced).
	if l.syncFn != nil {
		if err := l.syncFn(); err != nil {
			return l.undo(fmt.Errorf("audit: sync: %w", err))
		}
	}
	l.size += int64(len(line))
	l.lastHash = r.Hash
	return nil
}

// undo cuts the file back to its last complete record after a failed write. When
// even that fails, nothing more is written: a record after a fragment would make
// the log unreadable.
func (l *Logger) undo(cause error) error {
	if l.f == nil {
		return cause
	}
	if err := l.f.Truncate(l.size); err != nil {
		l.broken = fmt.Errorf("%w; the partial record could not be removed: %w", cause, err)
		return l.broken
	}
	_ = l.f.Sync()
	return cause
}

// current returns the file's size once it has checked that the handle still is the
// log: a record written to a renamed or deleted file would be lost.
func (l *Logger) current() (int64, error) {
	held, err := l.f.Stat()
	if err != nil {
		return 0, fmt.Errorf("audit: stat %s: %w", l.path, err)
	}
	named, err := os.Stat(l.path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !os.SameFile(held, named)) {
		l.broken = fmt.Errorf("audit: %s was moved or removed while RunLore had it open", l.path)
		return 0, l.broken
	}
	if err != nil {
		return 0, fmt.Errorf("audit: stat %s: %w", l.path, err)
	}
	if held.Size() < l.size {
		l.broken = fmt.Errorf("audit: %s was cut short while RunLore had it open", l.path)
		return 0, l.broken
	}
	return held.Size(), nil
}

// catchUp reads what was added since this Logger last looked (the whole file on
// open), and moves aside a last line that a crash left unfinished. The caller holds
// the mutex and the file lock, so nobody is in the middle of a write.
func (l *Logger) catchUp() error {
	size, err := l.current()
	if err != nil || size == l.size {
		return err
	}
	end, err := completeEnd(l.f, size)
	if err != nil {
		return fmt.Errorf("audit: read %s: %w", l.path, err)
	}
	if end < l.size {
		l.broken = fmt.Errorf("audit: %s was changed while RunLore had it open", l.path)
		return l.broken
	}
	added := io.NewSectionReader(l.f, l.size, end-l.size)
	var last string
	if l.strict {
		last, _, err = verifyChain(added, l.lastHash)
		if err != nil {
			l.broken = fmt.Errorf("audit: existing chain failed verification: %w", err)
			return l.broken
		}
	} else if last, err = lastHash(added, l.lastHash); err != nil {
		return fmt.Errorf("audit: read existing chain: %w", err)
	}
	l.lastHash, l.size = last, end
	if size > end {
		return l.repair(end, size)
	}
	return nil
}

// repair moves the unfinished last line, the bytes in [end, size), to its own file
// and records that it did.
func (l *Logger) repair(end, size int64) error {
	fragment, err := io.ReadAll(io.NewSectionReader(l.f, end, size-end))
	if err != nil {
		return fmt.Errorf("audit: read the unfinished line: %w", err)
	}
	aside := l.path + ".torn-" + stamp(l.now())
	// The copy is durable before the original is cut.
	if err := writeNew(aside, fragment); err != nil {
		return fmt.Errorf("audit: keep the unfinished line: %w", err)
	}
	if err := l.f.Truncate(end); err != nil {
		return fmt.Errorf("audit: remove the unfinished line: %w", err)
	}
	return l.append(Record{
		Actor: "runlore", Op: "repair-log", Target: filepath.Base(l.path), Decision: DecisionNote,
		Reason: fmt.Sprintf("moved an unfinished last line (%d bytes) to %s", len(fragment), filepath.Base(aside)),
	})
}

// ReportUnanswered records, for each attempt that has no result, that none was
// recorded, and returns those attempts. A crash between the two leaves one; so does,
// briefly, a failover while the old leader's action still runs.
func (l *Logger) ReportUnanswered() ([]Record, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken != nil || l.f == nil {
		return nil, l.broken
	}
	unlock, err := lockFile(l.f, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := l.catchUp(); err != nil {
		return nil, err
	}
	open, err := unanswered(io.NewSectionReader(l.f, 0, l.size))
	if err != nil {
		return nil, fmt.Errorf("audit: read %s: %w", l.path, err)
	}
	for _, a := range open {
		if err := l.append(Record{
			Actor: a.Actor, Op: a.Op, Target: a.Target, Cluster: a.Cluster, Decision: DecisionInterrupted,
			Reason: "no result was recorded for the attempt of " + a.Time.UTC().Format(time.RFC3339),
		}); err != nil {
			return open, err
		}
	}
	return open, nil
}

// unanswered returns the attempts that no later record of the same actor, op,
// target and cluster answers.
func unanswered(r io.Reader) ([]Record, error) {
	var open []Record
	sc := scanner(r)
	for sc.Scan() {
		var rec Record
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		switch rec.Decision {
		case DecisionAttempting:
			open = append(open, rec)
		case DecisionExecuted, DecisionFailed, DecisionInterrupted:
			for i, a := range open {
				if a.Actor == rec.Actor && a.Op == rec.Op && a.Target == rec.Target && a.Cluster == rec.Cluster {
					open = append(open[:i], open[i+1:]...)
					break
				}
			}
		}
	}
	return open, sc.Err()
}

// Report is what VerifyFile found in an intact log.
type Report struct {
	Records    int
	Unanswered []Record // attempts with no recorded result
}

// VerifyFile verifies the log at path. It waits for a writer to finish its record, so
// it can run beside a live server, and it changes nothing.
func VerifyFile(path string) (Report, error) {
	f, err := os.Open(path) //nolint:gosec // G304: operator-supplied audit-log path
	if err != nil {
		return Report{}, fmt.Errorf("audit: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	unlock, err := lockFile(f, false)
	if err != nil {
		return Report{}, err
	}
	defer unlock()
	fi, err := f.Stat()
	if err != nil {
		return Report{}, fmt.Errorf("audit: stat %s: %w", path, err)
	}
	end, err := completeEnd(f, fi.Size())
	if err != nil {
		return Report{}, fmt.Errorf("audit: read %s: %w", path, err)
	}
	_, n, err := verifyChain(io.NewSectionReader(f, 0, end), "")
	if err != nil {
		return Report{}, err
	}
	if end < fi.Size() {
		return Report{}, fmt.Errorf("audit: the last line is unfinished (a crash during a write); "+
			"the %d records before it are intact, and RunLore moves it aside when it next opens the log", n)
	}
	open, err := unanswered(io.NewSectionReader(f, 0, end))
	if err != nil {
		return Report{}, fmt.Errorf("audit: read %s: %w", path, err)
	}
	return Report{Records: n, Unanswered: open}, nil
}

// Archive moves the log at path aside and starts a new chain that names it.
func Archive(path string) (aside string, err error) {
	// Opened for writing although nothing is written: NFS grants no exclusive lock otherwise.
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: operator-supplied audit-log path
	if err != nil {
		return "", fmt.Errorf("audit: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	// A writer finishes its record first; after the rename it sees that the file moved.
	unlock, err := lockFile(f, true)
	if err != nil {
		return "", err
	}
	defer unlock()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", fmt.Errorf("audit: hash %s: %w", path, err)
	}
	aside = path + ".archived-" + stamp(time.Now())
	var first bytes.Buffer
	if err := NewWriter(&first).Log(Record{
		Actor: "runlore", Op: "archive-log", Target: filepath.Base(aside), Decision: DecisionNote,
		Reason: "previous log " + filepath.Base(aside) + " sha256:" + hex.EncodeToString(sum.Sum(nil)),
	}); err != nil {
		return "", err
	}
	next := path + ".new-" + stamp(time.Now())
	if err := writeNew(next, first.Bytes()); err != nil {
		return "", fmt.Errorf("audit: start the new log: %w", err)
	}
	// Linked then replaced, path always names a log. Some volumes have no hard links.
	if err := os.Link(path, aside); err != nil {
		if err := os.Rename(path, aside); err != nil {
			_ = os.Remove(next)
			return "", fmt.Errorf("audit: move %s aside: %w", path, err)
		}
	}
	if err := os.Rename(next, path); err != nil {
		return "", fmt.Errorf("audit: put the new log in place (the old one is %s): %w", aside, err)
	}
	return aside, syncDir(filepath.Dir(path))
}

// writeNew creates a file that must not exist yet and makes it durable.
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: beside the operator-configured audit log
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir makes a new name in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: the audit log's directory
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	// Not every filesystem can sync a directory; the files themselves are synced.
	_ = d.Sync()
	return nil
}

func stamp(t time.Time) string { return t.UTC().Format("20060102T150405.000000000Z") }

// completeEnd returns the offset after the last newline of the first size bytes.
func completeEnd(r io.ReaderAt, size int64) (int64, error) {
	buf := make([]byte, 4096)
	for end := size; end > 0; {
		n := min(end, int64(len(buf)))
		if _, err := r.ReadAt(buf[:n], end-n); err != nil {
			return 0, err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			return end - n + int64(i) + 1, nil
		}
		end -= n
	}
	return 0, nil
}

// bounded keeps a record's text short and valid UTF-8. Invalid bytes would be written
// as an escape and read back as another character, so the hash would not match.
func bounded(r Record) Record {
	cut := func(s string, n int) string {
		if len(s) > n {
			s = s[:n]
		}
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	r.Actor, r.Op, r.Target, r.Cluster = cut(r.Actor, maxField), cut(r.Op, maxField), cut(r.Target, maxField), cut(r.Cluster, maxField)
	r.Reason = cut(r.Reason, maxReason)
	return r
}

// hashRecord computes the chain hash over the record's content + PrevHash. The
// Hash field is excluded (cleared by the caller before hashing).
func hashRecord(r Record) string {
	r.Hash = ""
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// lastHash returns the Hash of the last readable record, or prev when there is none.
func lastHash(r io.Reader, prev string) (string, error) {
	sc := scanner(r)
	for sc.Scan() {
		var rec Record
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Hash != "" {
			prev = rec.Hash
		}
	}
	return prev, sc.Err()
}

func scanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLine)
	return sc
}

// Verify re-walks a chain and reports the first broken link, if any.
func Verify(r io.Reader) error {
	_, _, err := verifyChain(r, "")
	return err
}

// verifyChain re-walks a chain that continues from prev, returning the last record's
// hash and the number of records alongside the first broken-link error, if any.
func verifyChain(r io.Reader, prev string) (string, int, error) {
	sc := scanner(r)
	n := 0
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		n++
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return "", n, fmt.Errorf("audit: record %d: %w", n, err)
		}
		if rec.PrevHash != prev {
			return "", n, fmt.Errorf("audit: record %d: prev_hash mismatch (chain broken)", n)
		}
		if hashRecord(rec) != rec.Hash {
			return "", n, fmt.Errorf("audit: record %d: hash mismatch (record tampered)", n)
		}
		prev = rec.Hash
	}
	if err := sc.Err(); err != nil {
		return "", n, err
	}
	return prev, n, nil
}

// Nop is an Auditor that drops records (local/no-audit fallback).
type Nop struct{}

// Log implements Auditor.
func (Nop) Log(Record) error { return nil }
