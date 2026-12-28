// SPDX-License-Identifier: Apache-2.0

package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Ctrl-C during a paid confidence report must still print what was measured, and
// fail the command.
func TestInterruptedConfidenceReportIsPrinted(t *testing.T) {
	// Keeps the test binary alive if the command does not handle the signal itself.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, os.Interrupt)
	t.Cleanup(func() { signal.Stop(guard) })

	var requests atomic.Int32 // the server counts in its own goroutine
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second): // the command ignored the signal
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	cases := filepath.Join(dir, "cases")
	if err := os.Mkdir(cases, 0o750); err != nil {
		t.Fatal(err)
	}
	writeCompareCase(t, cases)
	cfg := filepath.Join(dir, "runlore.yaml")
	if err := os.WriteFile(cfg, []byte("model:\n  provider: openai\n  model: x\n  base_url: "+srv.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _ := captureStdoutStderr(t)
	err := RunEval([]string{"--config", cfg, "--cases", cases, "--confidence-report",
		"--report-dir", dir, "--stamp", "2026-01-02T03:04:05Z"})
	out := stdout()

	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v, want interrupted", err)
	}
	if !strings.Contains(out, "5 of 5 runs are missing") {
		t.Errorf("stdout:\n%s", out)
	}
	for _, ext := range []string{".md", ".json"} {
		path := filepath.Join(dir, "2026-01-02T03-04-05Z-confidence"+ext)
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d model requests, want none after the signal", n)
	}
}
