// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/whatchanged"
)

// dispatchOne runs one tool call the way the loop does.
func dispatchOne(tool Tool, args string, maxBytes int) toolResult {
	li := &LoopInvestigator{Log: slog.New(slog.DiscardHandler), MaxToolOutputBytes: maxBytes}
	return li.dispatchTools(context.Background(), map[string]Tool{tool.Name(): tool},
		[]providers.ToolCall{{ID: "1", Name: tool.Name(), Args: args}})[0]
}

// The time spent on an output follows what the model is shown, not what the tool returned.
func TestToolOutputIsBoundedBeforeRedaction(t *testing.T) {
	line := "2026-01-02T03:04:05Z level=info msg=\"request served\"\n"
	out := "first line\n" + strings.Repeat(line, (32<<20)/len(line)) + "last line"
	start := time.Now()
	res := dispatchOne(staticTool{name: "static", out: out}, "{}", 32<<10)
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("a %d MiB output took %v", len(out)>>20, took)
	}
	for _, want := range []string{"first line\n", "\nlast line"} {
		if !strings.Contains(res.content, want) {
			t.Errorf("the output has lost %q", want)
		}
	}
	m := regexp.MustCompile(`\[truncated (\d+) bytes\]`).FindAllStringSubmatch(res.content, -1)
	if len(m) != 1 {
		t.Fatalf("%d truncation marks, want 1", len(m))
	}
	shown := strings.Count(res.content, line)*len(line) + len("first line\n") + len("last line")
	if n, _ := strconv.Atoi(m[0][1]); n != res.trimmed || n < len(out)-shown-2*len(line) || n > len(out)-shown {
		t.Errorf("announced %s bytes and counted %d, %d are missing", m[0][1], res.trimmed, len(out)-shown)
	}
}

// So does the time spent on an error, which is shown and noted as a gap, and on what a
// recalled answer is checked against.
func TestLongErrorsAndConfirmationsAreBoundedBeforeRedaction(t *testing.T) {
	long := strings.Repeat("the server answered: request refused\n", 1<<20)
	for name, read := range map[string]func(ctx context.Context, li *LoopInvestigator) string{
		"error": func(ctx context.Context, li *LoopInvestigator) string {
			tool := &fakeConfirmTool{name: "query_logs", err: errors.New(long)}
			return li.dispatchTools(ctx, map[string]Tool{tool.name: tool},
				[]providers.ToolCall{{ID: "1", Name: tool.name, Args: "{}"}})[0].content
		},
		"confirmation": func(ctx context.Context, li *LoopInvestigator) string {
			li.Tools = []Tool{&fakeConfirmTool{name: "kube_events", out: long}}
			inv, _ := li.confirmRecall(ctx, Request{Workload: providers.Workload{Namespace: "apps"}}, recalledInv())
			return strings.Join(inv.RootCauses[0].Evidence, "\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := WithGaps(context.Background())
			start := time.Now()
			out := read(ctx, &LoopInvestigator{Log: slog.New(slog.DiscardHandler), MaxToolOutputBytes: 32 << 10})
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("%d MiB took %v", len(long)>>20, took)
			}
			if !strings.Contains(out, "truncated") || len(gapsFrom(ctx)) == 0 {
				t.Errorf("no cut announced, gaps %v", gapsFrom(ctx))
			}
		})
	}
}

// What was left out before the redaction is announced even when the rest then fits.
func TestToolOutputCutBeforeRedactionIsAnnounced(t *testing.T) {
	pair := "password=" + strings.Repeat("x", 990) + "\n"
	res := dispatchOne(staticTool{name: "static", out: strings.Repeat(pair, 200)}, "{}", 4<<10)
	if res.trimmed < 150_000 || !strings.Contains(res.content, fmt.Sprintf("[truncated %d bytes]", res.trimmed)) {
		t.Errorf("counted %d bytes, got:\n%s", res.trimmed, res.content)
	}
	if strings.Contains(res.content, "xxx") {
		t.Error("a value is left")
	}
}

func testPrivateKey(t *testing.T) []string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	return strings.Split(strings.TrimSpace(string(p)), "\n")
}

func assertNoKey(t *testing.T, out string, key []string) {
	t.Helper()
	n := 0
	for _, l := range key[1 : len(key)-1] {
		if strings.Contains(out, l[:min(len(l), 20)]) {
			n++
		}
	}
	if n > 0 {
		t.Errorf("%d lines of a private key are left:\n%s", n, out)
	}
}

// The log tools show the newest messages: a key loses its first lines.
func TestLogToolsMaskPartOfAKey(t *testing.T) {
	key := testPrivateKey(t)
	for _, after := range []int{0, 20, 30, 45, 49} {
		var lines providers.LogResult
		add := func(s string) {
			at := time.Date(2026, 1, 2, 3, 4, len(lines), 0, time.UTC)
			lines = append(lines, providers.LogLine{Time: at, Message: "web/app: " + s})
		}
		for _, l := range key {
			add(l)
		}
		for i := range after {
			add("message " + strings.Repeat(string(rune('a'+i%26)), 1+i/26))
		}
		for name, tool := range map[string]Tool{
			"pod_logs":        PodLogsTool{Logs: &fakeWorkloadLogs{lines: lines}, IncidentNamespace: "apps"},
			"controller_logs": ControllerLogsTool{Logs: &fakeWorkloadLogs{lines: lines}},
		} {
			t.Run(fmt.Sprintf("%s/%d after", name, after), func(t *testing.T) {
				const args = `{"namespace":"apps","controller":"kustomize-controller"}`
				out, err := tool.Call(context.Background(), args)
				if err != nil {
					t.Fatal(err)
				}
				assertNoKey(t, out, key)
				assertNoKey(t, dispatchOne(tool, args, 32<<10).content, key)
			})
		}
	}
}

// controller_logs keeps the lines that name a resource, which can be one line of a key.
func TestControllerLogsMasksAKeyBeforeFiltering(t *testing.T) {
	key := testPrivateKey(t)
	var lines providers.LogResult
	for _, l := range key {
		lines = append(lines, providers.LogLine{Message: "ctrl: " + l})
	}
	lines = append(lines, providers.LogLine{Message: "ctrl: apps/web failed"})
	tool := ControllerLogsTool{Logs: &fakeWorkloadLogs{lines: lines}}
	word := key[3][10:16]
	out, err := tool.Call(context.Background(), `{"controller":"kustomize-controller","resource":"`+word+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	assertNoKey(t, out, key)
}

// query_logs shows its first rows: one line of a key may be the last of them.
func TestLogRowsMaskPartOfAKey(t *testing.T) {
	key := testPrivateKey(t)
	var lines providers.LogResult
	for i := range maxToolRows - 1 {
		lines = append(lines, providers.LogLine{Message: "message " + strings.Repeat(string(rune('a'+i%26)), 1+i/26)})
	}
	for _, l := range key[1 : len(key)-1] {
		lines = append(lines, providers.LogLine{Message: l})
	}
	var b strings.Builder
	renderLogLines(&b, lines, "more lines")
	assertNoKey(t, b.String(), key)
}

// The diff tools show the start of a long patch: a key loses its last lines.
func TestDiffToolsMaskPartOfAKey(t *testing.T) {
	key := testPrivateKey(t)
	for before := 150; before <= 200; before += 7 {
		var patch strings.Builder
		patch.WriteString("@@ -0,0 +1,300 @@\n")
		for i := range before {
			fmt.Fprintf(&patch, "+  key%d: %s\n", i, strings.Repeat("v", 80))
		}
		patch.WriteString("+  server.pem: |\n+    " + strings.Join(key, "\n+    ") + "\n+  last: line\n")
		diff := providers.Diff{Files: []providers.FileDiff{{Path: "cm.yaml", Patch: patch.String()}}}
		gitops := fakeGitOps{changes: []providers.Change{{
			Workload: providers.Workload{Kind: "Kustomization", Name: "apps", Namespace: "flux-system"},
			Engine:   providers.EngineFlux, Type: providers.ChangeSync, FromRev: "aaa", ToRev: "bbb",
		}}, diff: diff}
		t.Run(fmt.Sprintf("what_changed/%d", before), func(t *testing.T) {
			assertNoKey(t, dispatchOne(WhatChangedTool{GitOps: gitops}, `{"namespace":"flux-system"}`, 32<<10).content, key)
		})
		t.Run(fmt.Sprintf("source_diff/%d", before), func(t *testing.T) {
			for _, zoom := range [][]string{nil, {"cm.yaml"}} {
				out, _ := redactOutput(renderSourceChanges(whatchanged.SourceChanges{Diff: diff}, zoom), 32<<10)
				assertNoKey(t, out, key)
			}
		})
	}
}

// A change inside a key shows neither its BEGIN nor its END, and the cut may leave a
// single line of it.
func TestDiffToolsMaskOneLineOfAKey(t *testing.T) {
	key := testPrivateKey(t)
	patch := "@@ -1,300 +1,300 @@\n" + strings.Repeat("+a: b\n", maxPatchLines-2) + " " + strings.Join(key[1:9], "\n ") + "\n"
	assertNoKey(t, capPatch(strings.Split(strings.TrimRight(patch, "\n"), "\n")), key)

	one := strings.Index(patch, key[1]) + len(key[1]) + 1
	for budget := one; budget < one+20; budget++ {
		var b strings.Builder
		writeHunk(&b, "f", patch, budget)
		assertNoKey(t, b.String(), key)
	}
}

// A hunk is cut between two lines, so that no value is cut in two.
func TestWriteHunkCutsBetweenLines(t *testing.T) {
	line := "+token: ghp_Zk3mQ8vT1xW5yB7nC9dF2gH4jL6pR0sUaE\n"
	for budget := 100; budget < 100+len(line); budget++ {
		var b strings.Builder
		writeHunk(&b, "f", strings.Repeat(line, 50), budget)
		body := strings.TrimSuffix(strings.TrimPrefix(b.String(), "--- f\n"), "[truncated — use paths to zoom]\n")
		if rest := strings.ReplaceAll(body, line, ""); strings.TrimSpace(rest) != "" {
			t.Fatalf("budget %d: part of a line is left: %q", budget, rest)
		}
	}
	// A line longer than the budget is cut in the middle, but not in a word.
	long := "+" + strings.Repeat("ok ", 100) + "ghp_Zk3mQ8vT1xW5yB7nC9dF2gH4jL6pR0sUaE"
	for budget := 301; budget < len(long); budget++ {
		var b strings.Builder
		writeHunk(&b, "f", long, budget)
		if out := b.String(); strings.Contains(out, "ghp_") || !strings.Contains(out, "ok ok") {
			t.Fatalf("budget %d: got %q", budget, out)
		}
	}
}

// The values cut to a fixed length are redacted first: a cut token matches no rule.
func TestShortValuesAreRedactedBeforeTheCut(t *testing.T) {
	const token = "ghp_Zk3mQ8vT1xW5yB7nC9dF2gH4jL6pR0sUaE"
	for name, tc := range map[string]struct {
		length int
		cut    func(string) string
	}{
		"seed value": {maxSeedValueRunes, clipSeedValue},
		"row":        {perRowMsgCap, trimRow},
		"paused": {maxStateValue, func(s string) string {
			var b strings.Builder
			writeObjectState(&b, providers.ObjectState{Paused: s})
			return b.String()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			for keep := 5; keep < len(token); keep++ {
				in := strings.Repeat("a ", tc.length)[:max(0, tc.length-keep)] + token + strings.Repeat(" b", 200)
				if out := tc.cut(in); strings.Contains(out, token[:5]) {
					t.Fatalf("%d characters of a token are left: %q", keep, out)
				}
			}
		})
	}
}
