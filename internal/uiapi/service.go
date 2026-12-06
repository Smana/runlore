// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/mcp"
	"github.com/Smana/runlore/internal/model/gemini"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/slackcard"
	"github.com/Smana/runlore/internal/thread"
)

const (
	defaultGeminiModel = "gemini-2.5-flash"
)

// Options configures the RunLore workbench UI API Service.
type Options struct {
	WorkDir        string
	CatalogDir     string
	GeminiModel    string
	GeminiKeyEnv   string
	Actions        *action.Approvals
	LiveNotifier   providers.Notifier
	LiveForge      providers.CurationForge
	ActionPolicy   *action.Policy
	Log            *slog.Logger
	ForceOffline   bool
	SilenceWindows []time.Duration
}

// Service coordinates RunLore investigations, approvals, Slack card mirroring,
// OKF KB PR curation, and baseline comparison evaluation for the UI.
type Service struct {
	workDir        string
	kbDir          string
	geminiModel    string
	geminiKeyEnv   string
	forceOffline   bool
	silenceWindows []time.Duration
	log            *slog.Logger

	catalog      *catalog.Catalog
	recallGate   *investigate.Recall
	ledger       *outcome.Ledger
	forge        *SimForge
	curator      *curator.Curator
	approvals    *action.Approvals
	actionPolicy *action.Policy
	liveNotifier providers.Notifier
	audit        *AuditTrail

	mu           sync.RWMutex
	incidents    map[string]*IncidentRecord
	order        []string
	actionToInc  map[string]string
	prToInc      map[int]string
	rawActions   map[string]providers.Action
	lastReport   *EvalCompareReport
	totalRetries int
	mcpServer    *mcp.Server
	mcpConns     map[string]*managedMCPServer
	connState    map[string]connectorOverride
	composioKey  string
	subscribers  map[chan SSEEvent]struct{}
	subMu        sync.Mutex
}

// NewService constructs a ready-to-serve workbench Service.
func NewService(opts Options) (*Service, error) {
	if opts.Log == nil {
		opts.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = filepath.Join(os.TempDir(), "runlore-workbench")
	}
	kbDir := opts.CatalogDir
	if kbDir == "" {
		kbDir = filepath.Join(workDir, "kb")
	}
	if err := os.MkdirAll(filepath.Join(kbDir, "incidents"), 0o750); err != nil {
		return nil, fmt.Errorf("create kb dir: %w", err)
	}
	ledgerPath := filepath.Join(workDir, "outcome.jsonl")
	ledger, err := outcome.NewWithMaxEvents(ledgerPath, outcome.DefaultMaxEvents)
	if err != nil {
		return nil, fmt.Errorf("open outcome ledger: %w", err)
	}
	ledger.SetMaxSilenceWindow(24 * time.Hour)

	cat, err := catalog.New(kbDir)
	if err != nil {
		cat = catalog.NewEmpty()
	}

	modelName := opts.GeminiModel
	if modelName == "" {
		if envM := os.Getenv("RUNLORE_GEMINI_MODEL"); envM != "" {
			modelName = envM
		} else {
			modelName = defaultGeminiModel
		}
	}
	keyEnv := opts.GeminiKeyEnv
	if keyEnv == "" {
		keyEnv = "GEMINI_API_KEY"
	}

	policy := opts.ActionPolicy
	if policy == nil {
		policy = action.New(config.ActionPolicy{
			Mode: config.ActionApprove,
			Allow: config.ActionAllow{
				ReversibleOnly: true,
				MaxBlastRadius: 5,
				Namespaces:     []string{"boutique", "apps", "demo", "tooling", "monitoring"},
			},
			RevertPR: config.RevertPRPolicy{
				Enabled:      true,
				AllowedRepos: []string{"online-boutique/gitops"},
			},
		})
	}
	approvals := opts.Actions
	if approvals == nil {
		approvals = action.NewApprovals(SimExecutor{}, policy, nil, opts.Log)
	}

	simForge := NewSimForge(kbDir, cat, opts.LiveForge)
	cur := &curator.Curator{
		Forge:         simForge,
		Catalog:       cat,
		DupScore:      5.0,
		MinConfidence: 0.65,
		SkipVerdicts:  map[providers.Verdict]bool{providers.VerdictNoAction: true},
		Confirmations: ledger,
		Log:           opts.Log,
	}

	silenceWins := opts.SilenceWindows
	if len(silenceWins) == 0 {
		silenceWins = []time.Duration{1 * time.Hour, 4 * time.Hour, 24 * time.Hour}
	}

	svc := &Service{
		workDir:        workDir,
		kbDir:          kbDir,
		geminiModel:    modelName,
		geminiKeyEnv:   keyEnv,
		forceOffline:   opts.ForceOffline,
		silenceWindows: silenceWins,
		log:            opts.Log,
		catalog:        cat,
		ledger:         ledger,
		forge:          simForge,
		curator:        cur,
		approvals:      approvals,
		actionPolicy:   policy,
		liveNotifier:   opts.LiveNotifier,
		audit:          NewAuditTrail(),
		incidents:      make(map[string]*IncidentRecord),
		actionToInc:    make(map[string]string),
		prToInc:        make(map[int]string),
		rawActions:     make(map[string]providers.Action),
		mcpConns:       make(map[string]*managedMCPServer),
		connState:      make(map[string]connectorOverride),
		subscribers:    make(map[chan SSEEvent]struct{}),
	}
	svc.initBuiltinMCP()
	svc.recallGate = &investigate.Recall{
		Catalog:              cat,
		MinScore:             0.001,
		SoloFloor:            0.001,
		MarginGap:            0.05,
		RequireWorkloadMatch: true,
		OutcomePrior:         2.0,
		OutcomeFloor:         0.5,
		Outcome:              ledger,
		Log:                  opts.Log,
	}
	return svc, nil
}

func (s *Service) geminiAPIKey() string {
	if s.forceOffline {
		return ""
	}
	return strings.TrimSpace(os.Getenv(s.geminiKeyEnv))
}

func (s *Service) newLiveGeminiClient() *gemini.Client {
	return gemini.New("", s.geminiModel, s.geminiAPIKey(), 4096, "")
}

func (s *Service) buildScenarioModel(f scenarioFixture, liveMode, simulate429 bool) (providers.ModelProvider, *retryingModel) {
	var base providers.ModelProvider
	if liveMode {
		base = s.newLiveGeminiClient()
	} else {
		base = &fallbackScriptedModel{fixture: f}
	}
	inject := 0
	if simulate429 {
		inject = 2
	}
	rm := &retryingModel{inner: base, inject429s: inject}
	return rm, rm
}

// Subscribe registers an SSE listener channel.
func (s *Service) Subscribe() chan SSEEvent {
	ch := make(chan SSEEvent, 32)
	s.subMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.subMu.Unlock()
	return ch
}

// Unsubscribe removes an SSE listener channel.
func (s *Service) Unsubscribe(ch chan SSEEvent) {
	s.subMu.Lock()
	delete(s.subscribers, ch)
	s.subMu.Unlock()
	close(ch)
}

func (s *Service) emit(eventType, incidentID string, payload any) {
	ev := SSEEvent{
		Type:       eventType,
		IncidentID: incidentID,
		Payload:    payload,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}
	s.subMu.Lock()
	for ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	s.subMu.Unlock()
}

// State returns the current system status, scenario catalog, and audit trail.
func (s *Service) State() SystemState {
	s.mu.RLock()
	retries := s.totalRetries
	s.mu.RUnlock()

	mode := "offline_replay"
	configured := s.geminiAPIKey() != ""
	if configured {
		mode = "live_gemini"
	}
	fixtures := builtinScenarios()
	specs := make([]ScenarioSpec, 0, len(fixtures))
	for _, f := range fixtures {
		specs = append(specs, f.Spec)
	}
	return SystemState{
		Mode:                  mode,
		GeminiConfigured:      configured,
		GeminiModel:           s.geminiModel,
		SlackLive:             s.liveNotifier != nil,
		ForgeLive:             s.forge.LiveForge != nil,
		ActionsMode:           "approve (dry-run supported, fail-closed)",
		CatalogEntries:        s.catalog.Len(),
		RateLimitRetriesTotal: retries,
		Scenarios:             specs,
		AuditLog:              s.audit.List(),
	}
}

// TriggerRequest starts an investigation from a scenario ID or custom alert payload.
type TriggerRequest struct {
	ScenarioID       string   `json:"scenario_id"`
	AlertName        string   `json:"alert_name"`
	Namespace        string   `json:"namespace"`
	Workload         string   `json:"workload"`
	Severity         string   `json:"severity"`
	Prompt           string   `json:"prompt"`
	InjectMissingLog bool     `json:"inject_missing_logs"`
	Simulate429      bool     `json:"simulate_429"`
	ForceOffline     bool     `json:"force_offline"`
	ExtraAlerts      []string `json:"extra_alerts"`
}

// TriggerInvestigation creates an incident record and runs RunLore's real loop asynchronously.
func (s *Service) TriggerInvestigation(ctx context.Context, req TriggerRequest) (*IncidentRecord, error) {
	fixture, ok := findScenario(req.ScenarioID)
	if !ok {
		if req.Prompt == "" {
			return nil, fmt.Errorf("unknown scenario %q and empty custom prompt", req.ScenarioID)
		}
		fixture = customScenarioFixture(req)
	}
	if req.AlertName != "" {
		fixture.Spec.AlertName = req.AlertName
	}
	if req.Namespace != "" {
		fixture.Spec.Namespace = req.Namespace
	}
	if req.Workload != "" {
		fixture.Spec.Workload = req.Workload
	}
	if req.Prompt != "" {
		fixture.Spec.Prompt = req.Prompt
	}

	incID := newRandID("inc")
	liveMode := s.geminiAPIKey() != "" && !req.ForceOffline
	mode := "offline_replay"
	if liveMode {
		mode = "live_gemini"
	}
	sim429 := req.Simulate429 || fixture.Spec.Simulates429
	if sim429 && !liveMode {
		mode = "simulated_429"
	}
	triggerKey := fmt.Sprintf("%s/%s:%s", fixture.Spec.Namespace, fixture.Spec.Workload, fixture.Spec.AlertName)
	coalesced := append([]string(nil), fixture.Spec.CoalescedAlerts...)
	coalesced = append(coalesced, req.ExtraAlerts...)

	rec := &IncidentRecord{
		ID:                 incID,
		ScenarioID:         fixture.Spec.ID,
		FaultCategory:      fixture.Spec.Category,
		Title:              fixture.Spec.Name,
		AlertName:          fixture.Spec.AlertName,
		Severity:           fixture.Spec.Severity,
		Environment:        fixture.Spec.Environment,
		Namespace:          fixture.Spec.Namespace,
		Workload:           fixture.Spec.Workload,
		TriggerKey:         triggerKey,
		CoalescedWorkloads: coalesced,
		Status:             "investigating",
		Mode:               mode,
		Model:              s.geminiModel,
		StartedAt:          time.Now().UTC().Format(time.RFC3339),
		Steps:              []ToolEvent{},
		Actions:            []ActionView{},
		RuledOut:           []string{},
		DataGaps:           []string{},
		Unresolved:         []string{},
		DiagnosisReview:    DiagnosisReview{Status: DiagnosisPending},
	}

	s.mu.Lock()
	s.incidents[incID] = rec
	s.order = append([]string{incID}, s.order...)
	s.mu.Unlock()
	s.emit("incident_started", incID, rec)

	go s.runInvestigation(context.Background(), incID, fixture, liveMode, req.InjectMissingLog || fixture.Spec.HasMissingData, sim429)
	created, _ := s.GetIncident(incID)
	return created, nil
}

func (s *Service) runInvestigation(ctx context.Context, incID string, f scenarioFixture, liveMode, missingLogs, sim429 bool) {
	started := time.Now()
	model, retryWrap := s.buildScenarioModel(f, liveMode, sim429)
	tools := buildScenarioTools(f, missingLogs)
	tools = append(tools, s.enabledExternalMCPTools()...)

	var (
		preVerifyConf float64
		recallDec     *investigate.RecallDecision
		finalInv      *providers.Investigation
	)

	// Refresh recall reranker if live Gemini is active.
	recall := s.recallGate
	if liveMode && recall != nil && s.catalog.Len() > 0 {
		rcCopy := *recall
		rcCopy.Rerank = &investigate.Reranker{
			Model:     s.newLiveGeminiClient(),
			Threshold: 0.65,
			K:         5,
			MinScore:  0.02,
			Metrics:   nil,
			Log:       s.log,
		}
		recall = &rcCopy
	}

	li := &investigate.LoopInvestigator{
		Model:         model,
		Tools:         tools,
		Log:           s.log,
		MaxSteps:      10,
		Verify:        true,
		Recall:        recall,
		Actions:       s.actionPolicy,
		ModelProvider: "gemini",
		OnPreVerify: func(pre float64) {
			preVerifyConf = pre
		},
		OnRecall: func(d investigate.RecallDecision) {
			cp := d
			recallDec = &cp
		},
		OnToolResult: func(step int, call providers.ToolCall, output string, trimmed int, dur time.Duration) {
			ev := ToolEvent{
				Step:       step + 1,
				Tool:       call.Name,
				Args:       call.Args,
				Output:     redact.Secrets(output),
				DurationMs: dur.Milliseconds(),
				Truncated:  trimmed > 0,
				Timestamp:  time.Now().UTC(),
			}
			s.mu.Lock()
			if rec, ok := s.incidents[incID]; ok {
				rec.Steps = append(rec.Steps, ev)
			}
			s.mu.Unlock()
			s.emit("tool_step", incID, ev)
		},
		OnComplete: func(inv providers.Investigation) {
			cp := inv
			finalInv = &cp
		},
	}

	invReq := investigate.Request{
		Source:             investigate.SourceAlert,
		Title:              f.Spec.AlertName,
		Message:            f.Spec.Prompt,
		Severity:           f.Spec.Severity,
		Environment:        f.Spec.Environment,
		Workload:           providers.Workload{Namespace: f.Spec.Namespace, Name: f.Spec.Workload},
		TriggerKey:         fmt.Sprintf("%s/%s:%s", f.Spec.Namespace, f.Spec.Workload, f.Spec.AlertName),
		Fingerprint:        incID,
		CoalescedWorkloads: f.Spec.CoalescedAlerts,
		At:                 started,
	}

	err := li.Investigate(ctx, invReq)
	elapsedMs := time.Since(started).Milliseconds()
	retries := 0
	if retryWrap != nil {
		retries = retryWrap.Retries()
	}

	if err != nil || finalInv == nil {
		errMsg := "investigation produced no findings"
		if err != nil {
			errMsg = redact.Secrets(err.Error())
		}
		s.mu.Lock()
		if rec, ok := s.incidents[incID]; ok {
			rec.Status = "failed"
			rec.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			rec.DurationMs = elapsedMs
			rec.Retries = retries
			rec.APIError = errMsg
			s.totalRetries += retries
		}
		s.mu.Unlock()
		updated, _ := s.GetIncident(incID)
		s.emit("incident_failed", incID, updated)
		return
	}

	inv := *finalInv
	if preVerifyConf == 0 {
		preVerifyConf = inv.Confidence
	}
	inv.TriggerKey = invReq.TriggerKey
	inv.Fingerprint = incID
	if n, last, url := s.ledger.Occurrences(inv.TriggerKey); n > 0 {
		inv.Occurrences = n + 1
		inv.LastOccurrence = last
		inv.PrevCuratedURL = url
	} else {
		inv.Occurrences = 1
	}

	// Register proposed actions for explicit human approval (fail-closed).
	actionViews := make([]ActionView, 0, len(inv.Actions))
	for i := range inv.Actions {
		if inv.Actions[i].Op == "revert_pr" && inv.Actions[i].Revert == nil {
			inv.Actions[i].Revert = &providers.RevertTarget{
				Repo:          "online-boutique/gitops",
				CommitSHA:     nonEmpty(inv.Actions[i].ChangeRef, "HEAD"),
				IncidentTitle: inv.Title,
			}
		}
		id := s.approvals.Register(inv.Actions[i])
		inv.Actions[i].ApprovalID = id
		targetStr := inv.Actions[i].Target.Ref()
		if inv.Actions[i].Target.Kind != "" && targetStr != "" {
			targetStr = inv.Actions[i].Target.Kind + " " + targetStr
		}
		av := ActionView{
			ID:            id,
			Op:            inv.Actions[i].Op,
			Description:   inv.Actions[i].Description,
			Target:        targetStr,
			Reversible:    inv.Actions[i].Reversible,
			BlastRadius:   inv.Actions[i].BlastRadius,
			Status:        "pending",
			DryRunPreview: DryRunPreview(inv.Actions[i]),
		}
		actionViews = append(actionViews, av)
		s.mu.Lock()
		s.actionToInc[id] = incID
		s.rawActions[id] = inv.Actions[i]
		s.mu.Unlock()
		s.audit.Record("runlore-agent", av.Op, av.Target, "proposed", "Queued for human approval (no mutation executed)")
	}

	// Curate OKF KB PR (if novel & passes quality bar).
	var prView *PullRequestView
	if ref, cerr := s.curator.Curate(ctx, inv); cerr != nil {
		inv.CurateError = redact.Secrets(cerr.Error())
	} else if ref.URL != "" {
		inv.CuratedURL = ref.URL
		if pr, ok := s.forge.GetByURL(ref.URL); ok {
			prView = pr
			s.mu.Lock()
			s.prToInc[pr.Number] = incID
			s.mu.Unlock()
		}
	}

	// Record outcome open in ledger so feedback / silence / recurrence work identically to prod.
	resolvable := true
	_ = s.ledger.Open(outcome.Event{
		Fingerprint:    incID,
		DupFingerprint: curator.DupFingerprint(inv),
		Kind:           outcomeKind(inv.Recalled),
		Entry:          inv.RecalledEntry,
		Title:          inv.Title,
		Resource:       inv.Resource.Ref(),
		TriggerKey:     inv.TriggerKey,
		Tokens:         inv.Usage.InputTokens + inv.Usage.OutputTokens,
		CuratedURL:     inv.CuratedURL,
		Verdict:        string(inv.Verdict),
		Resolvable:     &resolvable,
		At:             time.Now(),
		StartedAt:      started,
	})

	// Build exact RunLore Slack Block Kit card payload.
	slackPayload := notify.SlackCardPayload(inv, true, s.silenceWindows)
	deliveredLive := false
	if s.liveNotifier != nil {
		if derr := s.liveNotifier.Deliver(ctx, inv); derr == nil {
			deliveredLive = true
		}
	}
	slackState := &SlackCardState{
		Channel:       "#sre-incidents",
		MessageTS:     fmt.Sprintf("%d.0001", time.Now().Unix()),
		DeliveredLive: deliveredLive,
		Payload:       slackPayload,
		ThreadReplies: []SlackThreadReply{},
	}

	costUSD := estimateCostUSD(inv.Usage.InputTokens, inv.Usage.OutputTokens)
	s.mu.Lock()
	s.totalRetries += retries
	rec := s.incidents[incID]
	rec.Status = "completed"
	rec.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	rec.DurationMs = elapsedMs
	rec.Title = inv.Title
	rec.Recalled = inv.Recalled
	rec.RecalledEntry = inv.RecalledEntry
	if recallDec != nil {
		rec.RecallDecision = &RecallDecisionView{
			Fired:             recallDec.Fired,
			Entry:             recallDec.Entry,
			ShortCircuited:    recallDec.ShortCircuited,
			VerifyUnavailable: recallDec.VerifyUnavailable,
		}
	}
	rec.Verified = inv.Verified
	rec.PreVerifyConfidence = preVerifyConf
	rec.Confidence = inv.Confidence
	rec.Verdict = string(inv.Verdict)
	rec.RootCauses = mapHypotheses(inv.RootCauses)
	rec.RuledOut = nonNilSlice(inv.RuledOut)
	rec.DataGaps = nonNilSlice(inv.DataGaps)
	rec.Unresolved = nonNilSlice(inv.Unresolved)
	if inv.Grounding != nil {
		rec.Grounding = &EvidenceGrounding{
			Traced:            inv.Grounding.Traced,
			Total:             inv.Grounding.Total,
			UngroundedIndices: inv.Grounding.UngroundedIndices,
		}
	}
	rec.Usage = UsageTotals{
		ModelCalls:        inv.Usage.ModelCalls,
		InputTokens:       inv.Usage.InputTokens,
		OutputTokens:      inv.Usage.OutputTokens,
		CachedInputTokens: inv.Usage.CachedInputTokens,
		CostUSD:           costUSD,
		Priced:            true,
	}
	rec.Retries = retries
	rec.Actions = actionViews
	rec.SlackCard = slackState
	rec.PullRequest = prView
	s.mu.Unlock()

	updated, _ := s.GetIncident(incID)
	s.emit("incident_completed", incID, updated)
}

// ListIncidents returns all investigated incidents newest-first.
func (s *Service) ListIncidents() []*IncidentRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*IncidentRecord, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.incidents[id]; ok {
			out = append(out, cloneIncident(rec))
		}
	}
	return out
}

// GetIncident returns a deep-enough copy of an incident record.
func (s *Service) GetIncident(id string) (*IncidentRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.incidents[id]
	if !ok {
		return nil, false
	}
	return cloneIncident(rec), true
}

// ReviewDiagnosis lets a human SRE confirm, correct, or reject RunLore's hypothesis.
func (s *Service) ReviewDiagnosis(id string, rev DiagnosisReview) (*IncidentRecord, error) {
	switch rev.Status {
	case DiagnosisConfirmed, DiagnosisCorrected, DiagnosisRejected:
	default:
		return nil, fmt.Errorf("invalid diagnosis status %q", rev.Status)
	}
	s.mu.Lock()
	rec, ok := s.incidents[id]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("incident %q not found", id)
	}
	if rev.Reviewer == "" {
		rev.Reviewer = "oncall-sre"
	}
	rev.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	rec.DiagnosisReview = rev
	target := rec.Namespace + "/" + rec.Workload
	s.mu.Unlock()

	s.audit.Record(rev.Reviewer, "diagnosis_review", target, string(rev.Status), rev.CorrectedCause)
	updated, _ := s.GetIncident(id)
	s.emit("diagnosis_reviewed", id, updated)
	return updated, nil
}

// DryRunAction returns the dry-run preview of a queued action without mutating state.
func (s *Service) DryRunAction(actionID, actor string) (ActionView, error) {
	s.mu.RLock()
	raw, hasRaw := s.rawActions[actionID]
	incID := s.actionToInc[actionID]
	s.mu.RUnlock()
	if !hasRaw {
		return ActionView{}, fmt.Errorf("action %q not found", actionID)
	}
	preview := DryRunPreview(raw)
	s.audit.Record(nonEmpty(actor, "oncall-sre"), raw.Op, raw.Target.Ref(), "dry_run", "Inspected dry-run diff/command")
	s.mu.Lock()
	var out ActionView
	if rec, ok := s.incidents[incID]; ok {
		for i := range rec.Actions {
			if rec.Actions[i].ID == actionID {
				rec.Actions[i].DryRunPreview = preview
				out = rec.Actions[i]
				break
			}
		}
	}
	s.mu.Unlock()
	return out, nil
}

// ApproveAction executes a pending action only after explicit human approval.
func (s *Service) ApproveAction(ctx context.Context, actionID, actor string) (*IncidentRecord, error) {
	actor = nonEmpty(actor, "oncall-sre")
	executed, err := s.approvals.Approve(ctx, actionID, "approve:ui:"+actor)
	if err != nil {
		s.audit.Record(actor, "approve", actionID, "denied", err.Error())
		return nil, err
	}
	target := executed.Target.Ref()
	resultURL := ""
	if executed.Revert != nil && executed.Revert.ResultURL != "" {
		resultURL = executed.Revert.ResultURL
	}
	s.audit.Record(actor, executed.Op, target, "executed", "Explicit human approval granted")

	s.mu.Lock()
	incID := s.actionToInc[actionID]
	if rec, ok := s.incidents[incID]; ok {
		for i := range rec.Actions {
			if rec.Actions[i].ID == actionID {
				rec.Actions[i].Status = "executed"
				rec.Actions[i].ReviewedBy = actor
				rec.Actions[i].ReviewedAt = time.Now().UTC().Format(time.RFC3339)
				rec.Actions[i].ResultURL = resultURL
			}
		}
		if rec.SlackCard != nil {
			rec.SlackCard.ThreadReplies = append(rec.SlackCard.ThreadReplies, SlackThreadReply{
				ID:        newRandID("msg"),
				Author:    "RunLore",
				Role:      "runlore",
				Text:      fmt.Sprintf("✅ Action `%s` approved by @%s and executed.", executed.Op, actor),
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			})
		}
	}
	s.mu.Unlock()

	updated, _ := s.GetIncident(incID)
	s.emit("action_updated", incID, updated)
	return updated, nil
}

// RejectAction blocks a pending action and logs the block in the audit chain.
func (s *Service) RejectAction(actionID, actor, reason string) (*IncidentRecord, error) {
	actor = nonEmpty(actor, "oncall-sre")
	if err := s.approvals.Reject(actionID); err != nil {
		return nil, err
	}
	s.audit.Record(actor, "reject", actionID, "blocked", nonEmpty(reason, "Blocked by human operator"))

	s.mu.Lock()
	incID := s.actionToInc[actionID]
	if rec, ok := s.incidents[incID]; ok {
		for i := range rec.Actions {
			if rec.Actions[i].ID == actionID {
				rec.Actions[i].Status = "blocked"
				rec.Actions[i].ReviewedBy = actor
				rec.Actions[i].ReviewedAt = time.Now().UTC().Format(time.RFC3339)
				rec.Actions[i].DecisionReason = nonEmpty(reason, "Blocked by human operator")
			}
		}
		if rec.SlackCard != nil {
			rec.SlackCard.ThreadReplies = append(rec.SlackCard.ThreadReplies, SlackThreadReply{
				ID:        newRandID("msg"),
				Author:    "RunLore",
				Role:      "runlore",
				Text:      fmt.Sprintf("🚫 Action `%s` blocked by @%s.", rec.Actions[0].Op, actor),
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			})
		}
	}
	s.mu.Unlock()

	updated, _ := s.GetIncident(incID)
	s.emit("action_updated", incID, updated)
	return updated, nil
}

// SlackInteractRequest drives interactive Slack Block Kit mirror actions in the UI.
type SlackInteractRequest struct {
	IncidentID string `json:"incident_id"`
	Action     string `json:"action"` // approve | reject | feedback_up | feedback_down | silence | thread_reply
	ActionID   string `json:"action_id,omitempty"`
	User       string `json:"user,omitempty"`
	Window     string `json:"window,omitempty"`
	Text       string `json:"text,omitempty"`
}

// HandleSlackSimulate processes an interactive click or thread reply on the Slack card mirror.
func (s *Service) HandleSlackSimulate(ctx context.Context, req SlackInteractRequest) (*IncidentRecord, error) {
	user := nonEmpty(req.User, "oncall-sre")
	switch req.Action {
	case "approve":
		return s.ApproveAction(ctx, req.ActionID, user)
	case "reject":
		return s.RejectAction(req.ActionID, user, "Rejected from Slack card")
	case "feedback_up", "feedback_down":
		rating := "up"
		if req.Action == "feedback_down" {
			rating = "down"
		}
		s.mu.RLock()
		rec, ok := s.incidents[req.IncidentID]
		s.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("incident %q not found", req.IncidentID)
		}
		if err := s.ledger.Feedback(rec.TriggerKey, rating, user, time.Now()); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if r, ok := s.incidents[req.IncidentID]; ok && r.SlackCard != nil {
			r.SlackCard.FeedbackVote = rating
			r.SlackCard.FeedbackBy = user
			emoji := "👍"
			if rating == "down" {
				emoji = "👎"
			}
			r.SlackCard.ThreadReplies = append(r.SlackCard.ThreadReplies, SlackThreadReply{
				ID:        newRandID("msg"),
				Author:    "RunLore",
				Role:      "runlore",
				Text:      fmt.Sprintf("%s Feedback (%s) recorded in outcome ledger by @%s.", emoji, rating, user),
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			})
		}
		s.mu.Unlock()
		s.audit.Record(user, "slack_feedback", rec.TriggerKey, rating, "Recorded in outcome ledger")
	case "silence":
		win, err := time.ParseDuration(nonEmpty(req.Window, "1h"))
		if err != nil {
			return nil, fmt.Errorf("invalid silence window: %w", err)
		}
		s.mu.RLock()
		rec, ok := s.incidents[req.IncidentID]
		s.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("incident %q not found", req.IncidentID)
		}
		now := time.Now()
		if err := s.ledger.Silence(rec.TriggerKey, win, user, now); err != nil {
			return nil, err
		}
		until := now.Add(win).UTC().Format(time.RFC3339)
		marker := thread.SilenceMarker(slackcard.UserMention(user), slackcard.Date(now.Add(win)), win)
		s.mu.Lock()
		if r, ok := s.incidents[req.IncidentID]; ok && r.SlackCard != nil {
			r.SlackCard.SilencedUntil = until
			r.SlackCard.SilencedBy = user
			if rawBlocks, ok := r.SlackCard.Payload["blocks"].([]map[string]any); ok {
				if rebuilt, out := slackcard.Silenced(rawBlocks, slackcard.SilenceActionID, marker); out == slackcard.SilenceRewritten {
					r.SlackCard.Payload["blocks"] = rebuilt
				}
			}
			r.SlackCard.ThreadReplies = append(r.SlackCard.ThreadReplies, SlackThreadReply{
				ID:        newRandID("msg"),
				Author:    "RunLore",
				Role:      "runlore",
				Text:      fmt.Sprintf("🔕 Silenced for %s (until %s) by @%s.", win, until, user),
				Timestamp: now.UTC().Format(time.RFC3339),
			})
		}
		s.mu.Unlock()
		s.audit.Record(user, "slack_silence", rec.TriggerKey, "silenced", win.String())
	case "thread_reply":
		cleanText := redact.Secrets(strings.TrimSpace(req.Text))
		if cleanText == "" {
			return nil, fmt.Errorf("thread reply text is required")
		}
		captured := false
		var updatedPR *PullRequestView
		s.mu.RLock()
		rec, ok := s.incidents[req.IncidentID]
		var prNum int
		if ok && rec.PullRequest != nil {
			prNum = rec.PullRequest.Number
		}
		s.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("incident %q not found", req.IncidentID)
		}
		if prNum > 0 && (strings.Contains(strings.ToLower(cleanText), "@fulcrum") || strings.Contains(strings.ToLower(cleanText), "@runlore") || strings.Contains(strings.ToLower(cleanText), "note:")) {
			pr, perr := s.forge.AppendThreadNote(prNum, user, cleanText)
			if perr == nil {
				captured = true
				updatedPR = pr
			}
		}
		s.mu.Lock()
		if r, ok := s.incidents[req.IncidentID]; ok && r.SlackCard != nil {
			r.SlackCard.ThreadReplies = append(r.SlackCard.ThreadReplies, SlackThreadReply{
				ID:           newRandID("msg"),
				Author:       user,
				Role:         "engineer",
				Text:         cleanText,
				Timestamp:    time.Now().UTC().Format(time.RFC3339),
				CapturedToPR: captured,
			})
			if captured {
				r.PullRequest = updatedPR
				r.SlackCard.ThreadReplies = append(r.SlackCard.ThreadReplies, SlackThreadReply{
					ID:        newRandID("msg"),
					Author:    "RunLore",
					Role:      "runlore",
					Text:      fmt.Sprintf("📝 Captured thread note onto KB PR #%d (%s).", prNum, updatedPR.EntryPath),
					Timestamp: time.Now().UTC().Format(time.RFC3339),
				})
			}
		}
		s.mu.Unlock()
	default:
		return nil, fmt.Errorf("unknown slack action %q", req.Action)
	}
	updated, _ := s.GetIncident(req.IncidentID)
	s.emit("slack_updated", req.IncidentID, updated)
	return updated, nil
}

// MergePR merges an open KB PR into the local catalog so Instant Recall works on recurrence.
func (s *Service) MergePR(ctx context.Context, prNumber int, reviewer string) (*IncidentRecord, error) {
	pr, err := s.forge.Merge(ctx, prNumber)
	if err != nil {
		return nil, err
	}
	s.audit.Record(nonEmpty(reviewer, "oncall-sre"), "merge_kb_pr", pr.EntryPath, "merged", pr.URL)

	s.mu.Lock()
	incID := s.prToInc[prNumber]
	if rec, ok := s.incidents[incID]; ok {
		rec.PullRequest = pr
		if rec.SlackCard != nil {
			rec.SlackCard.ThreadReplies = append(rec.SlackCard.ThreadReplies, SlackThreadReply{
				ID:        newRandID("msg"),
				Author:    "RunLore",
				Role:      "runlore",
				Text:      fmt.Sprintf("📚 KB PR #%d merged into catalog (`%s`). Matching future alerts will use Instant Recall!", pr.Number, pr.EntryPath),
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			})
		}
	}
	s.mu.Unlock()

	updated, _ := s.GetIncident(incID)
	s.emit("pr_merged", incID, updated)
	return updated, nil
}

// ClosePR closes an open KB PR without merging it.
func (s *Service) ClosePR(prNumber int, reviewer string) (*IncidentRecord, error) {
	pr, err := s.forge.Close(prNumber)
	if err != nil {
		return nil, err
	}
	s.audit.Record(nonEmpty(reviewer, "oncall-sre"), "close_kb_pr", pr.EntryPath, "closed", pr.URL)
	s.mu.Lock()
	incID := s.prToInc[prNumber]
	if rec, ok := s.incidents[incID]; ok {
		rec.PullRequest = pr
	}
	s.mu.Unlock()
	updated, _ := s.GetIncident(incID)
	s.emit("pr_closed", incID, updated)
	return updated, nil
}

// ListCatalog returns all indexed OKF knowledge entries and their trust stats.
func (s *Service) ListCatalog() []CatalogEntryView {
	entries := s.catalog.Entries()
	counts, _ := s.ledger.OpenCounts()
	out := make([]CatalogEntryView, 0, len(entries))
	for _, e := range entries {
		agg := counts[e.Path]
		out = append(out, CatalogEntryView{
			Path:        filepath.ToSlash(e.Path),
			Title:       e.Title,
			Type:        e.Type,
			Resource:    e.Resource,
			Description: e.Description,
			Recalls:     agg.Recalls,
			Resolved:    agg.Resolved,
			TrustFactor: agg.Factor(2.0),
			Body:        e.Body,
		})
	}
	return out
}

// LastEvalReport returns the most recent RunLore vs baseline evaluation report.
func (s *Service) LastEvalReport() *EvalCompareReport {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastReport
}

func findScenario(id string) (scenarioFixture, bool) {
	for _, f := range builtinScenarios() {
		if f.Spec.ID == id {
			return f, true
		}
	}
	return scenarioFixture{}, false
}

func customScenarioFixture(req TriggerRequest) scenarioFixture {
	ns := nonEmpty(req.Namespace, "boutique")
	wl := nonEmpty(req.Workload, "custom-service")
	sev := nonEmpty(req.Severity, "critical")
	alert := nonEmpty(req.AlertName, "CustomIncidentAlert")
	return scenarioFixture{
		Spec: ScenarioSpec{
			ID:                "custom-incident",
			Name:              alert,
			Category:          "gitops-change",
			Severity:          sev,
			Environment:       "prod",
			Namespace:         ns,
			Workload:          wl,
			AlertName:         alert,
			Prompt:            req.Prompt,
			FaultInjectionCmd: "(custom alert payload submitted via UI)",
			KnownRootCause:    "User-submitted custom incident",
		},
		Tools: map[string]string{
			"what_changed":  fmt.Sprintf("flux Kustomization/%s  100a..200b (recent config update on %s)", ns, wl),
			"pod_status":    fmt.Sprintf("%s-0  0/1  CrashLoopBackOff", wl),
			"kube_events":   fmt.Sprintf("Warning  BackOff  1m  kubelet  Back-off restarting %s", wl),
			"query_metrics": fmt.Sprintf("up{app=%q} = 0", wl),
			"query_logs":    fmt.Sprintf("%s: ERROR unhandled startup failure", wl),
			"network_drops": "(no dropped flows)",
		},
		FallbackInv: providers.Investigation{
			Title:      fmt.Sprintf("%s affecting %s/%s", alert, ns, wl),
			Verdict:    providers.VerdictActionSuggested,
			Confidence: 0.78,
			Verified:   true,
			Resource:   providers.Workload{Kind: "Deployment", Namespace: ns, Name: wl},
			RootCauses: []providers.Hypothesis{{
				Summary:         fmt.Sprintf("Recent deployment/configuration change in %s/%s triggered startup failure (%s).", ns, wl, alert),
				Confidence:      0.78,
				ChangeRef:       fmt.Sprintf("flux/%s@100a..200b", ns),
				Evidence:        []string{fmt.Sprintf("pod_status: %s-0 CrashLoopBackOff", wl), fmt.Sprintf("query_logs: %s unhandled startup failure", wl)},
				SuggestedAction: fmt.Sprintf("Inspect and revert recent commit 100a..200b for %s/%s", ns, wl),
				Reversible:      true,
			}},
		},
	}
}

func outcomeKind(recalled bool) string {
	if recalled {
		return "recall"
	}
	return "fresh"
}

func mapHypotheses(hs []providers.Hypothesis) []HypothesisView {
	out := make([]HypothesisView, 0, len(hs))
	for _, h := range hs {
		var g *EvidenceGrounding
		if h.Grounding != nil {
			g = &EvidenceGrounding{
				Traced:            h.Grounding.Traced,
				Total:             h.Grounding.Total,
				UngroundedIndices: append([]int(nil), h.Grounding.UngroundedIndices...),
			}
		}
		var prov []ProvenanceLink
		for _, p := range h.Provenance {
			prov = append(prov, ProvenanceLink{Label: p.Label, URL: p.URL, Kind: p.Kind})
		}
		out = append(out, HypothesisView{
			Summary:         h.Summary,
			Confidence:      h.Confidence,
			ChangeRef:       h.ChangeRef,
			ChangeURL:       h.ChangeURL,
			Provenance:      prov,
			Evidence:        nonNilSlice(h.Evidence),
			Grounding:       g,
			SuggestedAction: h.SuggestedAction,
			Reversible:      h.Reversible,
		})
	}
	return out
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return append([]string(nil), s...)
}

func cloneIncident(in *IncidentRecord) *IncidentRecord {
	b, _ := json.Marshal(in)
	var out IncidentRecord
	_ = json.Unmarshal(b, &out)
	return &out
}

func newRandID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}
