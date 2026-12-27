// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"errors"
	"sync"
)

// ErrNotLeading refuses a record on a replica that does not hold the log open.
var ErrNotLeading = errors.New("audit: this replica is not the leader")

// LeaderLog is the action log of a server with replicas: only the leader holds it open,
// and it verifies the log again each time it becomes leader.
type LeaderLog struct {
	path   string
	strict bool // nothing is written to a chain that does not verify

	mu   sync.Mutex
	cur  *Logger
	term int
	led  bool
	err  error // why the current term has no log
}

// NewLeaderLog prepares the log at path without touching it. strict is for the modes
// that act on a cluster; without it a broken chain is reported and still appended to.
func NewLeaderLog(path string, strict bool) *LeaderLog {
	return &LeaderLog{path: path, strict: strict}
}

// Lead opens the log for a leadership term. problem says why it cannot be trusted or
// written, nil when it is fine. release ends this term, and only this one.
func (h *LeaderLog) Lead() (release func(), problem error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closeLocked()
	h.term++
	h.led = true
	h.cur, problem = h.open()
	if h.cur == nil {
		h.err = problem
	}
	term := h.term
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.term == term {
			h.closeLocked()
		}
	}, problem
}

// open returns no Logger when nothing may be written.
func (h *LeaderLog) open() (*Logger, error) {
	l, err := OpenVerified(h.path)
	if err == nil || h.strict {
		return l, err
	}
	plain, perr := Open(h.path)
	if perr != nil {
		return nil, perr
	}
	return plain, err
}

func (h *LeaderLog) closeLocked() {
	if h.cur != nil {
		_ = h.cur.Close()
	}
	h.cur, h.err = nil, nil
}

// Log implements Auditor. A replica that lost the lead while an action ran still writes
// that action's result: the file lock keeps the chain whole beside the new leader.
func (h *LeaderLog) Log(r Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.cur != nil:
		return h.cur.Log(r)
	case h.err != nil:
		return h.err
	case h.led && (r.Decision == DecisionExecuted || r.Decision == DecisionFailed):
		l, err := h.open()
		if l == nil {
			return err
		}
		defer func() { _ = l.Close() }()
		return l.Log(r)
	default:
		return ErrNotLeading
	}
}

// Usable reports why no action may run now, or nil.
func (h *LeaderLog) Usable() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.cur != nil:
		return h.cur.Usable()
	case h.err != nil:
		return h.err
	default:
		return ErrNotLeading
	}
}

// ReportUnanswered is Logger.ReportUnanswered for the current term.
func (h *LeaderLog) ReportUnanswered() ([]Record, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur == nil {
		return nil, h.err
	}
	return h.cur.ReportUnanswered()
}

// Health says whether the log can be written. observed is false on a standby, which
// does not know.
func (h *LeaderLog) Health() (healthy, observed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.cur != nil:
		return h.cur.healthy(), true
	case h.err != nil:
		return false, true
	default:
		return false, false
	}
}
