// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func waitForIncidentDone(t *testing.T, svc *Service, id string) *IncidentRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, ok := svc.GetIncident(id)
		if ok && rec.Status != "investigating" {
			return rec
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("incident %s did not complete within deadline", id)
	return nil
}

func TestEndToEndWorkflow_SlackPRApprovalAndInstantRecall(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(Options{WorkDir: dir, ForceOffline: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Trigger a GitOps change-aware incident.
	rec, err := svc.TriggerInvestigation(context.Background(), TriggerRequest{
		ScenarioID:   "gitops-bad-image-tag",
		ForceOffline: true,
	})
	if err != nil {
		t.Fatalf("TriggerInvestigation: %v", err)
	}
	done := waitForIncidentDone(t, svc, rec.ID)
	if done.Status != "completed" {
		t.Fatalf("expected completed, got %s (err=%s)", done.Status, done.APIError)
	}
	if done.Recalled {
		t.Fatal("first run should not be recalled")
	}
	if len(done.Steps) < 4 {
		t.Fatalf("expected >=4 tool steps, got %d", len(done.Steps))
	}
	if done.SlackCard == nil || done.SlackCard.Payload["blocks"] == nil {
		t.Fatal("expected Slack Block Kit card payload")
	}
	if done.PullRequest == nil || !done.PullRequest.ThreatCheckPassed {
		t.Fatalf("expected clean drafted OKF PR, got %+v", done.PullRequest)
	}
	if len(done.Actions) == 0 || done.Actions[0].Status != "pending" {
		t.Fatalf("expected pending approval action, got %+v", done.Actions)
	}

	// 2. Dry-run preview must not execute the action.
	actID := done.Actions[0].ID
	dry, err := svc.DryRunAction(actID, "alice")
	if err != nil {
		t.Fatalf("DryRunAction: %v", err)
	}
	if dry.Status != "pending" || dry.DryRunPreview == "" {
		t.Fatalf("unexpected dry-run result: %+v", dry)
	}

	// 3. Human diagnosis review (confirm) + approve action.
	rev, err := svc.ReviewDiagnosis(done.ID, DiagnosisReview{
		Status:   DiagnosisConfirmed,
		Reviewer: "alice",
		Notes:    "Verified against Flux diff",
	})
	if err != nil || rev.DiagnosisReview.Status != DiagnosisConfirmed {
		t.Fatalf("ReviewDiagnosis failed: %v, %+v", err, rev)
	}

	approved, err := svc.ApproveAction(context.Background(), actID, "alice")
	if err != nil {
		t.Fatalf("ApproveAction: %v", err)
	}
	if approved.Actions[0].Status != "executed" {
		t.Fatalf("expected executed action status, got %s", approved.Actions[0].Status)
	}

	// 4. Slack thread capture (@runlore) + feedback + silence rewrite.
	afterReply, err := svc.HandleSlackSimulate(context.Background(), SlackInteractRequest{
		IncidentID: done.ID,
		Action:     "thread_reply",
		User:       "alice",
		Text:       "@runlore Also check imagePullSecrets when tag is fixed.",
	})
	if err != nil {
		t.Fatalf("Slack thread_reply: %v", err)
	}
	if len(afterReply.PullRequest.Comments) == 0 {
		t.Fatal("expected Slack @runlore note captured onto PR comments")
	}
	afterSilence, err := svc.HandleSlackSimulate(context.Background(), SlackInteractRequest{
		IncidentID: done.ID,
		Action:     "silence",
		User:       "alice",
		Window:     "1h",
	})
	if err != nil {
		t.Fatalf("Slack silence: %v", err)
	}
	if afterSilence.SlackCard.SilencedUntil == "" {
		t.Fatal("expected SilencedUntil to be recorded")
	}

	// 5. Merge KB PR -> Instant Recall on second occurrence!
	merged, err := svc.MergePR(context.Background(), done.PullRequest.Number, "alice")
	if err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if merged.PullRequest.State != "merged" {
		t.Fatalf("expected merged PR state, got %s", merged.PullRequest.State)
	}
	if svc.State().CatalogEntries == 0 {
		t.Fatal("expected catalog entries > 0 after PR merge")
	}

	// Clear silence via 👎 feedback so recurrence proceeds and triggers Instant Recall.
	_, err = svc.HandleSlackSimulate(context.Background(), SlackInteractRequest{
		IncidentID: done.ID,
		Action:     "feedback_up",
		User:       "bob",
	})
	if err != nil {
		t.Fatalf("feedback_up: %v", err)
	}

	// Trigger fresh service over same KB dir (no silence) to verify Instant Recall fires!
	rec2, err := svc.TriggerInvestigation(context.Background(), TriggerRequest{
		ScenarioID:   "gitops-bad-image-tag",
		ForceOffline: true,
	})
	if err != nil {
		t.Fatalf("second trigger: %v", err)
	}
	done2 := waitForIncidentDone(t, svc, rec2.ID)
	if !done2.Recalled {
		t.Fatalf("expected Instant Recall on merged KB entry, got recalled=false (decision=%+v)", done2.RecallDecision)
	}
}

func TestMissingDataAnd429ResilienceAndBlockAction(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(Options{WorkDir: dir, ForceOffline: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Missing telemetry scenario: logs backend returns 503 -> must populate DataGaps.
	rec, err := svc.TriggerInvestigation(context.Background(), TriggerRequest{
		ScenarioID:   "missing-telemetry-logs-down",
		ForceOffline: true,
	})
	if err != nil {
		t.Fatalf("trigger missing telemetry: %v", err)
	}
	done := waitForIncidentDone(t, svc, rec.ID)
	if len(done.DataGaps) == 0 {
		t.Fatal("expected data_gaps to record VictoriaLogs 503 outage")
	}

	// Block proposed action instead of approving it.
	if len(done.Actions) == 0 {
		t.Fatal("expected proposed action")
	}
	blocked, err := svc.RejectAction(done.Actions[0].ID, "bob", "Change freeze active")
	if err != nil {
		t.Fatalf("RejectAction: %v", err)
	}
	if blocked.Actions[0].Status != "blocked" {
		t.Fatalf("expected blocked status, got %s", blocked.Actions[0].Status)
	}

	// 429 retry scenario.
	rec429, err := svc.TriggerInvestigation(context.Background(), TriggerRequest{
		ScenarioID:   "gemini-429-rate-limit-recovery",
		ForceOffline: true,
		Simulate429:  true,
	})
	if err != nil {
		t.Fatalf("trigger 429: %v", err)
	}
	done429 := waitForIncidentDone(t, svc, rec429.ID)
	if done429.Retries < 2 {
		t.Fatalf("expected retries >= 2 recorded, got %d", done429.Retries)
	}
}

func TestHTTPHandlerAndBaselineComparison(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(Options{WorkDir: dir, ForceOffline: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h := NewHandler(svc)

	req := httptest.NewRequest(http.MethodPost, "/api/eval/compare", bytes.NewReader([]byte(`{}`)))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/eval/compare status=%d body=%s", rr.Code, rr.Body.String())
	}

	var report EvalCompareReport
	if err := json.Unmarshal(rr.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.TotalScenarios != 12 {
		t.Fatalf("expected 12 documented scenarios, got %d", report.TotalScenarios)
	}
	if report.RunLoreAccuracy <= report.BaselineAccuracy {
		t.Fatalf("expected RunLore accuracy (%.2f) > baseline (%.2f)", report.RunLoreAccuracy, report.BaselineAccuracy)
	}
}

func TestConnectorsAndClickableMCP(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(Options{WorkDir: dir, ForceOffline: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h := NewHandler(svc)

	// 1. Built-in connectors & runlore-local MCP tools
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/connectors", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/connectors status=%d", rr.Code)
	}
	var connResp struct {
		Connectors []ConnectorView `json:"connectors"`
		MCPServers []MCPServerView `json:"mcp_servers"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &connResp); err != nil {
		t.Fatalf("decode connectors: %v", err)
	}
	if len(connResp.Connectors) < 4 || len(connResp.MCPServers) == 0 {
		t.Fatalf("unexpected connectors/mcpServers: %+v", connResp)
	}
	if len(connResp.MCPServers[0].Tools) < 4 {
		t.Fatalf("expected >=4 builtin MCP tools, got %d", len(connResp.MCPServers[0].Tools))
	}

	// 2. Clickable local MCP tool call (gitops_what_changed)
	callBody := `{"server_id":"runlore-local","tool":"gitops_what_changed","args":{"namespace":"boutique"}}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, httptest.NewRequest(http.MethodPost, "/api/mcp/call", bytes.NewReader([]byte(callBody))))
	if rr2.Code != http.StatusOK {
		t.Fatalf("POST /api/mcp/call status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	var callRes MCPCallResult
	if err := json.Unmarshal(rr2.Body.Bytes(), &callRes); err != nil {
		t.Fatalf("decode call result: %v", err)
	}
	if callRes.Error != "" || callRes.Output == "" {
		t.Fatalf("unexpected MCP tool result: %+v", callRes)
	}

	// 3. Connect an external Streamable-HTTP MCP server (loopback test against /mcp)
	mcpSrv := httptest.NewServer(svc.MCPHandler())
	defer mcpSrv.Close()

	connReq := `{"name":"remote-kb","url":"` + mcpSrv.URL + `"}`
	rr3 := httptest.NewRecorder()
	h.ServeHTTP(rr3, httptest.NewRequest(http.MethodPost, "/api/mcp/connect", bytes.NewReader([]byte(connReq))))
	if rr3.Code != http.StatusOK {
		t.Fatalf("POST /api/mcp/connect status=%d body=%s", rr3.Code, rr3.Body.String())
	}
	var extSrv MCPServerView
	if err := json.Unmarshal(rr3.Body.Bytes(), &extSrv); err != nil {
		t.Fatalf("decode connected server: %v", err)
	}
	if len(extSrv.Tools) < 4 {
		t.Fatalf("expected discovered remote tools >=4, got %d", len(extSrv.Tools))
	}

	// 4. Toggle external tool & invoke it via Streamable HTTP MCP client
	toggleBody := `{"server_id":"` + extSrv.ID + `","tool":"kb_search","enabled":false}`
	rr4 := httptest.NewRecorder()
	h.ServeHTTP(rr4, httptest.NewRequest(http.MethodPost, "/api/mcp/toggle", bytes.NewReader([]byte(toggleBody))))
	if rr4.Code != http.StatusOK {
		t.Fatalf("POST /api/mcp/toggle status=%d body=%s", rr4.Code, rr4.Body.String())
	}
	remCall := `{"server_id":"` + extSrv.ID + `","tool":"gitops_what_changed","args":{"namespace":"demo"}}`
	rr5 := httptest.NewRecorder()
	h.ServeHTTP(rr5, httptest.NewRequest(http.MethodPost, "/api/mcp/call", bytes.NewReader([]byte(remCall))))
	if rr5.Code != http.StatusOK {
		t.Fatalf("POST /api/mcp/call remote status=%d body=%s", rr5.Code, rr5.Body.String())
	}
	var remRes MCPCallResult
	if err := json.Unmarshal(rr5.Body.Bytes(), &remRes); err != nil || remRes.Error != "" || remRes.Output == "" {
		t.Fatalf("remote MCP call failed: err=%v res=%+v", err, remRes)
	}
}

func TestComposioEndpointsAndConnectorState(t *testing.T) {
	t.Setenv("COMPOSIO_API_KEY", "")
	dir := t.TempDir()
	svc, err := NewService(Options{WorkDir: dir, ForceOffline: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h := NewHandler(svc)

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/composio/status", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/composio/status=%d", rr.Code)
	}
	var st ComposioStatus
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode composio status: %v", err)
	}
	if st.Configured || st.Mode != "sandbox_oauth" || len(st.Toolkits) == 0 {
		t.Fatalf("unexpected composio status: %+v", st)
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, httptest.NewRequest(http.MethodPost, "/api/composio/connect", bytes.NewReader([]byte(`{"connector_id":"pagerduty","toolkit":"pagerduty"}`))))
	if rr2.Code != http.StatusOK {
		t.Fatalf("POST /api/composio/connect=%d body=%s", rr2.Code, rr2.Body.String())
	}
	var cr ComposioConnectResult
	if err := json.Unmarshal(rr2.Body.Bytes(), &cr); err != nil {
		t.Fatalf("decode composio connect: %v", err)
	}
	if cr.Connection.Status != "connected" || cr.Connection.AccountLabel != "composio:pagerduty" {
		t.Fatalf("unexpected composio connect result: %+v", cr)
	}
}
