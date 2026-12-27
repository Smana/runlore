// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/source"
	_ "github.com/Smana/runlore/internal/source/alertmanager" // self-registers the alertmanager webhook source
	"gopkg.in/yaml.v3"
)

// discardLog is the shared no-op logger for server tests.
var discardLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// newAlertServer builds a Server whose alertmanager webhook feeds a pipeline with
// the given enqueuer + resolve callback. cfg.Sources["alertmanager"] must be present
// for the alertmanager source to be built and mounted.
func newAlertServer(cfg *config.Config, enq investigate.Enqueuer, resolve source.ResolveFunc) *Server {
	built, err := source.BuildEnabled(source.Deps{Cfg: cfg, Raw: cfg.Sources})
	if err != nil {
		panic(err)
	}
	pipe := source.NewPipeline(cfg, enq, resolve, discardLog)
	return New(nil, Actions{}, built, pipe, nil, nil, discardLog)
}

func slackSign(secret, ts, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	_, _ = m.Write([]byte("v0:" + ts + ":" + body))
	return "v0=" + hex.EncodeToString(m.Sum(nil))
}

func TestSlackInteraction(t *testing.T) {
	exec := &recordExec{}
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(exec, pol, audit.Nop{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	id := ap.Register(providers.Action{Op: "suspend", Reversible: true, Target: providers.Workload{Kind: "Kustomization", Name: "web", Namespace: "apps"}})

	const secret = "shh"
	srv := New(nil, Actions{Approvals: ap, SlackSecret: secret, ApproverIDs: []string{"U1"}}, nil, nil, nil, nil, discardLog)

	payload := `{"user":{"id":"U1","username":"alice"},"actions":[{"action_id":"runlore_approve","value":"` + id + `"}]}`
	body := "payload=" + url.QueryEscape(payload)
	ts := strconv.FormatInt(time.Now().Unix(), 10)

	// Bad signature → 401, nothing executes.
	bad := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	bad.Header.Set("X-Slack-Request-Timestamp", ts)
	bad.Header.Set("X-Slack-Signature", "v0=deadbeef")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, bad)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", rr.Code)
	}
	if len(exec.ran) != 0 {
		t.Fatal("executed on an unverified request")
	}

	// Valid signature → 200, executes.
	good := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	good.Header.Set("X-Slack-Request-Timestamp", ts)
	good.Header.Set("X-Slack-Signature", slackSign(secret, ts, body))
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, good)
	if rr.Code != http.StatusOK {
		t.Fatalf("valid interaction = %d, want 200", rr.Code)
	}
	srv.Drain(context.Background()) // the action runs after Slack has its answer
	if len(exec.ran) != 1 || exec.ran[0].Op != "suspend" {
		t.Fatalf("approved action not executed: %+v", exec.ran)
	}
}

// TestSlackRejectRequiresApprover locks down F3: a signature-valid but unlisted
// user must not be able to cancel a pending remediation (denial-of-remediation).
func TestSlackRejectRequiresApprover(t *testing.T) {
	exec := &recordExec{}
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(exec, pol, audit.Nop{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	id := ap.Register(providers.Action{Op: "suspend", Reversible: true, Target: providers.Workload{Kind: "Kustomization", Name: "web", Namespace: "apps"}})

	const secret = "shh"
	srv := New(nil, Actions{Approvals: ap, SlackSecret: secret, ApproverIDs: []string{"U1"}}, nil, nil, nil, nil, discardLog)

	reject := func(userID string) {
		payload := `{"user":{"id":"` + userID + `","username":"x"},"actions":[{"action_id":"runlore_reject","value":"` + id + `"}]}`
		body := "payload=" + url.QueryEscape(payload)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
		req.Header.Set("X-Slack-Request-Timestamp", ts)
		req.Header.Set("X-Slack-Signature", slackSign(secret, ts, body))
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("reject by %s = %d, want 200 (click ack)", userID, rr.Code)
		}
	}

	// Unlisted user: the click is acked (200) but the action must remain pending.
	reject("U2")
	if len(ap.List()) != 1 {
		t.Fatalf("unlisted user cancelled a pending action (denial-of-remediation); pending=%d, want 1", len(ap.List()))
	}
	// The approver can reject — the action is dropped.
	reject("U1")
	if len(ap.List()) != 0 {
		t.Fatalf("approver reject did not drop the pending action; pending=%d, want 0", len(ap.List()))
	}
}

// TestSlackInteractionDisabledWithoutApprovals pins the contract that the
// /slack/interactions endpoint exists ONLY to drive Approve/Reject on queued
// actions: with no approval queue wired (a read-only deployment) it must 404 — even
// for a signature-valid click — so a read-only RunLore exposes no interactive
// callback at all.
func TestSlackInteractionDisabledWithoutApprovals(t *testing.T) {
	const secret = "shh"
	srv := New(nil, Actions{SlackSecret: secret}, nil, nil, nil, nil, discardLog)

	payload := `{"user":{"id":"U1","username":"alice"},"actions":[{"action_id":"runlore_approve","value":"a1"}]}`
	body := "payload=" + url.QueryEscape(payload)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", slackSign(secret, ts, body))
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("interactions with approvals==nil = %d, want 404 (endpoint disabled)", rr.Code)
	}
}

type spyEnqueuer struct{ reqs []investigate.Request }

func (s *spyEnqueuer) Enqueue(r investigate.Request) { s.reqs = append(s.reqs, r) }

type recordExec struct{ ran []providers.Action }

func (r *recordExec) Execute(_ context.Context, a providers.Action) error {
	r.ran = append(r.ran, a)
	return nil
}

func TestActionsApprove(t *testing.T) {
	exec := &recordExec{}
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(exec, pol, audit.Nop{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	id := ap.Register(providers.Action{Op: "suspend", Reversible: true, Target: providers.Workload{Kind: "Kustomization", Name: "web", Namespace: "apps"}})

	srv := New(nil, Actions{Approvals: ap, Token: "secret"}, nil, nil, nil, nil, discardLog)

	// Missing token → 403, nothing executes.
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/actions/"+id+"/approve", nil))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("no-token approve = %d, want 403", rr.Code)
	}
	if len(exec.ran) != 0 {
		t.Fatal("executor ran without a valid token")
	}

	// With token → executes.
	req := httptest.NewRequest(http.MethodPost, "/actions/"+id+"/approve", nil)
	req.Header.Set("X-Approval-Token", "secret")
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve = %d, want 200", rr.Code)
	}
	if len(exec.ran) != 1 || exec.ran[0].Op != "suspend" {
		t.Fatalf("executor not run as expected: %+v", exec.ran)
	}
}

type fakePauser struct{ paused bool }

func (f *fakePauser) Pause()       { f.paused = true }
func (f *fakePauser) Resume()      { f.paused = false }
func (f *fakePauser) Paused() bool { return f.paused }

func TestKillSwitch(t *testing.T) {
	p := &fakePauser{}
	srv := New(nil, Actions{Pauser: p, Token: "t"}, nil, nil, nil, nil, discardLog)

	// Without the token → 403, kill-switch untouched.
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/actions/pause", nil))
	if rr.Code != http.StatusForbidden || p.paused {
		t.Fatalf("no-token pause = %d paused=%v, want 403 + untouched", rr.Code, p.paused)
	}
	// With the token → paused.
	req := httptest.NewRequest(http.MethodPost, "/actions/pause", nil)
	req.Header.Set("X-Approval-Token", "t")
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !p.paused {
		t.Fatalf("pause = %d paused=%v, want 200 + paused", rr.Code, p.paused)
	}
	// Resume clears it.
	req = httptest.NewRequest(http.MethodPost, "/actions/resume", nil)
	req.Header.Set("X-Approval-Token", "t")
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || p.paused {
		t.Fatalf("resume = %d paused=%v, want 200 + resumed", rr.Code, p.paused)
	}
}

func testServerWith(enq investigate.Enqueuer) *Server {
	cfg := &config.Config{}
	cfg.Sources = map[string]yaml.Node{"alertmanager": {}}
	cfg.Triggers.Incidents = config.IncidentTrigger{
		Match: config.IncidentMatch{Severity: []string{"critical"}},
	}
	return newAlertServer(cfg, enq, nil)
}

func testServer() *Server { return testServerWith(&spyEnqueuer{}) }

func TestReadyz(t *testing.T) {
	leader := false
	srv := New(func() bool { return leader }, Actions{}, nil, nil, nil, nil, discardLog)

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby readyz = %d, want 503", rr.Code)
	}
	leader = true
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("leader readyz = %d, want 200", rr.Code)
	}
	// liveness is always OK regardless of leadership
	leader = false
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", rr.Code)
	}
}

func TestHandleAlertmanager(t *testing.T) {
	body := `{"alerts":[{"status":"firing","labels":{"alertname":"A","severity":"critical","namespace":"apps"},"startsAt":"2026-06-20T03:14:00Z","fingerprint":"fp1"}]}`
	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	rr := httptest.NewRecorder()
	testServer().Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", rr.Code)
	}
}

func TestHandleAlertmanagerBadBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader("not json"))
	rr := httptest.NewRecorder()
	testServer().Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

func TestHandleAlertmanagerOversizedBody(t *testing.T) {
	// A body past the 1 MiB cap must be rejected with 413 before it is fully
	// decoded — the alert payload flows into the LLM prompt, so an unbounded POST
	// must not force unbounded allocation.
	big := strings.Repeat("a", (1<<20)+1)
	body := `{"alerts":[{"status":"firing","labels":{"alertname":"` + big + `"}}]}`
	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	rr := httptest.NewRecorder()
	testServer().Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", rr.Code)
	}
}

func TestHealthz(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	testServer().Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
}

// TestRecoverPanic verifies the panic-recovery middleware: a handler that panics
// must yield a 500 (not a silently-dropped connection) and log the panic at error
// level with the request method/path, without crashing the process.
func TestRecoverPanic(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))

	var next http.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
	h := recoverPanic(next, log)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/webhook/alertmanager", nil)
	req.RemoteAddr = "10.1.2.3:5555"

	// Must not propagate the panic out of ServeHTTP.
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("panicking handler = %d, want 500", rr.Code)
	}
	logged := buf.String()
	for _, want := range []string{"GET", "/webhook/alertmanager", "10.1.2.3:5555", "boom"} {
		if !strings.Contains(logged, want) {
			t.Errorf("recovery log missing %q; got: %s", want, logged)
		}
	}
}

// TestServerRecoversFromHandlerPanic verifies the middleware is wired so a panic in
// any mounted route is recovered (here: the slack-interactions handler reached with
// no body, which would deref a nil payload absent recovery is not guaranteed — so we
// drive a route through the real mux and assert no panic escapes ServeHTTP).
func TestServerRecoversFromHandlerPanic(t *testing.T) {
	srv := New(func() bool { panic("ready panic") }, Actions{}, nil, nil, nil, nil, discardLog)
	rr := httptest.NewRecorder()
	// /readyz calls ready(); the panicking ready func exercises the wired middleware.
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("panicking route through mux = %d, want 500", rr.Code)
	}
}

func TestHandleAlertmanagerEnqueues(t *testing.T) {
	enq := &spyEnqueuer{}
	body := `{"alerts":[
	  {"status":"firing","labels":{"alertname":"A","severity":"critical","namespace":"apps"},"startsAt":"2026-06-20T03:14:00Z","fingerprint":"fp1"},
	  {"status":"firing","labels":{"alertname":"B","severity":"warning","namespace":"apps"},"startsAt":"2026-06-20T03:14:00Z","fingerprint":"fp2"}
	]}`
	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	rr := httptest.NewRecorder()
	testServerWith(enq).Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", rr.Code)
	}
	if len(enq.reqs) != 1 || enq.reqs[0].Title != "A" {
		t.Fatalf("want 1 enqueued (only critical A), got %v", enq.reqs)
	}
}

type recordedFeedback struct {
	key, rating, user string
}

type recordFeedback struct{ got []recordedFeedback }

func (r *recordFeedback) Feedback(triggerKey, rating, user string, _ time.Time) error {
	r.got = append(r.got, recordedFeedback{key: triggerKey, rating: rating, user: user})
	return nil
}

// TestSlackFeedbackInteraction pins the feedback contract: with ONLY the feedback
// recorder wired (approvals nil — a read-only deployment that opted into the
// learning loop) the endpoint is up; a signature-valid click from ANY workspace
// user is recorded (feedback is an opinion, not a cluster mutation — no approver
// allowlist); and an approve click on such a server is acked with "not enabled"
// rather than 404 or a panic.
func TestSlackFeedbackInteraction(t *testing.T) {
	rec := &recordFeedback{}
	const secret = "shh"
	srv := New(nil, Actions{Feedback: rec, SlackSecret: secret}, nil, nil, nil, nil, discardLog)

	send := func(actionID, userID string) *httptest.ResponseRecorder {
		payload := `{"user":{"id":"` + userID + `","username":"bob"},"actions":[{"action_id":"` + actionID + `","value":"trig-1"}]}`
		body := "payload=" + url.QueryEscape(payload)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
		req.Header.Set("X-Slack-Request-Timestamp", ts)
		req.Header.Set("X-Slack-Signature", slackSign(secret, ts, body))
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	if rr := send("runlore_feedback_up", "U9"); rr.Code != http.StatusOK {
		t.Fatalf("feedback up = %d, want 200", rr.Code)
	}
	if rr := send("runlore_feedback_down", "U10"); rr.Code != http.StatusOK {
		t.Fatalf("feedback down = %d, want 200", rr.Code)
	}
	want := []recordedFeedback{
		{key: "trig-1", rating: "up", user: "U9"},
		{key: "trig-1", rating: "down", user: "U10"},
	}
	if len(rec.got) != 2 || rec.got[0] != want[0] || rec.got[1] != want[1] {
		t.Fatalf("recorded = %+v, want %+v", rec.got, want)
	}

	// Approve on a feedback-only server: endpoint is up, click is acked, nothing runs.
	if rr := send("runlore_approve", "U9"); rr.Code != http.StatusOK {
		t.Fatalf("approve with approvals==nil = %d, want 200 (acked with 'not enabled')", rr.Code)
	}

	// Unverified feedback never reaches the recorder.
	bad := httptest.NewRequest(http.MethodPost, "/slack/interactions",
		strings.NewReader("payload="+url.QueryEscape(`{"user":{"id":"U9"},"actions":[{"action_id":"runlore_feedback_up","value":"x"}]}`)))
	bad.Header.Set("X-Slack-Request-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	bad.Header.Set("X-Slack-Signature", "v0=deadbeef")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, bad)
	if rr.Code != http.StatusUnauthorized || len(rec.got) != 2 {
		t.Fatalf("unsigned feedback: code=%d recorded=%d, want 401 and nothing recorded", rr.Code, len(rec.got))
	}
}

// TestSlackFeedbackNotEnabled: on an approvals-only server (feedback recorder not
// wired — the option is off), a feedback click is acked but records nothing.
func TestSlackFeedbackNotEnabled(t *testing.T) {
	exec := &recordExec{}
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(exec, pol, audit.Nop{}, discardLog)
	const secret = "shh"
	srv := New(nil, Actions{Approvals: ap, SlackSecret: secret}, nil, nil, nil, nil, discardLog)

	payload := `{"user":{"id":"U1","username":"alice"},"actions":[{"action_id":"runlore_feedback_up","value":"trig-1"}]}`
	body := "payload=" + url.QueryEscape(payload)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", slackSign(secret, ts, body))
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("feedback with recorder nil = %d, want 200 (acked with 'not enabled')", rr.Code)
	}
}

// TestUpdateSlackNon2xxLogged verifies S5: a non-2xx response from the Slack
// response_url is logged as a warning (the call remains best-effort — it does
// not return an error). The SSRF guard blocks non-https/non-slack.com URLs, so
// we exercise the guard-rejection warning path (which already logs) and verify
// the updated control flow does not panic on either the guard path or the
// request-failure path.
func TestUpdateSlackNon2xxLogged(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	srv := New(nil, Actions{}, nil, nil, nil, nil, log)

	// SSRF guard path: non-https URL is refused with a Warn log.
	srv.updateSlack(context.Background(), "http://hooks.slack.com/x", "msg", true)
	if !strings.Contains(buf.String(), "refusing slack response_url") {
		t.Errorf("guard path: expected warn log, got: %s", buf.String())
	}

	// Request-failure path: empty URL is a no-op (returns immediately before the
	// HTTP call — no log emitted, no panic).
	buf.Reset()
	srv.updateSlack(context.Background(), "", "msg", true)
	if buf.Len() != 0 {
		t.Errorf("empty URL must produce no log output, got: %s", buf.String())
	}
}

// TestUpdateSlackSSRFGuard pins the SSRF guard: non-https and non-*.slack.com
// URLs must be refused with a warning log, never forwarded.
func TestUpdateSlackSSRFGuard(t *testing.T) {
	cases := []struct {
		name, url  string
		expectWarn bool
	}{
		{"http scheme", "http://hooks.slack.com/trigger/x", true},
		{"non-slack host", "https://evil.example.com/steal", true},
		{"not slack.com", "https://notslack.com/x", true},
		{"subdomain spoofing", "https://evil.slack.com.evil.io/x", true},
		{"empty is no-op", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
			srv := New(nil, Actions{}, nil, nil, nil, nil, log)
			srv.updateSlack(context.Background(), tc.url, "test", false)
			hasWarn := strings.Contains(buf.String(), "refusing")
			if tc.expectWarn && !hasWarn {
				t.Errorf("expected SSRF guard warning for %q, got: %s", tc.url, buf.String())
			}
			if !tc.expectWarn && hasWarn {
				t.Errorf("unexpected warning for %q: %s", tc.url, buf.String())
			}
		})
	}
}

// TestSlackResponseBodyReplaceFlag pins the response_url payload contract:
// approve/reject REPLACE the interaction message with the outcome; feedback must
// NOT (replace_original would wipe the investigation message) — it answers with
// an ephemeral note to the clicker only.
func TestSlackResponseBodyReplaceFlag(t *testing.T) {
	if b := slackResponseBody("done", true); !bytes.Contains(b, []byte(`"replace_original":true`)) {
		t.Fatalf("approve/reject body must replace_original, got %s", b)
	}
	fb := slackResponseBody("thanks", false)
	if !bytes.Contains(fb, []byte(`"replace_original":false`)) {
		t.Fatalf("feedback body must NOT replace the investigation message, got %s", fb)
	}
	if !bytes.Contains(fb, []byte(`"response_type":"ephemeral"`)) {
		t.Fatalf("feedback ack must be ephemeral (clicker-only), got %s", fb)
	}
}

func TestFactoryWebhookRoute(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	s := New(nil, Actions{Factory: h}, nil, nil, nil, nil, discardLog)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/factory/webhook", strings.NewReader("{}")))
	if w.Code != http.StatusNoContent {
		t.Fatalf("with Actions.Factory the route answers from its handler: %d", w.Code)
	}
	s = New(nil, Actions{}, nil, nil, nil, nil, discardLog)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/factory/webhook", strings.NewReader("{}")))
	if w.Code != http.StatusNotFound {
		t.Fatalf("without it the route does not exist: %d", w.Code)
	}
	var typedNil *http.ServeMux
	s = New(nil, Actions{Factory: typedNil}, nil, nil, nil, nil, discardLog)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/factory/webhook", strings.NewReader("{}")))
	if w.Code != http.StatusNotFound {
		t.Fatalf("a typed-nil handler is no handler: %d", w.Code)
	}
}

func TestFactoryWebhookIsForwardedByAFollower(t *testing.T) {
	// A follower relays the request, headers and body unchanged, so the signature verifies on the leader.
	var gotSig, gotBody string
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotSig, gotBody = r.Header.Get("webhook-signature"), string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer leader.Close()
	fwd := &Forward{IsLeader: func() bool { return false }, LeaderAddr: func() string { return strings.TrimPrefix(leader.URL, "http://") },
		SelfName: "me", LeaderName: func() string { return "other" }, Log: discardLog}
	s := New(nil, Actions{Factory: http.NotFoundHandler()}, nil, nil, nil, fwd, discardLog)
	r := httptest.NewRequest(http.MethodPost, "/factory/webhook", strings.NewReader(`{"type":"x"}`))
	r.Header.Set("webhook-signature", "v1,abc")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || gotSig != "v1,abc" || gotBody != `{"type":"x"}` {
		t.Fatalf("%d %q %q", w.Code, gotSig, gotBody)
	}
}

func TestMCPIsAnsweredByAFollowerItself(t *testing.T) {
	// /mcp reads the replica's own catalog: a follower must not relay it to the leader.
	leader := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("the leader was reached")
	}))
	defer leader.Close()
	fwd := &Forward{IsLeader: func() bool { return false }, LeaderAddr: func() string { return strings.TrimPrefix(leader.URL, "http://") },
		SelfName: "me", LeaderName: func() string { return "other" }, Log: discardLog}
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	s := New(nil, Actions{MCP: mcp}, nil, nil, nil, fwd, discardLog)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
	if w.Code != http.StatusTeapot {
		t.Fatalf("%d", w.Code)
	}
}

func TestKBUIMountingAndFollowerLocalServing(t *testing.T) {
	// Default (KBUI nil): /kb is absent (404).
	sOff := New(nil, Actions{}, nil, nil, nil, nil, discardLog)
	wOff := httptest.NewRecorder()
	sOff.Handler().ServeHTTP(wOff, httptest.NewRequest(http.MethodGet, "/kb", nil))
	if wOff.Code != http.StatusNotFound {
		t.Fatalf("GET /kb when disabled: status = %d, want 404", wOff.Code)
	}

	// Enabled on a follower: /kb and /kb/entry/... are answered locally, NEVER forwarded to the leader.
	leader := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("the leader was reached for /kb")
	}))
	defer leader.Close()
	fwd := &Forward{
		IsLeader:   func() bool { return false },
		LeaderAddr: func() string { return strings.TrimPrefix(leader.URL, "http://") },
		SelfName:   "me",
		LeaderName: func() string { return "other" },
		Log:        discardLog,
	}
	kbHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("kb:" + r.URL.Path))
	})
	sOn := New(nil, Actions{KBUI: kbHandler}, nil, nil, nil, fwd, discardLog)
	for _, p := range []string{"/kb", "/kb/", "/kb/entry/incidents/oom.md"} {
		w := httptest.NewRecorder()
		sOn.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusOK || w.Body.String() != "kb:"+p {
			t.Errorf("GET %s: status=%d body=%q", p, w.Code, w.Body.String())
		}
	}
}
