// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestAuditRecordHashUnchangedWithoutCluster(t *testing.T) {
	ts := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	// Legacy shape without the Cluster field.
	type legacyRecord struct {
		Time     time.Time `json:"time"`
		Actor    string    `json:"actor"`
		Op       string    `json:"op"`
		Target   string    `json:"target"`
		Decision Decision  `json:"decision"`
		Reason   string    `json:"reason,omitempty"`
		PrevHash string    `json:"prev_hash"`
		Hash     string    `json:"hash"`
	}

	legacy := legacyRecord{
		Time:     ts,
		Actor:    "auto",
		Op:       "suspend",
		Target:   "Kustomization/apps/web",
		Decision: DecisionExecuted,
		Reason:   "test",
		PrevHash: "prev123",
	}
	legacyBytes, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	legacySum := sha256.Sum256(legacyBytes)
	wantHash := hex.EncodeToString(legacySum[:])

	rec := Record{
		Time:     ts,
		Actor:    "auto",
		Op:       "suspend",
		Target:   "Kustomization/apps/web",
		Decision: DecisionExecuted,
		Reason:   "test",
		PrevHash: "prev123",
	}
	gotBytes, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if !bytes.Equal(gotBytes, legacyBytes) {
		t.Fatalf("JSON differs without Cluster:\ngot:  %s\nwant: %s", gotBytes, legacyBytes)
	}
	if gotHash := hashRecord(rec); gotHash != wantHash {
		t.Fatalf("hashRecord without Cluster = %q, want %q", gotHash, wantHash)
	}

	recWithCluster := rec
	recWithCluster.Cluster = "prod-a"
	withClusterBytes, err := json.Marshal(recWithCluster)
	if err != nil {
		t.Fatalf("marshal record with cluster: %v", err)
	}
	if !strings.Contains(string(withClusterBytes), `"cluster":"prod-a"`) {
		t.Fatalf("expected %q in JSON, got %s", `"cluster":"prod-a"`, withClusterBytes)
	}
	if gotHash := hashRecord(recWithCluster); gotHash == wantHash {
		t.Fatalf("hashRecord with Cluster must differ from hash without Cluster (%q)", gotHash)
	}

	var buf bytes.Buffer
	l := NewWriter(&buf)
	if err := l.Log(recWithCluster); err != nil {
		t.Fatalf("log with cluster: %v", err)
	}
	if err := Verify(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("verify chain with cluster: %v", err)
	}
}

func TestAuditRecordClusterBounded(t *testing.T) {
	longInvalid := strings.Repeat("a", maxField+100) + string([]byte{0xff, 0xfe})
	got := bounded(Record{Cluster: longInvalid})
	if len(got.Cluster) > maxField {
		t.Fatalf("bounded Cluster length = %d, want <= %d", len(got.Cluster), maxField)
	}
	if !utf8.ValidString(got.Cluster) {
		t.Fatalf("bounded Cluster is not valid UTF-8: %q", got.Cluster)
	}

	// Short invalid UTF-8 bytes must also be scrubbed so the logged chain verifies.
	shortInvalid := "prod-" + string([]byte{0xff, 0xfe}) + "-a"
	gotShort := bounded(Record{Cluster: shortInvalid})
	if !utf8.ValidString(gotShort.Cluster) {
		t.Fatalf("bounded short Cluster is not valid UTF-8: %q", gotShort.Cluster)
	}

	var buf bytes.Buffer
	l := NewWriter(&buf)
	if err := l.Log(Record{
		Actor:    "auto",
		Op:       "suspend",
		Target:   "Kustomization/apps/web",
		Cluster:  shortInvalid,
		Decision: DecisionExecuted,
	}); err != nil {
		t.Fatalf("log invalid-utf8 cluster: %v", err)
	}
	if err := Verify(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("verify chain after invalid-utf8 cluster: %v", err)
	}
}

func TestReportUnansweredPreservesCluster(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = l.Close() }()

	// Same actor, op, target on two different clusters.
	for _, cluster := range []string{"prod-a", "prod-b"} {
		if err := l.Log(Record{
			Actor:    "auto",
			Op:       "suspend",
			Target:   "Kustomization/apps/web",
			Cluster:  cluster,
			Decision: DecisionAttempting,
		}); err != nil {
			t.Fatalf("log attempting (%s): %v", cluster, err)
		}
	}
	// Only prod-a finishes; prod-b remains unanswered.
	if err := l.Log(Record{
		Actor:    "auto",
		Op:       "suspend",
		Target:   "Kustomization/apps/web",
		Cluster:  "prod-a",
		Decision: DecisionExecuted,
	}); err != nil {
		t.Fatalf("log executed (prod-a): %v", err)
	}

	open, err := l.ReportUnanswered()
	if err != nil {
		t.Fatalf("ReportUnanswered: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("want 1 unanswered attempt, got %d: %+v", len(open), open)
	}
	if open[0].Cluster != "prod-b" {
		t.Fatalf("unanswered Cluster = %q, want %q", open[0].Cluster, "prod-b")
	}

	// Verify the chain and confirm no unanswered attempts remain.
	rep, err := VerifyFile(path)
	if err != nil {
		t.Fatalf("VerifyFile: %v", err)
	}
	if rep.Records != 4 {
		t.Fatalf("VerifyFile Records = %d, want 4", rep.Records)
	}
	if len(rep.Unanswered) != 0 {
		t.Fatalf("VerifyFile Unanswered = %+v, want none", rep.Unanswered)
	}

	// Confirm the appended DecisionInterrupted record carries Cluster == "prod-b".
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 lines, got %d", len(lines))
	}
	var interrupted Record
	if err := json.Unmarshal([]byte(lines[3]), &interrupted); err != nil {
		t.Fatalf("unmarshal interrupted record: %v", err)
	}
	if interrupted.Decision != DecisionInterrupted {
		t.Fatalf("last record Decision = %q, want %q", interrupted.Decision, DecisionInterrupted)
	}
	if interrupted.Cluster != "prod-b" {
		t.Fatalf("interrupted record Cluster = %q, want %q", interrupted.Cluster, "prod-b")
	}

	// A second ReportUnanswered call must find nothing left open.
	openAgain, err := l.ReportUnanswered()
	if err != nil {
		t.Fatalf("second ReportUnanswered: %v", err)
	}
	if len(openAgain) != 0 {
		t.Fatalf("want 0 unanswered on second call, got %d", len(openAgain))
	}
}
