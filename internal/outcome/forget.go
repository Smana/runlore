// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"slices"
	"strings"
	"time"
)

// forgetLocked drops the triggers and incidents not seen for forgetAfter, 0 keeping
// everything. agg is never touched: what was counted for an entry stays counted. A
// trigger present in keep stays: a compaction folds only the oldest lines, so it
// passes the triggers the full replay kept.
func (l *Ledger) forgetLocked(now time.Time, keep map[string]triggerAgg) {
	if l.forgetAfter <= 0 {
		return
	}
	cutoff := now.Add(-l.forgetAfter)
	for tk, a := range l.byTrigger {
		// A zero last is a trigger with no open yet: its age is unknown.
		if _, kept := keep[tk]; kept || a.last.IsZero() || !a.last.Before(cutoff) || l.silencedLocked(tk, now) {
			continue
		}
		l.forgetTriggerLocked(tk)
	}
	for fp, stack := range l.pendingOpens {
		latest := l.open[fp].At
		stack = slices.DeleteFunc(stack, func(o pendingOpen) bool {
			at := o.at
			if at.IsZero() { // from a checkpoint that predates pendingOpen.at
				at = latest
			}
			return !at.IsZero() && at.Before(cutoff)
		})
		if len(stack) == 0 {
			delete(l.pendingOpens, fp)
			continue
		}
		l.pendingOpens[fp] = stack
	}
	for fp, e := range l.open {
		if e.At.Before(cutoff) {
			delete(l.open, fp)
		}
	}
}

// silencedLocked reports whether a silence on triggerKey is still running at now.
func (l *Ledger) silencedLocked(triggerKey string, now time.Time) bool {
	return l.silences[triggerKey].until.After(now)
}

func (l *Ledger) forgetTriggerLocked(triggerKey string) {
	delete(l.byTrigger, triggerKey)
	delete(l.silences, triggerKey)
	delete(l.triggerConfirms, triggerKey)
	prefix := triggerKey + "\x00"
	for k := range l.votes {
		if strings.HasPrefix(k, prefix) {
			delete(l.votes, k)
		}
	}
}
