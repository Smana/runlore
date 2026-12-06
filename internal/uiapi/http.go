// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Handler serves the JSON and SSE endpoints for the RunLore UI under /api/.
type Handler struct {
	svc *Service
	mux *http.ServeMux
}

// NewHandler constructs an HTTP handler for svc.
func NewHandler(svc *Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/state", h.handleState)
	h.mux.HandleFunc("GET /api/events", h.handleEvents)
	h.mux.HandleFunc("GET /api/incidents", h.handleListIncidents)
	h.mux.HandleFunc("POST /api/incidents/trigger", h.handleTriggerIncident)
	h.mux.HandleFunc("GET /api/incidents/{id}", h.handleGetIncident)
	h.mux.HandleFunc("POST /api/incidents/{id}/diagnosis", h.handleReviewDiagnosis)
	h.mux.HandleFunc("POST /api/actions/{id}/dry-run", h.handleDryRunAction)
	h.mux.HandleFunc("POST /api/actions/{id}/approve", h.handleApproveAction)
	h.mux.HandleFunc("POST /api/actions/{id}/reject", h.handleRejectAction)
	h.mux.HandleFunc("POST /api/slack/interact", h.handleSlackInteract)
	h.mux.HandleFunc("POST /api/prs/{number}/merge", h.handleMergePR)
	h.mux.HandleFunc("POST /api/prs/{number}/close", h.handleClosePR)
	h.mux.HandleFunc("GET /api/catalog", h.handleCatalog)
	h.mux.HandleFunc("GET /api/connectors", h.handleConnectors)
	h.mux.HandleFunc("POST /api/connectors/connect", h.handleConnectorConnect)
	h.mux.HandleFunc("GET /api/composio/status", h.handleComposioStatus)
	h.mux.HandleFunc("POST /api/composio/configure", h.handleComposioConfigure)
	h.mux.HandleFunc("POST /api/composio/connect", h.handleComposioConnect)
	h.mux.HandleFunc("POST /api/mcp/connect", h.handleMCPConnect)
	h.mux.HandleFunc("POST /api/mcp/disconnect", h.handleMCPDisconnect)
	h.mux.HandleFunc("POST /api/mcp/toggle", h.handleMCPToggle)
	h.mux.HandleFunc("POST /api/mcp/call", h.handleMCPCall)
	h.mux.HandleFunc("POST /api/eval/compare", h.handleRunEval)
	h.mux.HandleFunc("GET /api/eval/report", h.handleGetEval)
	return h
}

// ServeHTTP dispatches /api/* requests and sets conservative security/CORS headers for local dev.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Approval-Token")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (h *Handler) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.svc.State())
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := h.svc.Subscribe()
	defer h.svc.Unsubscribe(ch)

	_, _ = fmt.Fprintf(w, "event: connected\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(b))
			flusher.Flush()
		}
	}
}

func (h *Handler) handleListIncidents(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"incidents": h.svc.ListIncidents()})
}

func (h *Handler) handleGetIncident(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := h.svc.GetIncident(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "incident not found"})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleTriggerIncident(w http.ResponseWriter, r *http.Request) {
	var req TriggerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rec, err := h.svc.TriggerInvestigation(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusAccepted, rec)
}

func (h *Handler) handleReviewDiagnosis(w http.ResponseWriter, r *http.Request) {
	var rev DiagnosisReview
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&rev); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rec, err := h.svc.ReviewDiagnosis(r.PathValue("id"), rev)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleDryRunAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Actor string `json:"actor"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	av, err := h.svc.DryRunAction(r.PathValue("id"), body.Actor)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, av)
}

func (h *Handler) handleApproveAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Actor string `json:"actor"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	rec, err := h.svc.ApproveAction(r.Context(), r.PathValue("id"), body.Actor)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleRejectAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Actor  string `json:"actor"`
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	rec, err := h.svc.RejectAction(r.PathValue("id"), body.Actor, body.Reason)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleSlackInteract(w http.ResponseWriter, r *http.Request) {
	var req SlackInteractRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rec, err := h.svc.HandleSlackSimulate(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleMergePR(w http.ResponseWriter, r *http.Request) {
	num, err := strconv.Atoi(strings.TrimSpace(r.PathValue("number")))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid PR number: %w", err))
		return
	}
	var body struct {
		Reviewer string `json:"reviewer"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	rec, err := h.svc.MergePR(r.Context(), num, body.Reviewer)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleClosePR(w http.ResponseWriter, r *http.Request) {
	num, err := strconv.Atoi(strings.TrimSpace(r.PathValue("number")))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid PR number: %w", err))
		return
	}
	var body struct {
		Reviewer string `json:"reviewer"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
	rec, err := h.svc.ClosePR(num, body.Reviewer)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleCatalog(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"entries": h.svc.ListCatalog()})
}

func (h *Handler) handleRunEval(w http.ResponseWriter, r *http.Request) {
	rep, err := h.svc.RunComparison(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (h *Handler) handleGetEval(w http.ResponseWriter, _ *http.Request) {
	rep := h.svc.LastEvalReport()
	if rep == nil {
		writeJSON(w, http.StatusOK, map[string]any{"report": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"report": rep})
}

func (h *Handler) handleConnectors(w http.ResponseWriter, _ *http.Request) {
	conns, servers := h.svc.ListConnectors()
	writeJSON(w, http.StatusOK, map[string]any{
		"connectors":  conns,
		"mcp_servers": servers,
	})
}

func (h *Handler) handleConnectorConnect(w http.ResponseWriter, r *http.Request) {
	var body ConnectorConnectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	conn, err := h.svc.SetConnectorState(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, conn)
}

func (h *Handler) handleComposioStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.svc.GetComposioStatus())
}

func (h *Handler) handleComposioConfigure(w http.ResponseWriter, r *http.Request) {
	var body ComposioConfigureRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, h.svc.ConfigureComposio(body))
}

func (h *Handler) handleComposioConnect(w http.ResponseWriter, r *http.Request) {
	var body ComposioConnectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	res, err := h.svc.ConnectViaComposio(r.Context(), body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleMCPConnect(w http.ResponseWriter, r *http.Request) {
	var req MCPConnectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	srv, err := h.svc.ConnectMCPServer(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, srv)
}

func (h *Handler) handleMCPDisconnect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ServerID string `json:"server_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.DisconnectMCPServer(body.ServerID); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleMCPToggle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ServerID string `json:"server_id"`
		Tool     string `json:"tool"`
		Enabled  bool   `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	srv, err := h.svc.ToggleMCPTool(body.ServerID, body.Tool, body.Enabled)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, srv)
}

func (h *Handler) handleMCPCall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ServerID string          `json:"server_id"`
		Tool     string          `json:"tool"`
		Args     json.RawMessage `json:"args"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	res, err := h.svc.CallMCPTool(r.Context(), body.ServerID, body.Tool, body.Args)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
