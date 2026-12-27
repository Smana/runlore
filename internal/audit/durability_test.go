// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func rec(op string, d Decision) Record {
	return Record{Actor: "auto", Op: op, Target: "Kustomization/apps/web", Decision: d}
}

func mustLog(t *testing.T, a Auditor, r Record) {
	t.Helper()
	if err := a.Log(r); err != nil {
		t.Fatalf("log %s: %v", r.Op, err)
	}
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustVerify(t *testing.T, path string, records int) {
	t.Helper()
	got, err := VerifyFile(path)
	if err != nil {
		t.Fatalf("verify: %v\n%s", err, readLog(t, path))
	}
	if got.Records != records {
		t.Fatalf("records = %d, want %d\n%s", got.Records, records, readLog(t, path))
	}
}

func logPath(t *testing.T) string { return filepath.Join(t.TempDir(), "audit.jsonl") }

// halfWriter writes half of the next record and fails, as a full disk does.
type halfWriter struct {
	w     io.Writer
	after func() // runs after the partial write
}

func (h halfWriter) Write(p []byte) (int, error) {
	n, _ := h.w.Write(p[:len(p)/2])
	if h.after != nil {
		h.after()
	}
	return n, errors.New("no space left on device")
}

func TestFailedWriteIsUndone(t *testing.T) {
	path := logPath(t)
	l, err := OpenVerified(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	mustLog(t, l, rec("suspend", DecisionExecuted))

	good := l.w
	l.w = halfWriter{w: good}
	if err := l.Log(rec("resume", DecisionExecuted)); err == nil {
		t.Fatal("a half write must be an error")
	}
	if l.healthy() {
		t.Fatal("healthy after a failed write")
	}
	l.w = good
	mustLog(t, l, rec("reconcile", DecisionExecuted))
	mustVerify(t, path, 2)
	if !l.healthy() || l.Usable() != nil {
		t.Fatal("a good write must make the log healthy again")
	}
}

func TestFailedUndoStopsActions(t *testing.T) {
	l, err := OpenVerified(logPath(t))
	if err != nil {
		t.Fatal(err)
	}
	l.w = halfWriter{w: l.w, after: func() { _ = l.f.Close() }}
	if err := l.Log(rec("resume", DecisionExecuted)); err == nil {
		t.Fatal("want an error")
	}
	if l.Usable() == nil {
		t.Fatal("a partial record that cannot be removed must stop actions")
	}
}

func TestTornTailRepaired(t *testing.T) {
	for _, strict := range []bool{true, false} {
		path := logPath(t)
		writeChain(t, path)
		whole := readLog(t, path)
		if err := os.WriteFile(path, []byte(whole[:len(whole)-20]), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyFile(path); err == nil || !strings.Contains(err.Error(), "unfinished") {
			t.Fatalf("verify of a torn log = %v", err)
		}
		l, err := open(path, strict)
		if err != nil {
			t.Fatalf("a torn tail must open: %v", err)
		}
		mustLog(t, l, rec("suspend", DecisionAttempting))
		_ = l.Close()
		mustVerify(t, path, 4) // two whole records, the repair, the new one

		if got := readLog(t, path); !strings.Contains(got, `"repair-log"`) {
			t.Fatalf("no record of the repair:\n%s", got)
		}
		torn, err := filepath.Glob(path + ".torn-*")
		if err != nil || len(torn) != 1 {
			t.Fatalf("fragment files = %v, %v", torn, err)
		}
		lines := strings.SplitAfter(whole, "\n")
		if want := lines[2][:len(lines[2])-20]; readLog(t, torn[0]) != want {
			t.Fatalf("fragment = %q, want %q", readLog(t, torn[0]), want)
		}
	}
}

func TestEditedTornLogIsLeftAsItIs(t *testing.T) {
	path := logPath(t)
	writeChain(t, path)
	edited := strings.Replace(readLog(t, path), "suspend", "resume!", 1) + `{"time":`
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVerified(path); err == nil {
		t.Fatal("want a refusal")
	}
	if readLog(t, path) != edited {
		t.Fatal("a refused log must not be changed")
	}
}

func TestFailoverKeepsTheChain(t *testing.T) {
	path := logPath(t)
	a, b := NewLeaderLog(path, true), NewLeaderLog(path, true)
	releaseA, err := a.Lead()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"suspend", "resume", "reconcile"} {
		mustLog(t, a, rec(op, DecisionExecuted))
	}
	releaseB, err := b.Lead() // before A noticed that it lost the lead
	if err != nil {
		t.Fatal(err)
	}
	defer releaseB()
	mustLog(t, b, rec("suspend", DecisionExecuted))
	releaseA()
	mustLog(t, b, rec("resume", DecisionExecuted))
	mustVerify(t, path, 5)
}

func TestTwoWritersKeepOneChain(t *testing.T) {
	path := logPath(t)
	var wg sync.WaitGroup
	for range 2 {
		l, err := OpenVerified(path)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = l.Close() }()
			for range 20 {
				if err := l.Log(rec("suspend", DecisionExecuted)); err != nil {
					t.Error(err)
					return
				}
				if _, err := VerifyFile(path); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	mustVerify(t, path, 40)
}

func TestStandbyHoldsNoWriter(t *testing.T) {
	path := logPath(t)
	h := NewLeaderLog(path, true)
	for _, d := range []Decision{DecisionAttempting, DecisionExecuted, DecisionDenied} {
		if err := h.Log(rec("suspend", d)); !errors.Is(err, ErrNotLeading) {
			t.Fatalf("%s on a standby = %v", d, err)
		}
	}
	if _, observed := h.Health(); observed {
		t.Fatal("a standby does not know the log's health")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a standby must not create the log: %v", err)
	}
}

func TestResultAfterLostLeadIsRecorded(t *testing.T) {
	path := logPath(t)
	h := NewLeaderLog(path, true)
	release, err := h.Lead()
	if err != nil {
		t.Fatal(err)
	}
	mustLog(t, h, rec("suspend", DecisionAttempting))
	release()
	mustLog(t, h, rec("suspend", DecisionExecuted))
	if err := h.Log(rec("suspend", DecisionAttempting)); !errors.Is(err, ErrNotLeading) {
		t.Fatalf("a new attempt without the lead = %v", err)
	}
	mustVerify(t, path, 2)
}

func TestAnEarlierTermsReleaseKeepsTheNewOne(t *testing.T) {
	h := NewLeaderLog(logPath(t), true)
	first, _ := h.Lead()
	second, _ := h.Lead()
	defer second()
	first()
	mustLog(t, h, rec("suspend", DecisionAttempting))
}

func TestUnansweredAttemptIsReportedOnce(t *testing.T) {
	path := logPath(t)
	l, err := OpenVerified(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	mustLog(t, l, rec("suspend", DecisionAttempting))
	mustLog(t, l, rec("suspend", DecisionExecuted))
	mustLog(t, l, rec("resume", DecisionAttempting))
	if got, err := VerifyFile(path); err != nil || len(got.Unanswered) != 1 {
		t.Fatalf("verify = %+v, %v", got, err)
	}
	for _, want := range []int{1, 0} {
		open, err := l.ReportUnanswered()
		if err != nil || len(open) != want {
			t.Fatalf("unanswered = %v, %v; want %d", open, err, want)
		}
	}
	mustVerify(t, path, 4)
	if !strings.Contains(readLog(t, path), `"interrupted"`) {
		t.Fatal("no interrupted record")
	}
}

func TestMovedOrCutLogRefuses(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"removed": os.Remove,
		"moved":   func(p string) error { return os.Rename(p, p+".old") },
		"cut":     func(p string) error { return os.Truncate(p, 0) },
		"foreign": func(p string) error {
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // test path
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			_, err = f.WriteString(`{"actor":"someone","hash":"x"}` + "\n")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := logPath(t)
			l, err := OpenVerified(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			mustLog(t, l, rec("suspend", DecisionExecuted))
			if err := damage(path); err != nil {
				t.Fatal(err)
			}
			if err := l.Log(rec("resume", DecisionAttempting)); err == nil {
				t.Fatal("want a refusal")
			}
			if l.Usable() == nil {
				t.Fatal("want unusable")
			}
		})
	}
}

func TestOddTextStillVerifies(t *testing.T) {
	path := logPath(t)
	l, err := OpenVerified(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	mustLog(t, l, Record{Op: "suspend", Reason: "bad bytes \xff\xfe here", Decision: DecisionFailed})
	mustLog(t, l, Record{Op: "suspend", Reason: strings.Repeat("é<", 2<<20), Decision: DecisionFailed})
	mustVerify(t, path, 2)
}

// TestEarlierReleaseStillVerifies reads a log written by the 0.23.0 code.
func TestEarlierReleaseStillVerifies(t *testing.T) {
	old, err := os.ReadFile("testdata/audit-0.23.0.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	path := logPath(t)
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := OpenVerified(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	mustLog(t, l, rec("suspend", DecisionAttempting))
	mustVerify(t, path, 4)
	if !strings.HasPrefix(readLog(t, path), string(old)) {
		t.Fatal("the old records changed")
	}
}

func TestArchive(t *testing.T) {
	path := logPath(t)
	writeChain(t, path)
	edited := strings.Replace(readLog(t, path), "resume", "suspend", 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	running, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = running.Close() }()

	aside, err := Archive(path)
	if err != nil {
		t.Fatal(err)
	}
	if readLog(t, aside) != edited {
		t.Fatal("the old log must be intact")
	}
	sum := sha256.Sum256([]byte(edited))
	got := readLog(t, path)
	if !strings.Contains(got, filepath.Base(aside)) || !strings.Contains(got, "sha256:"+hex.EncodeToString(sum[:])) {
		t.Fatalf("the new log must name the old file and its hash:\n%s", got)
	}
	mustVerify(t, path, 1)
	if running.Log(rec("suspend", DecisionAttempting)) == nil {
		t.Fatal("a running writer must not accept records until its next start")
	}
	if _, err := Archive(path + ".none"); err == nil {
		t.Fatal("archiving nothing must fail")
	}
}
