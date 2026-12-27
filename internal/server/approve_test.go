// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/slackcard"
)

const approveSecret = "shh"

// slowExec takes `takes`, then fails its first `fail` runs.
type slowExec struct {
	mu    sync.Mutex
	takes time.Duration
	fail  int
	ran   []string
	err   error
}

func (e *slowExec) Execute(ctx context.Context, a providers.Action) error {
	select {
	case <-time.After(e.takes):
	case <-ctx.Done():
		return ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, a.Target.Name)
	if len(e.ran) <= e.fail {
		return e.err
	}
	return nil
}

func (e *slowExec) runs() int { e.mu.Lock(); defer e.mu.Unlock(); return len(e.ran) }

type slackAnswer struct {
	Replace      bool             `json:"replace_original"`
	ResponseType string           `json:"response_type"`
	Text         string           `json:"text"`
	Blocks       []map[string]any `json:"blocks"`
}

// slackSpy stands in for Slack's response_url.
type slackSpy struct {
	mu  sync.Mutex
	got []slackAnswer
}

func (s *slackSpy) RoundTrip(r *http.Request) (*http.Response, error) {
	var a slackAnswer
	_ = json.NewDecoder(r.Body).Decode(&a)
	s.mu.Lock()
	s.got = append(s.got, a)
	s.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func (s *slackSpy) answers() []slackAnswer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]slackAnswer(nil), s.got...)
}

type memAudit struct {
	mu  sync.Mutex
	got []audit.Record
}

func (m *memAudit) Log(r audit.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.got = append(m.got, r)
	return nil
}

type approveRig struct {
	srv  *Server
	ap   *action.Approvals
	exec *slowExec
	spy  *slackSpy
	aud  *memAudit
}

func newApproveRig(exec *slowExec) approveRig {
	aud := &memAudit{}
	pol := action.New(config.ActionPolicy{Mode: config.ActionApprove, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	ap := action.NewApprovals(exec, pol, aud, discardLog)
	srv := New(nil, Actions{Approvals: ap, SlackSecret: approveSecret, ApproverIDs: []string{"U1"}, Token: "secret"}, nil, nil, nil, nil, discardLog)
	spy := &slackSpy{}
	srv.slackHTTP = &http.Client{Transport: spy}
	return approveRig{srv, ap, exec, spy, aud}
}

func (r approveRig) register(name string) string {
	return r.ap.Register(providers.Action{Op: "suspend", Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: name}})
}

// card is a delivered card with one Approve/Reject block per id.
func card(ids ...string) []map[string]any {
	blocks := []map[string]any{{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "the finding"}}}
	for _, id := range ids {
		blocks = append(blocks, map[string]any{"type": "actions", "elements": []any{
			map[string]any{"type": "button", "action_id": slackcard.ApproveActionID, "value": id},
			map[string]any{"type": "button", "action_id": slackcard.RejectActionID, "value": id},
		}})
	}
	return blocks
}

func clickBody(t *testing.T, user, actionID, value string, blocks []map[string]any) (body, ts, sig string) {
	t.Helper()
	p, err := json.Marshal(map[string]any{
		"response_url": "https://hooks.slack.com/actions/x",
		"user":         map[string]any{"id": user, "username": "u" + user},
		"channel":      map[string]any{"id": "C1"},
		"message":      map[string]any{"ts": "1.2", "text": "summary", "blocks": blocks},
		"actions":      []any{map[string]any{"action_id": actionID, "value": value}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body = "payload=" + url.QueryEscape(string(p))
	ts = strconv.FormatInt(time.Now().Unix(), 10)
	return body, ts, slackSign(approveSecret, ts, body)
}

func (r approveRig) click(t *testing.T, user, actionID, value string, blocks []map[string]any) {
	t.Helper()
	body, ts, sig := clickBody(t, user, actionID, value, blocks)
	req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
	rr := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("click = %d, want 200", rr.Code)
	}
}

func (r approveRig) drain() { r.srv.Drain(context.Background()) }

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lastCard is the latest card written back to Slack.
func lastCard(t *testing.T, spy *slackSpy) string {
	t.Helper()
	as := spy.answers()
	for i := len(as) - 1; i >= 0; i-- {
		if as[i].Replace {
			return asJSON(t, as[i].Blocks)
		}
	}
	t.Fatalf("no card rewrite in %+v", as)
	return ""
}

func TestSlowActionSurvivesSlack(t *testing.T) {
	r := newApproveRig(&slowExec{takes: 200 * time.Millisecond})
	id := r.register("web")
	ts := httptest.NewServer(r.srv.Handler())
	defer ts.Close()

	body, stamp, sig := clickBody(t, "U1", slackcard.ApproveActionID, id, card(id))
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/slack/interactions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	// Slack gives up long before the action ends.
	resp, err := (&http.Client{Timeout: 50 * time.Millisecond}).Do(req)
	if err != nil {
		t.Fatalf("not answered at once: %v", err)
	}
	_ = resp.Body.Close()
	r.drain()
	if r.exec.runs() != 1 {
		t.Fatalf("runs = %d, want 1", r.exec.runs())
	}
	got := lastCard(t, r.spy)
	for _, want := range []string{"the finding", "approved by", "U1", "suspend Kustomization apps/web"} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, slackcard.ApproveActionID) {
		t.Errorf("buttons left: %s", got)
	}
}

func TestHTTPApprovalOutlivesItsCaller(t *testing.T) {
	r := newApproveRig(&slowExec{takes: 200 * time.Millisecond})
	id := r.register("web")
	ts := httptest.NewServer(r.srv.Handler())
	defer ts.Close()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/actions/"+id+"/approve", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Approval-Token", "secret")
	if resp, err := (&http.Client{Timeout: 50 * time.Millisecond}).Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected the client to hang up first")
	}
	r.drain()
	if r.exec.runs() != 1 {
		t.Fatalf("runs = %d, want 1", r.exec.runs())
	}
}

func TestShutdownWaitsForAction(t *testing.T) {
	r := newApproveRig(&slowExec{takes: 200 * time.Millisecond})
	id := r.register("web")
	r.click(t, "U1", slackcard.ApproveActionID, id, card(id))
	if r.exec.runs() != 0 {
		t.Fatal("the handler waited for the action")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	r.srv.Drain(ctx)
	if r.exec.runs() != 1 || ctx.Err() != nil {
		t.Fatalf("runs = %d, drain ctx = %v", r.exec.runs(), ctx.Err())
	}
}

func TestRefusedClickIsPrivate(t *testing.T) {
	for _, actionID := range []string{slackcard.ApproveActionID, slackcard.RejectActionID} {
		r := newApproveRig(&slowExec{})
		id := r.register("web")
		r.click(t, "U2", actionID, id, card(id))
		r.drain()
		as := r.spy.answers()
		if len(as) != 1 || as[0].Replace || as[0].ResponseType != "ephemeral" || as[0].Blocks != nil {
			t.Fatalf("%s: answers = %+v, want one private note", actionID, as)
		}
		if r.exec.runs() != 0 || !r.ap.IsPending(id) {
			t.Fatalf("%s: the refused click changed something", actionID)
		}
		if len(r.aud.got) != 1 || r.aud.got[0].Decision != audit.DecisionDenied || !strings.HasSuffix(r.aud.got[0].Actor, ":slack:U2") {
			t.Fatalf("%s: records = %+v", actionID, r.aud.got)
		}
	}
}

func TestOneOfTwoActions(t *testing.T) {
	r := newApproveRig(&slowExec{})
	web, db := r.register("web"), r.register("db")
	r.click(t, "U1", slackcard.ApproveActionID, web, card(web, db))
	r.drain()
	got := lastCard(t, r.spy)
	if strings.Contains(got, web) || !strings.Contains(got, `"value":"`+db+`"`) || !strings.Contains(got, "apps/web") {
		t.Fatalf("card = %s", got)
	}
	// The second click still carries the card as it was before the first.
	r.click(t, "U1", slackcard.RejectActionID, db, card(web, db))
	r.drain()
	got = lastCard(t, r.spy)
	if strings.Contains(got, slackcard.ApproveActionID) || !strings.Contains(got, "approved by") || !strings.Contains(got, "rejected by") {
		t.Fatalf("one decision undid the other: %s", got)
	}
}

func TestSilenceKeepsDecidedActions(t *testing.T) {
	r := newApproveRig(&slowExec{})
	r.srv.silence = &recordSilence{}
	id := r.register("web")
	blocks := append(card(id), map[string]any{"type": "actions", "block_id": "sil:k", "elements": []any{
		map[string]any{"type": "static_select", "action_id": slackcard.SilenceActionID},
		map[string]any{"type": "button", "action_id": slackcard.FeedbackUpActionID},
	}})
	r.click(t, "U1", slackcard.ApproveActionID, id, blocks)
	r.drain()
	postSignedInteraction(t, r.srv, approveSecret, asJSON(t, map[string]any{
		"response_url": "https://hooks.slack.com/actions/x",
		"user":         map[string]any{"id": "U9"},
		"channel":      map[string]any{"id": "C1"},
		"message":      map[string]any{"ts": "1.2", "blocks": blocks},
		"actions": []any{map[string]any{"action_id": slackcard.SilenceActionID, "block_id": "sil:k",
			"selected_option": map[string]any{"value": "4h"}}},
	}))
	got := lastCard(t, r.spy)
	if strings.Contains(got, slackcard.ApproveActionID) || strings.Contains(got, slackcard.SilenceActionID) {
		t.Fatalf("a control came back: %s", got)
	}
}

func TestFailedActionCanBeRetried(t *testing.T) {
	r := newApproveRig(&slowExec{fail: 1, err: errors.New("apply <!channel> `x`\ntoken ghp_0123456789abcdefghijklmnopqrstuvwxyzAB refused")})
	id := r.register("web")
	r.click(t, "U1", slackcard.ApproveActionID, id, card(id))
	r.drain()
	as := r.spy.answers()
	if len(as) != 1 || as[0].Replace || as[0].ResponseType != "in_channel" {
		t.Fatalf("answers = %+v, want one channel message and an untouched card", as)
	}
	// One line for the failure, one for the retry: the reason adds none.
	if n := strings.Count(as[0].Text, "\n"); n != 1 {
		t.Errorf("the reason broke the line: %q", as[0].Text)
	}
	for _, bad := range []string{"<!channel>", "ghp_0123"} {
		if strings.Contains(as[0].Text, bad) {
			t.Errorf("reason carries %q: %q", bad, as[0].Text)
		}
	}
	for _, want := range []string{"&lt;!channel&gt;", "suspend Kustomization apps/web", "approve it again"} {
		if !strings.Contains(as[0].Text, want) {
			t.Errorf("reason lacks %q: %q", want, as[0].Text)
		}
	}
	r.click(t, "U1", slackcard.ApproveActionID, id, card(id))
	r.drain()
	if r.exec.runs() != 2 || !strings.Contains(lastCard(t, r.spy), "approved by") {
		t.Fatalf("retry: runs = %d", r.exec.runs())
	}
}

func TestDoubleClickRunsOnce(t *testing.T) {
	r := newApproveRig(&slowExec{takes: 100 * time.Millisecond})
	id := r.register("web")
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.click(t, "U1", slackcard.ApproveActionID, id, card(id))
		}()
	}
	wg.Wait()
	r.drain()
	if r.exec.runs() != 1 {
		t.Fatalf("runs = %d, want 1", r.exec.runs())
	}
	private := 0
	for _, a := range r.spy.answers() {
		if a.ResponseType == "ephemeral" {
			private++
		}
	}
	if private != 1 {
		t.Fatalf("answers = %+v, want one private note to the second click", r.spy.answers())
	}
}

func TestRejectionRecorded(t *testing.T) {
	r := newApproveRig(&slowExec{})
	id := r.register("web")
	r.click(t, "U1", slackcard.RejectActionID, id, card(id))
	if len(r.aud.got) != 1 || r.aud.got[0].Decision != audit.DecisionRejected || r.aud.got[0].Actor != "reject:slack:U1" {
		t.Fatalf("records = %+v", r.aud.got)
	}
	if got := lastCard(t, r.spy); !strings.Contains(got, "rejected by") || !strings.Contains(got, "the finding") {
		t.Fatalf("card = %s", got)
	}
	id = r.register("web")
	req := httptest.NewRequest(http.MethodPost, "/actions/"+id+"/reject", nil)
	req.Header.Set("X-Approval-Token", "secret")
	rr := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(rr, req)
	if rr.Body.String() != "rejected\n" || r.aud.got[1].Actor != "reject:http" {
		t.Fatalf("http reject = %q, records = %+v", rr.Body.String(), r.aud.got)
	}
}
