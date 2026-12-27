// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"log/slog"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/notify"
)

// actionLogLine tells people that no action will run.
const actionLogLine = "RunLore cannot use its action log, so it will run no action until this is fixed. It still investigates. " +
	"`lore audit verify` says what is wrong; `lore audit archive` sets a damaged log aside."

// actionLog is serve's view of the action log, opened by the leader only.
type actionLog struct {
	log       *audit.LeaderLog // nil without actions.audit_log_path
	acting    bool             // the mode runs actions on a cluster
	notifier  *notify.Multi    // set before the first lead
	logger    *slog.Logger
	announced bool // the start-up line is posted once per process
}

func newActionLog(cfg *config.Config, log *slog.Logger) *actionLog {
	a := &actionLog{acting: cfg.Actions.Mode == config.ActionApprove || cfg.Actions.Mode == config.ActionAuto, logger: log}
	if cfg.Actions.AuditLogPath != "" {
		a.log = audit.NewLeaderLog(cfg.Actions.AuditLogPath, a.acting)
	}
	return a
}

// auditor is what every writer of the action log is given.
func (a *actionLog) auditor() audit.Auditor {
	if a.log == nil {
		return audit.Nop{}
	}
	return a.log
}

// lead opens the log for a leadership term, verifying it again, and closes it when ctx
// ends. It never fails the start. upkeep is false when knowledge base upkeep must not
// run: in a mode that acts, a log that cannot be used stops whatever it records.
// Calls must not overlap, which leader election guarantees.
func (a *actionLog) lead(ctx context.Context) (upkeep bool) {
	if a.log == nil {
		return true
	}
	release, problem := a.log.Lead()
	go func() {
		<-ctx.Done()
		release()
	}()
	switch {
	case problem == nil:
		open, err := a.log.ReportUnanswered()
		for _, r := range open {
			a.logger.Warn("an action has no recorded result: RunLore stopped or lost the lead while it ran; check the target",
				"actor", r.Actor, "op", r.Op, "target", r.Target, "attempted_at", r.Time)
		}
		if err != nil {
			a.logger.Error("action log: unanswered attempts not recorded", "err", err)
		}
	case !a.acting:
		a.logger.Warn("audit log chain failed verification or cannot be opened; proceeding because actions are not executed in this mode", "err", problem)
	default:
		a.logger.Error("action log unusable: every action will be refused, and knowledge base upkeep is off", "err", problem)
		a.announce(ctx)
		return false
	}
	return true
}

func (a *actionLog) announce(ctx context.Context) {
	if a.announced || a.notifier == nil {
		return
	}
	a.announced = true
	ctx, cancel := context.WithTimeout(ctx, setAsideTimeout)
	defer cancel()
	_ = a.notifier.DeliverLine(ctx, actionLogLine)
}
