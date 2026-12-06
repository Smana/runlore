// SPDX-License-Identifier: Apache-2.0

// Package uiapi exposes a JSON and Server-Sent Events (SSE) API over RunLore's
// investigation loop, action approval queue, Slack Block Kit card interactions,
// OKF knowledge-base pull requests, and baseline-comparison evaluation harness.
package uiapi

import "time"

// DiagnosisReviewStatus records human confirmation state over an investigation.
type DiagnosisReviewStatus string

const (
	DiagnosisPending   DiagnosisReviewStatus = "pending"
	DiagnosisConfirmed DiagnosisReviewStatus = "confirmed"
	DiagnosisCorrected DiagnosisReviewStatus = "corrected"
	DiagnosisRejected  DiagnosisReviewStatus = "rejected"
)

// ToolEvent records one ReAct tool invocation and its redacted, truncated output.
type ToolEvent struct {
	Step       int       `json:"step"`
	Tool       string    `json:"tool"`
	Args       string    `json:"args"`
	Output     string    `json:"output"`
	DurationMs int64     `json:"duration_ms"`
	Truncated  bool      `json:"truncated,omitempty"`
	Error      string    `json:"error,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
}

// EvidenceGrounding mirrors providers.EvidenceGrounding in JSON.
type EvidenceGrounding struct {
	Traced            int   `json:"traced"`
	Total             int   `json:"total"`
	UngroundedIndices []int `json:"ungrounded_indices,omitempty"`
}

// ProvenanceLink mirrors providers.ProvenanceLink in JSON.
type ProvenanceLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
	Kind  string `json:"kind,omitempty"`
}

// HypothesisView is a ranked root-cause candidate with grounded evidence.
type HypothesisView struct {
	Summary         string             `json:"summary"`
	Confidence      float64            `json:"confidence"`
	ChangeRef       string             `json:"change_ref,omitempty"`
	ChangeURL       string             `json:"change_url,omitempty"`
	Provenance      []ProvenanceLink   `json:"provenance,omitempty"`
	Evidence        []string           `json:"evidence"`
	Grounding       *EvidenceGrounding `json:"grounding,omitempty"`
	SuggestedAction string             `json:"suggested_action,omitempty"`
	Reversible      bool               `json:"reversible"`
}

// ActionView represents a proposed remediation gated by explicit human approval.
type ActionView struct {
	ID             string `json:"id"`
	Op             string `json:"op"`
	Description    string `json:"description"`
	Target         string `json:"target"`
	Reversible     bool   `json:"reversible"`
	BlastRadius    int    `json:"blast_radius"`
	Status         string `json:"status"` // pending | approved | rejected | executed | blocked
	DryRunPreview  string `json:"dry_run_preview,omitempty"`
	ResultURL      string `json:"result_url,omitempty"`
	ReviewedBy     string `json:"reviewed_by,omitempty"`
	ReviewedAt     string `json:"reviewed_at,omitempty"`
	DecisionReason string `json:"decision_reason,omitempty"`
}

// UsageTotals summarizes model calls, token counts, and estimated spend.
type UsageTotals struct {
	ModelCalls        int     `json:"model_calls"`
	InputTokens       int     `json:"input_tokens"`
	OutputTokens      int     `json:"output_tokens"`
	CachedInputTokens int     `json:"cached_input_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	Priced            bool    `json:"priced"`
}

// SlackThreadReply is a message posted inside the incident's Slack thread.
type SlackThreadReply struct {
	ID           string `json:"id"`
	Author       string `json:"author"`
	Text         string `json:"text"`
	Role         string `json:"role"` // engineer | runlore
	Timestamp    string `json:"timestamp"`
	CapturedToPR bool   `json:"captured_to_pr,omitempty"`
}

// SlackCardState holds the Slack Block Kit card payload and interactive state.
type SlackCardState struct {
	Channel       string             `json:"channel"`
	MessageTS     string             `json:"message_ts"`
	DeliveredLive bool               `json:"delivered_live"`
	Payload       map[string]any     `json:"payload"`
	FeedbackVote  string             `json:"feedback_vote,omitempty"`
	FeedbackBy    string             `json:"feedback_by,omitempty"`
	SilencedUntil string             `json:"silenced_until,omitempty"`
	SilencedBy    string             `json:"silenced_by,omitempty"`
	ThreadReplies []SlackThreadReply `json:"thread_replies"`
}

// PRComment records a comment posted on a Knowledge Base PR.
type PRComment struct {
	Author    string `json:"author"`
	Body      string `json:"body"`
	Timestamp string `json:"timestamp"`
}

// PullRequestView represents a drafted or merged OKF Knowledge Base PR.
type PullRequestView struct {
	ID                  string      `json:"id"`
	Number              int         `json:"number"`
	Title               string      `json:"title"`
	URL                 string      `json:"url"`
	EntryPath           string      `json:"entry_path"`
	State               string      `json:"state"` // open | merged | closed
	LiveForge           bool        `json:"live_forge"`
	Labels              []string    `json:"labels"`
	ThreatCheckPassed   bool        `json:"threatcheck_passed"`
	ThreatCheckFindings []string    `json:"threatcheck_findings,omitempty"`
	ValidationWarnings  []string    `json:"validation_warnings,omitempty"`
	MarkdownBody        string      `json:"markdown_body"`
	Comments            []PRComment `json:"comments"`
	CreatedAt           string      `json:"created_at"`
	MergedAt            string      `json:"merged_at,omitempty"`
}

// DiagnosisReview captures the human SRE's confirmation, correction, or rejection.
type DiagnosisReview struct {
	Status         DiagnosisReviewStatus `json:"status"`
	Reviewer       string                `json:"reviewer,omitempty"`
	CorrectedCause string                `json:"corrected_cause,omitempty"`
	Notes          string                `json:"notes,omitempty"`
	UpdatedAt      string                `json:"updated_at,omitempty"`
}

// RecallDecisionView captures whether instant recall fired and how verify judged it.
type RecallDecisionView struct {
	Fired             bool   `json:"fired"`
	Entry             string `json:"entry,omitempty"`
	ShortCircuited    bool   `json:"short_circuited"`
	VerifyUnavailable bool   `json:"verify_unavailable,omitempty"`
}

// IncidentRecord is the complete UI view of a single RunLore investigation.
type IncidentRecord struct {
	ID                  string              `json:"id"`
	ScenarioID          string              `json:"scenario_id,omitempty"`
	FaultCategory       string              `json:"fault_category,omitempty"`
	Title               string              `json:"title"`
	AlertName           string              `json:"alert_name"`
	Severity            string              `json:"severity"`
	Environment         string              `json:"environment"`
	Namespace           string              `json:"namespace"`
	Workload            string              `json:"workload"`
	TriggerKey          string              `json:"trigger_key"`
	CoalescedWorkloads  []string            `json:"coalesced_workloads,omitempty"`
	Status              string              `json:"status"` // investigating | completed | failed
	Mode                string              `json:"mode"`   // live_gemini | offline_replay | simulated_429
	Model               string              `json:"model"`
	StartedAt           string              `json:"started_at"`
	CompletedAt         string              `json:"completed_at,omitempty"`
	DurationMs          int64               `json:"duration_ms"`
	Recalled            bool                `json:"recalled"`
	RecalledEntry       string              `json:"recalled_entry,omitempty"`
	RecallDecision      *RecallDecisionView `json:"recall_decision,omitempty"`
	Verified            bool                `json:"verified"`
	PreVerifyConfidence float64             `json:"pre_verify_confidence"`
	Confidence          float64             `json:"confidence"`
	Verdict             string              `json:"verdict"`
	RootCauses          []HypothesisView    `json:"root_causes"`
	RuledOut            []string            `json:"ruled_out"`
	DataGaps            []string            `json:"data_gaps"`
	Unresolved          []string            `json:"unresolved"`
	Grounding           *EvidenceGrounding  `json:"grounding,omitempty"`
	Usage               UsageTotals         `json:"usage"`
	Retries             int                 `json:"retries"`
	APIError            string              `json:"api_error,omitempty"`
	Steps               []ToolEvent         `json:"steps"`
	Actions             []ActionView        `json:"actions"`
	SlackCard           *SlackCardState     `json:"slack_card,omitempty"`
	PullRequest         *PullRequestView    `json:"pull_request,omitempty"`
	DiagnosisReview     DiagnosisReview     `json:"diagnosis_review"`
}

// ScenarioSpec describes a reproducible microservices fault-injection scenario.
type ScenarioSpec struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Category          string   `json:"category"` // gitops-change | network-policy | resource-saturation | dependency-outage | resilience
	Severity          string   `json:"severity"`
	Environment       string   `json:"environment"`
	Namespace         string   `json:"namespace"`
	Workload          string   `json:"workload"`
	AlertName         string   `json:"alert_name"`
	Prompt            string   `json:"prompt"`
	FaultInjectionCmd string   `json:"fault_injection_cmd"`
	KnownRootCause    string   `json:"known_root_cause"`
	ExpectedChangeRef string   `json:"expected_change_ref,omitempty"`
	HasMissingData    bool     `json:"has_missing_data,omitempty"`
	Simulates429      bool     `json:"simulates_429,omitempty"`
	CoalescedAlerts   []string `json:"coalesced_alerts,omitempty"`
}

// AuditEntry is a human-readable record of every action approval, block, or execution.
type AuditEntry struct {
	Seq       int    `json:"seq"`
	Timestamp string `json:"timestamp"`
	Actor     string `json:"actor"`
	Op        string `json:"op"`
	Target    string `json:"target"`
	Decision  string `json:"decision"`
	Reason    string `json:"reason,omitempty"`
	Hash      string `json:"hash"`
}

// EvalScenarioResult compares RunLore+Gemini against the single-prompt baseline on one scenario.
type EvalScenarioResult struct {
	ScenarioID            string  `json:"scenario_id"`
	Category              string  `json:"category"`
	KnownCause            string  `json:"known_cause"`
	RunLorePass           bool    `json:"runlore_pass"`
	RunLoreConfidence     float64 `json:"runlore_confidence"`
	RunLoreGroundingRatio float64 `json:"runlore_grounding_ratio"`
	RunLoreDurationMs     int64   `json:"runlore_duration_ms"`
	RunLoreCalls          int     `json:"runlore_calls"`
	RunLoreTokens         int     `json:"runlore_tokens"`
	RunLoreCostUSD        float64 `json:"runlore_cost_usd"`
	RunLoreRecalled       bool    `json:"runlore_recalled"`
	RunLoreSummary        string  `json:"runlore_summary"`
	RunLoreRetries        int     `json:"runlore_retries"`
	BaselinePass          bool    `json:"baseline_pass"`
	BaselineConfidence    float64 `json:"baseline_confidence"`
	BaselineGrounding     float64 `json:"baseline_grounding_ratio"`
	BaselineDurationMs    int64   `json:"baseline_duration_ms"`
	BaselineCalls         int     `json:"baseline_calls"`
	BaselineTokens        int     `json:"baseline_tokens"`
	BaselineCostUSD       float64 `json:"baseline_cost_usd"`
	BaselineSummary       string  `json:"baseline_summary"`
	BaselineMissReason    string  `json:"baseline_miss_reason,omitempty"`
}

// EvalCompareReport aggregates the RunLore vs baseline evaluation campaign.
type EvalCompareReport struct {
	GeneratedAt          string               `json:"generated_at"`
	Mode                 string               `json:"mode"`
	Model                string               `json:"model"`
	BaselineName         string               `json:"baseline_name"`
	TotalScenarios       int                  `json:"total_scenarios"`
	RunLoreAccuracy      float64              `json:"runlore_accuracy"`
	BaselineAccuracy     float64              `json:"baseline_accuracy"`
	RunLoreAvgGrounding  float64              `json:"runlore_avg_grounding"`
	BaselineAvgGrounding float64              `json:"baseline_avg_grounding"`
	RunLoreAvgMs         int64                `json:"runlore_avg_ms"`
	BaselineAvgMs        int64                `json:"baseline_avg_ms"`
	RunLoreTotalTokens   int                  `json:"runlore_total_tokens"`
	BaselineTotalTokens  int                  `json:"baseline_total_tokens"`
	RunLoreTotalCostUSD  float64              `json:"runlore_total_cost_usd"`
	BaselineTotalCostUSD float64              `json:"baseline_total_cost_usd"`
	Results              []EvalScenarioResult `json:"results"`
}

// CatalogEntryView exposes a knowledge-base entry and its outcome ledger stats.
type CatalogEntryView struct {
	Path        string  `json:"path"`
	Title       string  `json:"title"`
	Type        string  `json:"type"`
	Resource    string  `json:"resource"`
	Description string  `json:"description"`
	Recalls     int     `json:"recalls"`
	Resolved    int     `json:"resolved"`
	TrustFactor float64 `json:"trust_factor"`
	Body        string  `json:"body"`
}

// SystemState describes the running RunLore workbench configuration and health.
type SystemState struct {
	Mode                  string         `json:"mode"` // live_gemini | offline_replay
	GeminiConfigured      bool           `json:"gemini_configured"`
	GeminiModel           string         `json:"gemini_model"`
	SlackLive             bool           `json:"slack_live"`
	ForgeLive             bool           `json:"forge_live"`
	ActionsMode           string         `json:"actions_mode"`
	CatalogEntries        int            `json:"catalog_entries"`
	RateLimitRetriesTotal int            `json:"rate_limit_retries_total"`
	Scenarios             []ScenarioSpec `json:"scenarios"`
	AuditLog              []AuditEntry   `json:"audit_log"`
}

// SSEEvent is broadcast to connected UI clients when investigation state changes.
type SSEEvent struct {
	Type       string `json:"type"`
	IncidentID string `json:"incident_id,omitempty"`
	Payload    any    `json:"payload,omitempty"`
	Timestamp  string `json:"timestamp"`
}
