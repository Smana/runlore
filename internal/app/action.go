// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/executor/revertpr"
	github "github.com/Smana/runlore/internal/forge/github"
	gitlab "github.com/Smana/runlore/internal/forge/gitlab"
	"github.com/Smana/runlore/internal/providers"
)

// BuildAuditor opens the append-only action audit log when configured, else a
// no-op. Validate already requires AuditLogPath for both executing modes
// (approve and auto), so the Nop fallback below only ever applies to off/suggest.
//
// It serves the one-shot commands (`lore curate`, `lore kb resolve`); serve opens the
// log when it becomes leader (actionLog).
//
// The existing hash chain is verified on open (OpenVerified). If it is broken
// (insertion, edit, or mid-chain deletion) the response is mode-gated, because
// this is where cfg is available:
//   - approve/auto (RunLore executes + audits actions) → return an error so
//     startup FAILS CLOSED: it must not append to, or act against, a chain whose
//     integrity can no longer be vouched for.
//   - off/suggest (nothing is executed) → log a WARNING and proceed: the auditor
//     still opens and keeps appending, so a non-executing deployment isn't blocked.
//
// An empty or absent chain is valid (not broken). What the chain cannot detect is in
// docs/security-model.md.
func BuildAuditor(cfg *config.Config, log *slog.Logger) (audit.Auditor, func(), error) {
	if cfg.Actions.AuditLogPath == "" {
		return audit.Nop{}, func() {}, nil
	}
	l, err := audit.OpenVerified(cfg.Actions.AuditLogPath)
	if err != nil {
		if cfg.Actions.Mode == config.ActionApprove || cfg.Actions.Mode == config.ActionAuto {
			// Fail closed: an executing rung must not act against an untrustworthy chain.
			return nil, func() {}, fmt.Errorf("audit log integrity check failed (mode=%s, fail closed): %w", cfg.Actions.Mode, err)
		}
		// Non-executing mode: warn and fall back to a plain append so the deployment
		// still records, but the broken history is surfaced loudly.
		log.Warn("audit log chain failed verification; proceeding because actions are not executed in this mode",
			"mode", cfg.Actions.Mode, "path", cfg.Actions.AuditLogPath, "err", err)
		plain, oerr := audit.Open(cfg.Actions.AuditLogPath)
		if oerr != nil {
			return nil, func() {}, fmt.Errorf("open audit log: %w", oerr)
		}
		return plain, func() { _ = plain.Close() }, nil
	}
	return l, func() { _ = l.Close() }, nil
}

// BuildApprovals enables rung-2 approval-gated execution for action mode "approve"
// (requires a reachable cluster).
func BuildApprovals(cfg *config.Config, exec action.Executor, aud audit.Auditor, log *slog.Logger) *action.Approvals {
	if cfg.Actions.Mode != config.ActionApprove {
		return nil
	}
	if exec == nil {
		log.Warn("approval-gated actions disabled: no cluster executor available")
		return nil
	}
	log.Info("rung-2 approval-gated actions enabled (GitOps suspend/resume/reconcile)")
	return action.NewApprovals(exec, action.New(cfg.Actions), aud, log)
}

// BuildAuto enables rung-3 unattended execution for action mode "auto" (requires a
// reachable cluster). Heavily gated: reversible-only, confidence-floored, rate-
// limited, kill-switchable, and audited. The rung is EXPERIMENTAL and FROZEN
// (FEAT-1): unattended execution contradicts the read-only-first posture and is the
// only path that turns a prompt-injected finding into a cluster mutation, so it gets
// no further investment and may be removed — prefer "approve", which captures nearly
// all the value. Recommend dry_run if you evaluate it.
func BuildAuto(cfg *config.Config, exec action.Executor, aud audit.Auditor, log *slog.Logger) *action.Auto {
	if cfg.Actions.Mode != config.ActionAuto {
		return nil
	}
	if exec == nil {
		log.Warn("auto-execution disabled: no cluster executor available")
		return nil
	}
	a := cfg.Actions.Auto
	log.Warn("rung-3 AUTO execution ENABLED — EXPERIMENTAL and NOT recommended on real clusters; "+
		"reversible actions execute WITHOUT human approval. Prefer mode=approve (human-click).",
		"dry_run", a.DryRun, "min_confidence", a.MinConfidence, "max_per_window", a.MaxPerWindow, "window", a.Window.Std().String())
	au := action.NewAuto(exec, a, action.New(cfg.Actions), aud, log)
	// NewAuto starts paused (fail closed by construction across cold start / failover);
	// surface that to the operator, who resumes via the authenticated /actions/resume.
	log.Warn("rung-3 auto starts PAUSED (kill-switch engaged) — POST /actions/resume to begin auto-execution")
	return au
}

// CompositeExecutor dispatches revert_pr actions to the pure-Go revert executor
// and cluster GitOps ops (suspend/resume/reconcile) to the Flux/Argo executor.
type CompositeExecutor struct {
	Cluster action.Executor
	Revert  action.Executor
}

// Execute routes a to the appropriate backend executor, failing closed when the
// required backend is unavailable.
func (c CompositeExecutor) Execute(ctx context.Context, a providers.Action) error {
	if a.Op == "revert_pr" {
		if c.Revert == nil {
			return fmt.Errorf("revert_pr executor is not configured")
		}
		return c.Revert.Execute(ctx, a)
	}
	if c.Cluster == nil {
		return fmt.Errorf("cluster action executor is not configured for op %q", a.Op)
	}
	return c.Cluster.Execute(ctx, a)
}

// CombineExecutors composes the optional cluster executor and optional revert_pr
// executor into a single action.Executor (or nil when neither is available).
func CombineExecutors(clusterExec, revertExec action.Executor) action.Executor {
	if clusterExec == nil && revertExec == nil {
		return nil
	}
	if revertExec == nil {
		return clusterExec
	}
	return CompositeExecutor{Cluster: clusterExec, Revert: revertExec}
}

// BuildRevertForge builds the forge client for actions.revert_pr from either
// its dedicated credential block or, when explicitly opted in via
// reuse_forge_credentials: true, the top-level forge credentials. It returns nil and no
// error when revert_pr is disabled, and says why when it is enabled and cannot be built.
func BuildRevertForge(cfg *config.Config, log *slog.Logger) (providers.RevertForge, error) {
	rp := cfg.Actions.RevertPR
	if !rp.Enabled {
		return nil, nil
	}
	if rp.Forge != nil {
		return buildRevertForgeFrom(rp.Forge.Provider, rp.Forge.GitHubAPIURL, rp.Forge.GitHubApp, rp.Forge.GitLab, log)
	}
	if !rp.ReuseForgeCredentials {
		return nil, fmt.Errorf("no forge credentials: set actions.revert_pr.forge or reuse_forge_credentials: true")
	}
	return buildRevertForgeFrom(cfg.Forge.Provider, cfg.Forge.GitHubAPIURL, cfg.Forge.GitHubApp, cfg.Forge.GitLab, log)
}

func buildRevertForgeFrom(provider, ghAPIURL string, ga config.GitHubApp, gl config.GitLab, log *slog.Logger) (providers.RevertForge, error) {
	switch provider {
	case "gitlab":
		tok := os.Getenv(gl.TokenEnv)
		if tok == "" {
			return nil, fmt.Errorf("the gitlab token_env %q is unset or empty", gl.TokenEnv)
		}
		return gitlab.New(gl.BaseURL, "", "", func(context.Context) (string, error) { return tok, nil }).WithLogger(log), nil
	case "", "github":
		if ga.AppID == 0 || ga.InstallationID == 0 {
			return nil, fmt.Errorf("the github_app needs app_id and installation_id")
		}
		pemData := os.Getenv(ga.PrivateKeyEnv)
		if pemData == "" {
			return nil, fmt.Errorf("the github_app private_key_env %q is unset or empty", ga.PrivateKeyEnv)
		}
		key, err := github.ParsePrivateKey(pemData)
		if err != nil {
			return nil, fmt.Errorf("the key in %s is not a private key: %w", ga.PrivateKeyEnv, err)
		}
		src := github.NewAppTokenSource(ghAPIURL, ga.AppID, ga.InstallationID, key, github.RevertWrite, log)
		client := github.New(ghAPIURL, "", "", "", func(context.Context) (string, error) {
			return "", errors.New("this client has no repository of its own")
		})
		client.Elsewhere = src.RepoToken // each revert gets a token for its repository only
		return client, nil
	default:
		return nil, fmt.Errorf("unknown forge provider %q", provider)
	}
}

// BuildRevertExecutor wires the pure-Go revert_pr executor, or returns nil when revert_pr is
// disabled. An enabled revert_pr whose forge cannot be built is an error: starting without it
// would offer approvals that always fail.
func BuildRevertExecutor(cfg *config.Config, aud audit.Auditor, onOpened revertpr.OnOpenedFunc, log *slog.Logger) (action.Executor, error) {
	rf, err := BuildRevertForge(cfg, log)
	if err != nil {
		return nil, fmt.Errorf("actions.revert_pr is enabled but cannot run: %w", err)
	}
	if rf == nil {
		return nil, nil
	}
	log.Info("revert_pr approve-only executor enabled", "allowed_repos", cfg.Actions.RevertPR.AllowedRepos)
	return revertpr.New(rf, cfg.Actions.RevertPR.AllowedRepos, cfg.Actions.RevertPR.ProtectedPaths,
		revertpr.WithAuditor(aud),
		revertpr.WithLogger(log),
		revertpr.WithOnOpened(onOpened),
	), nil
}
