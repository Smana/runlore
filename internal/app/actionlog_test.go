// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/httpx"
)

// recorder counts what a fake backend received.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *recorder) add(s string) { r.mu.Lock(); defer r.mu.Unlock(); r.lines = append(r.lines, s) }

func (r *recorder) count(sub string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// fakeModel answers every turn with findings that propose suspending apps/web.
func fakeModel(t *testing.T) *httptest.Server {
	findings := `{"confidence":0.9,"verdict":"action_required","root_causes":[{"summary":"web rollout is broken",` +
		`"confidence":0.9,"evidence":["kube events: BackOff"]}],"actions":[{"description":"suspend web","op":"suspend",` +
		`"cause":0,"target":{"kind":"Kustomization","namespace":"apps","name":"web"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		name, args := "submit_findings", findings
		if strings.Contains(string(body), `"name":"submit_verdicts"`) {
			name, args = "submit_verdicts", `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.9,"failure_seen":true,"link_seen":true}]}`
		}
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
			"tool_calls": []any{map[string]any{"index": 0, "id": "1", "type": "function",
				"function": map[string]any{"name": name, "arguments": args}}}},
			"finish_reason": "tool_calls"}}})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fakeCluster is an API server that holds one Kustomization and records writes.
func fakeCluster(t *testing.T, writes *recorder) {
	const obj = `{"apiVersion":"kustomize.toolkit.fluxcd.io/v1","kind":"Kustomization","metadata":{"name":"web","namespace":"apps"},"spec":{}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.add(r.Method + " " + r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/namespaces/apps/kustomizations/web") {
			_, _ = io.WriteString(w, obj)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	yaml := "apiVersion: v1\nkind: Config\ncurrent-context: t\nclusters: [{name: t, cluster: {server: \"" + srv.URL + "\"}}]\n" +
		"contexts: [{name: t, context: {cluster: t, user: t}}]\nusers: [{name: t, user: {}}]\n"
	if err := os.WriteFile(kubeconfig, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
}

type served struct {
	t             *testing.T
	url           string
	slack, writes *recorder
}

func (s served) do(method, path, body string) (int, string) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.url+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token") // webhook
	req.Header.Set("X-Approval-Token", "test-token")     // control endpoints
	resp, err := httpx.SecureClient(10 * time.Second).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// serve runs the real `lore serve` against fakes, until the test ends.
func serve(t *testing.T, mode, auditPath string) served {
	t.Helper()
	s := served{t: t, slack: &recorder{}, writes: &recorder{}}
	fakeCluster(t, s.writes)
	slack := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.slack.add(string(b))
	}))
	t.Cleanup(slack.Close)
	t.Setenv("TEST_SLACK_URL", slack.URL)
	t.Setenv("TEST_TOKEN", "test-token")

	cfg := filepath.Join(t.TempDir(), "runlore.yaml")
	yaml := fmt.Sprintf(`sources:
  alertmanager: {}
triggers:
  incidents:
    match: {severity: [critical]}
model: {provider: openai, base_url: %q, model: fake}
notify:
  slack: {webhook_url_env: TEST_SLACK_URL}
server: {webhook_token_env: TEST_TOKEN}
actions:
  mode: %s
  require_approval: true
  approval_token_env: TEST_TOKEN
  audit_log_path: %q
  allow: {namespaces: [apps], kinds: [Kustomization], reversible_only: true}
  auto: {min_confidence: 0.01, max_per_window: 5}
`, fakeModel(t).URL, mode, auditPath)
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	s.url = "http://" + addr

	done := make(chan error, 1)
	go func() { done <- RunServe("test", []string{"--config", cfg, "--addr", addr}) }()
	waitFor(t, "the server", func() bool {
		select {
		case err := <-done:
			t.Fatalf("serve did not start: %v", err)
		default:
		}
		code, _ := s.do(http.MethodGet, "/healthz", "")
		return code == http.StatusOK
	})
	t.Cleanup(func() {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM) // RunServe's own signal handler
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("serve did not stop")
		}
	})
	return s
}

func (s served) alert() {
	s.t.Helper()
	code, body := s.do(http.MethodPost, "/webhook/alertmanager",
		`{"alerts":[{"status":"firing","labels":{"alertname":"WebDown","severity":"critical","namespace":"apps","workload":"web","workload_type":"Kustomization"},"fingerprint":"fp1","startsAt":"2026-12-27T00:00:00Z"}]}`)
	if code >= 300 {
		s.t.Fatalf("webhook: %d %s", code, body)
	}
}

// act drives the proposed action the way the mode does.
func (s served) act(mode string, edited bool) {
	s.t.Helper()
	// Auto runs it by itself; with an unusable log, approve mode offers nothing to approve.
	if mode == "auto" || edited {
		waitFor(s.t, "the findings", func() bool { return s.slack.count("web rollout is broken") > 0 })
		return
	}
	var pending []struct{ ID string }
	waitFor(s.t, "a pending action", func() bool {
		_, body := s.do(http.MethodGet, "/actions", "")
		return json.Unmarshal([]byte(body), &pending) == nil && len(pending) > 0
	})
	if code, body := s.do(http.MethodPost, "/actions/"+pending[0].ID+"/approve", ""); code != http.StatusOK {
		s.t.Errorf("approve = %d %s", code, body)
	}
}

func TestEditedLogStartsWithoutActions(t *testing.T) {
	for _, mode := range []string{"approve", "auto"} {
		for _, edited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s edited=%t", mode, edited), func(t *testing.T) {
				path := writeIntactChain(t, t.TempDir())
				if edited {
					path = writeBrokenChain(t, t.TempDir())
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				s := serve(t, mode, path)
				if mode == "auto" {
					if code, body := s.do(http.MethodPost, "/actions/resume", ""); code != http.StatusOK {
						t.Fatalf("resume: %d %s", code, body)
					}
				}
				s.alert()
				s.act(mode, edited)

				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !edited { // the control: the same flow does act on a sound log
					waitFor(t, "the action", func() bool { return s.writes.count("kustomizations/web") > 0 })
					if n := s.slack.count(actionLogLine); n != 0 {
						t.Errorf("%d action log lines on a sound log", n)
					}
					return
				}
				if n := s.writes.count("kustomizations/web"); n != 0 {
					t.Errorf("an action ran against an edited log: %d writes", n)
				}
				if mode == "approve" {
					if s.slack.count("Not offered for approval: the action log cannot be used") == 0 {
						t.Error("the card does not say why no approval is offered")
					}
					if s.slack.count("runlore_approve") != 0 {
						t.Error("the card offers a button")
					}
					if _, body := s.do(http.MethodGet, "/actions", ""); strings.TrimSpace(body) != "[]" {
						t.Errorf("pending = %s", body)
					}
				}
				if mode == "auto" && s.slack.count("action refused") == 0 {
					t.Error("the findings do not say that the action was refused")
				}
				waitFor(t, "the start-up line", func() bool { return s.slack.count(actionLogLine) > 0 })
				if n := s.slack.count(actionLogLine); n != 1 {
					t.Errorf("%d action log lines, want 1", n)
				}
				if string(after) != string(before) {
					t.Error("an edited log must be left as it is")
				}
			})
		}
	}
}

func TestReadOnlyModesUnchanged(t *testing.T) {
	for _, mode := range []string{"off", "suggest"} {
		t.Run(mode, func(t *testing.T) {
			path := writeBrokenChain(t, t.TempDir())
			before, _ := os.ReadFile(path) //nolint:gosec // test path
			s := serve(t, mode, path)
			s.alert()
			waitFor(t, "the findings", func() bool { return s.slack.count("web rollout is broken") > 0 })
			if n := s.slack.count(actionLogLine); n != 0 {
				t.Errorf("%d action log lines, want a warning in the log only", n)
			}
			if after, _ := os.ReadFile(path); !strings.HasPrefix(string(after), string(before)) { //nolint:gosec // test path
				t.Error("the old records changed")
			}
		})
	}
}

// Upkeep records in the same log: it stops with the actions, and only in a mode that acts.
func TestActionLogUpkeep(t *testing.T) {
	for mode, want := range map[config.ActionMode]bool{
		config.ActionApprove: false, config.ActionAuto: false, config.ActionSuggest: true, config.ActionOff: true,
	} {
		cfg := &config.Config{}
		cfg.Actions.Mode = mode
		cfg.Actions.AuditLogPath = writeBrokenChain(t, t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		if got := newActionLog(cfg, discardLog()).lead(ctx); got != want {
			t.Errorf("mode=%s: upkeep = %t, want %t", mode, got, want)
		}
		cancel()
	}
}
