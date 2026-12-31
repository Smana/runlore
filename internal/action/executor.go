// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

// actorKey types the context value carrying the actor responsible for an action.
type actorKey struct{}

// ContextWithActor tags ctx with the actor accountable for an execution (e.g.
// "auto" or "approve:slack:U123"), so the audited executor can attribute its record.
func ContextWithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

func actorFromContext(ctx context.Context) string {
	if a, ok := ctx.Value(actorKey{}).(string); ok && a != "" {
		return a
	}
	return "unknown"
}

// ErrNotRecorded refuses an action whose attempt cannot be written to the action log.
var ErrNotRecorded = errors.New("action refused: it cannot be recorded")

// auditedExecutor wraps an Executor so every execution attempt is audited at the
// one seam both rungs converge on — the attempting/executed/failed records are
// guaranteed by construction, regardless of caller. Gate decisions
// (skipped/denied/dry-run) never reach Execute and stay with the caller.
type auditedExecutor struct {
	inner   Executor
	aud     audit.Auditor
	log     *slog.Logger
	metrics *telemetry.Metrics // nil-safe
}

// ExecutorOption configures the audited executor.
type ExecutorOption func(*auditedExecutor)

// WithExecutorLogger sets where refused actions and lost results are logged.
func WithExecutorLogger(log *slog.Logger) ExecutorOption {
	return func(e *auditedExecutor) { e.log = log }
}

// WithExecutorMetrics counts the records that could not be written.
func WithExecutorMetrics(m *telemetry.Metrics) ExecutorOption {
	return func(e *auditedExecutor) { e.metrics = m }
}

// NewAuditedExecutor wraps inner so an action runs only once its attempt is recorded
// to aud, followed by its result, attributed to the actor carried in the context (see
// ContextWithActor).
func NewAuditedExecutor(inner Executor, aud audit.Auditor, opts ...ExecutorOption) Executor {
	if aud == nil {
		aud = audit.Nop{}
	}
	e := &auditedExecutor{inner: inner, aud: aud, log: slog.Default()}
	for _, o := range opts {
		o(e)
	}
	return e
}

func (e *auditedExecutor) Execute(ctx context.Context, a providers.Action) error {
	actor := actorFromContext(ctx)
	log := logging.WithCluster(e.log, a.Cluster)
	if err := recordAttempt(e.aud, actor, a, audit.DecisionAttempting, ""); err != nil {
		e.countFailure(ctx)
		log.Error("action refused: it cannot be recorded", "actor", actor, "op", a.Op, "target", target(a), "err", err)
		return fmt.Errorf("%w: %w", ErrNotRecorded, err)
	}
	err := e.inner.Execute(ctx, a)
	decision, reason := audit.DecisionExecuted, ""
	if err != nil {
		decision, reason = audit.DecisionFailed, err.Error()
	}
	// The action has run: a lost result is reported, and the attempt stays unanswered.
	if rerr := recordAttempt(e.aud, actor, a, decision, reason); rerr != nil {
		e.countFailure(ctx)
		log.Error("action result not recorded", "actor", actor, "op", a.Op, "target", target(a), "result", decision, "err", rerr)
	}
	return err
}

// Preflight asks the wrapped executor, when it can tell (Preflighter).
func (e *auditedExecutor) Preflight(ctx context.Context, a providers.Action) error {
	if p, ok := e.inner.(Preflighter); ok {
		return p.Preflight(ctx, a)
	}
	return nil
}

func (e *auditedExecutor) countFailure(ctx context.Context) {
	if e.metrics != nil {
		e.metrics.AuditWriteFailures.Add(context.WithoutCancel(ctx), 1)
	}
}
