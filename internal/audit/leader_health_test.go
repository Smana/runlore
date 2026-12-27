// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// editedLog is a log whose first record was changed after it was written.
func editedLog(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Log(Record{Actor: "auto", Op: "suspend", Decision: DecisionExecuted}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	raw, err := os.ReadFile(p) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(raw), "suspend", "resume", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Only a mode that acts refuses an edited log; both say that it is not healthy or not sound.
func TestEditedLogUnderLeaderLog(t *testing.T) {
	strict := NewLeaderLog(editedLog(t), true)
	if _, observed := strict.Health(); observed {
		t.Error("a standby reported the log's health")
	}
	if _, problem := strict.Lead(); problem == nil {
		t.Error("strict: no problem reported")
	}
	if strict.Usable() == nil || strict.Log(Record{Op: "suspend", Decision: DecisionAttempting}) == nil {
		t.Error("strict: a record was accepted after an edited one")
	}
	if healthy, observed := strict.Health(); healthy || !observed {
		t.Errorf("strict: healthy=%v observed=%v", healthy, observed)
	}

	lenient := NewLeaderLog(editedLog(t), false)
	if _, problem := lenient.Lead(); problem == nil {
		t.Error("lenient: no problem reported")
	}
	if err := lenient.Log(Record{Op: "note", Decision: DecisionNote}); err != nil {
		t.Errorf("lenient: %v", err)
	}
}

func TestHealthFollowsTheFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	h := NewLeaderLog(p, true)
	if _, problem := h.Lead(); problem != nil {
		t.Fatal(problem)
	}
	if healthy, observed := h.Health(); !healthy || !observed {
		t.Fatalf("healthy=%v observed=%v", healthy, observed)
	}
	// Replaced by another file: a record would go to one that nobody reads.
	if err := os.Rename(p, p+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if healthy, _ := h.Health(); healthy {
		t.Error("still healthy after the file was replaced")
	}
}
