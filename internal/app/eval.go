// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/embed"
	"github.com/Smana/runlore/internal/eval"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
)

// evalCostUSD estimates the campaign cost from the optional config pricing; nil
// when unpriced so the report omits cost_usd instead of claiming $0.00.
func evalCostUSD(cfg *config.Config, u providers.Usage) *float64 {
	p := cfg.Model.Pricing
	if p == nil {
		return nil
	}
	c := eval.EstimateCostUSD(u, p.InputUSDPerMTok, p.CachedInputUSDPerMTok, p.OutputUSDPerMTok)
	return &c
}

// evalHybridRecall builds the replay runner's hybrid recall configuration when both
// catalog.instant_recall.hybrid and model.embeddings are configured. Nil keeps replay
// BM25-only (matching production BuildCatalog).
func evalHybridRecall(cfg *config.Config) *eval.HybridRecallConfig {
	if !cfg.Catalog.InstantRecall.Hybrid || cfg.Model.Embeddings == nil {
		return nil
	}
	e := cfg.Model.Embeddings
	key := ""
	if e.APIKeyEnv != "" {
		key = os.Getenv(e.APIKeyEnv)
	}
	return &eval.HybridRecallConfig{
		Embedder:  embed.New(e.BaseURL, e.Model, key),
		MinScore:  cfg.Catalog.InstantRecall.HybridMinScore,
		MarginGap: cfg.Catalog.InstantRecall.HybridMarginGap,
	}
}

// evalSpend is the per-investigation ceiling set every eval runner is handed. It is
// the operator's CONFIGURED investigation.* ceilings and model.pricing, unchanged:
// an eval replays the production loop, so a case that would be nudged or hard-killed
// in production must be here too. Eval-only keys would let the corpus be scored under
// limits the cluster does not have.
//
// This bounds ONE investigation. A campaign is cases x n of them, so these ceilings
// multiply by the corpus size and bound nothing about the run as a whole — that is
// what --max-total-tokens (eval.CampaignBudget) is for.
func evalSpend(cfg *config.Config) eval.Spend {
	loopPricing, _ := investigationPricing(cfg)
	return eval.Spend{
		MaxTokensPerInvestigation: cfg.Investigation.MaxTokensPerInvestigation,
		MaxCostPerInvestigation:   cfg.Investigation.MaxCostPerInvestigation,
		Pricing:                   loopPricing,
		// Verifier stays at its zero value, and model.verify.pricing is dropped on the
		// floor above, DELIBERATELY: an eval runner is handed exactly ONE model — the
		// config's for replay and --live, the comparison spec's entry for --compare —
		// and no verify override, so the adversarial pass runs on that model and its
		// tokens are priced at Pricing, the rates that actually generated them.
		//
		// Carrying model.verify.pricing here anyway is the bug this replaced: a --live
		// run that cost $0.825 reported $0.198, 76% under, and max_cost_per_investigation
		// was 76% too loose with it. eval.Spend.Verifier is one value rather than a model
		// field and a rates field precisely so the two cannot drift apart again.
		//
		// Handing eval a cfg-built verify model instead would be wrong twice over. Under
		// --compare every benchmarked entry's verify pass would be silently routed to the
		// CONFIG's model — benchmarking a hybrid, on a path whose whole point is that the
		// spec carries its own per-entry models, and where configForAbsentFile has no
		// model at all. And its tokens would fall outside both the CampaignBudget and the
		// CountingModel, which wrap the one model each runner is given: the campaign
		// ceiling would stop seeing a model it is paying for.
	}
}

// configForAbsentFile is the config `lore eval --compare` runs on when the default
// runlore.yaml simply does not exist — the one eval path documented as needing no
// config, because the comparison spec carries its own per-entry models.
//
// It is NOT a bare &config.Config{}: an empty config's max_tokens_per_investigation
// is 0, and every consumer in internal/investigate reads 0 as "unlimited". That made
// the one invocation which needs no config also the only one that benchmarked several
// models, N times over the whole corpus, with no token ceiling at all.
// config.ApplyDefaults puts the same bounded default there that config.Load would.
func configForAbsentFile() *config.Config {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	return cfg
}

// campaignContext returns the context an eval campaign walks its cases under,
// cancelled the moment budget crosses its ceiling. The budget's refusal already
// stops the SPEND at the model boundary; cancelling is what stops the campaign from
// walking every remaining case only to record it as a broken run.
func campaignContext(budget *eval.CampaignBudget) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if budget != nil {
		budget.OnExceeded = cancel
	}
	return ctx, cancel
}

// untilInterrupted returns a context that Ctrl-C or SIGTERM cancels, so that a live
// campaign stops by running its scenario's teardown instead of dying with the fault
// still in the cluster. A second signal kills the process as usual.
func untilInterrupted(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

// reportCampaignHalt says on STDERR why a campaign is short, and what it spent. A
// truncated run whose report simply contains fewer cases than the corpus is
// indistinguishable from a corpus that shrank, so the halt has to announce itself:
// `ran` of `total` cases, and the ceiling that stopped it.
func reportCampaignHalt(budget *eval.CampaignBudget, ran, total int) {
	if !budget.Exceeded() {
		return
	}
	fmt.Fprintf(os.Stderr,
		"eval: STOPPED after %d/%d cases — campaign token ceiling exceeded "+
			"(--max-total-tokens=%d, spent %d). The report below covers only the cases that ran.\n",
		ran, total, budget.MaxTokens, budget.SpentTokens())
}

// ModelSpendLine renders what a one-shot command spent on the model: always the
// provider-reported token counts, and a USD estimate only when model.pricing supplies
// rates. Exported because the KB commands need the same sentence, and because a
// second hand-rolled formatter is how "~$0.0000" ends up printed on an unpriced run,
// which reads as "this was free" rather than "nobody priced it".
//
// A one-shot command is where this belongs at all: the OTel instruments in
// internal/telemetry are exported by a Prometheus endpoint that telemetry.Setup
// installs under `lore serve` only, so in a CLI process they bind to the global
// no-op meter and nothing ever scrapes them. The command's own output is the only
// place its spend can actually be seen.
func ModelSpendLine(cfg *config.Config, what string, u providers.Usage) string {
	line := fmt.Sprintf("%s: model spend: %d input / %d output tokens", what, u.InputTokens, u.OutputTokens)
	if c := evalCostUSD(cfg, u); c != nil {
		line += fmt.Sprintf(" (~$%.4f at model.pricing)", *c)
	}
	return line
}

// reportJudgeSpend prints what the grading model cost, which nothing used to report.
// The judge is a SEPARATE (usually stronger) model called once per graded run, so its
// spend is invisible to the per-entry counters that wrap only the model under test —
// the campaign could publish a token figure that omitted a whole model. Printed even
// at zero: "the judge spent nothing" and "nobody is counting the judge" must not look
// the same.
func reportJudgeSpend(cfg *config.Config, judge *eval.CountingModel) {
	fmt.Fprintln(os.Stderr, ModelSpendLine(cfg, "eval: judge", judge.Total()))
}

// RunEval replays recorded incident cases through the investigation loop and
// reports the RCA-identification rate. Requires a configured model.
func RunEval(args []string) error {
	if len(args) > 0 && args[0] == "scorecard" {
		return RunEvalScorecard(args[1:])
	}
	flags := flag.NewFlagSet("eval", flag.ContinueOnError)
	cfgPath := flags.String("config", "runlore.yaml", "path to config file")
	casesDir := flags.String("cases", "examples/eval", "directory of replay cases")
	live := flags.Bool("live", false, "live-fire mode: run scenarios against the real cluster")
	scnDir := flags.String("scenarios", "eval/scenarios", "directory of live-fire scenarios")
	recordDir := flags.String("record", "eval/fixtures", "where to write recorded runs (replay corpus)")
	reportDir := flags.String("report-dir", "eval/reports", "where to write the campaign report")
	prevReport := flags.String("baseline", "", "previous report JSON for regression diff")
	n := flags.Int("n", 1, "runs per case: replay defaults to 1, live to 10 when unset")
	failUnder := flags.Float64("fail-under", 0, "fail (non-zero exit) when campaign pass-rate < this (0 = no gate)")
	stamp := flags.String("stamp", "", "report timestamp (RFC3339); blank = now")
	jProvider := flags.String("judge-provider", "", "judge model provider (default: investigation model)")
	jBaseURL := flags.String("judge-base-url", "", "judge model base URL")
	jModel := flags.String("judge-model", "", "judge model name")
	jKeyEnv := flags.String("judge-api-key-env", "", "env var holding the judge API key")
	compare := flags.String("compare", "", "path to a model-comparison spec (benchmark several models over the replay suite)")
	confReport := flags.Bool("confidence-report", false,
		"compare the model's confidence with the rules' over the replay cases (-n defaults to 5)")
	maxTotalTokens := flags.Int("max-total-tokens", 0,
		"ceiling on the WHOLE campaign's model tokens across every model it drives (0 = no ceiling); "+
			"investigation.max_tokens_per_investigation still bounds each case")
	if err := flags.Parse(args); err != nil {
		return err
	}
	nExplicit, cfgExplicit := false, false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "n":
			nExplicit = true
		case "config":
			cfgExplicit = true
		}
	})
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		// --compare's spec carries its own per-entry models (and, via judge:, often its
		// own judge), so it is the one path that can run with no runlore.yaml at all.
		// Forgive ONLY that exact case: the default path (--config not given) AND the
		// file simply absent. An explicitly-passed --config must still hard-fail (a
		// typo'd path must never be silently ignored), and a file that exists but fails
		// to parse/validate must still hard-fail on the default path too (it is broken,
		// not absent) — errors.Is(fs.ErrNotExist) is what tells "absent" apart from
		// "broken".
		if *compare == "" || cfgExplicit || !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		cfg = configForAbsentFile()
	}
	// The comparison spec carries its own per-entry models (and optionally its own
	// judge), so it does NOT require a configured config.model — it only borrows the
	// config's output-token cap and, as a fallback, the config judge.
	budget := &eval.CampaignBudget{MaxTokens: *maxTotalTokens}
	if *compare != "" {
		if !nExplicit {
			*n = compareDefaultN
		}
		return RunEvalCompare(cfg, budget, *compare, *casesDir, *reportDir, *stamp, *n,
			*jProvider, *jBaseURL, *jModel, *jKeyEnv)
	}
	if !ModelConfigured(cfg) {
		return fmt.Errorf("eval requires a configured model (set config.model)")
	}
	if *live {
		if !nExplicit {
			*n = 10
		}
		return RunEvalLive(cfg, budget, *scnDir, *recordDir, *reportDir, *prevReport, *stamp, *n,
			*jProvider, *jBaseURL, *jModel, *jKeyEnv)
	}
	// ---- existing replay path (unchanged) ----
	cases, err := eval.Load(*casesDir)
	if err != nil {
		return err
	}
	if len(cases) == 0 {
		return fmt.Errorf("no eval cases found in %s", *casesDir)
	}
	apiKey := ""
	if cfg.Model.APIKeyEnv != "" {
		apiKey = os.Getenv(cfg.Model.APIKeyEnv)
	}
	ctx, cancel := campaignContext(budget)
	defer cancel()
	counting := &eval.CountingModel{Inner: budget.Wrap(BuildModel(cfg, apiKey))}
	runner := &eval.Runner{
		Model:  counting,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Spend:  evalSpend(cfg),
		Hybrid: evalHybridRecall(cfg),
		Rules:  cfg.Investigation.Confidence == config.ConfidenceRules,
	}
	if *confReport && !nExplicit {
		*n = 5
	}
	// Progress to STDERR (stdout carries the result table the report/scorecard read):
	// a nightly campaign is ~30 sequential live investigations and used to print
	// nothing at all until it finished, so a run killed by a CI timeout was
	// indistinguishable from a slow one and showed no clue as to which case ate the
	// budget. Elapsed time is cumulative from the campaign start.
	start := time.Now()
	fmt.Fprintf(os.Stderr, "eval: %d cases x n=%d, running sequentially\n", len(cases), *n)
	runner.OnCaseDone = func(done, total int, a eval.CaseAggregate) {
		status := "MISSED"
		if a.Reached {
			status = "REACHED"
		}
		fmt.Fprintf(os.Stderr, "eval: [%d/%d] %-32s %-7s pass-rate=%.0f%%  elapsed=%s\n",
			done, total, a.Name, status, a.PassRate*100, time.Since(start).Round(time.Second))
		// Per case, not only in the end-of-run summary: the nightly is often killed by its
		// own timeout before the summary prints. Single-line by construction, so a claim
		// cannot break this table (eval.reportableClaim).
		for _, claim := range a.FailedClaims {
			fmt.Fprintf(os.Stderr, "eval:      claimed: %s\n", claim)
		}
	}
	if *confReport {
		err := runConfidenceReport(ctx, cfg, runner, budget, cases, max(*n, 1), *reportDir, *stamp)
		fmt.Fprintln(os.Stderr, ModelSpendLine(cfg, "eval", counting.Total()))
		return err
	}
	camp := runner.RunN(ctx, cases, *n)
	reportCampaignHalt(budget, len(camp.Aggregates), len(cases))
	for _, a := range camp.Aggregates {
		status := "MISSED"
		if a.Reached {
			status = "REACHED"
		}
		flaky := ""
		if a.Flaky {
			flaky = " flaky"
		}
		fmt.Printf("%-7s  %-32s  pass-rate=%.0f%% (n=%d)%s", status, a.Name, a.PassRate*100, a.Runs, flaky)
		if len(a.Missing) > 0 {
			fmt.Printf("  missing: %s", strings.Join(a.Missing, ", "))
		}
		fmt.Println()
	}
	if len(camp.Aggregates) == 0 {
		fmt.Print("\nno eval cases ran")
	} else {
		fmt.Printf("\nreached %d/%d cases (%.0f%%)", camp.ReachedCases(), len(camp.Aggregates), camp.PassRate()*100)
		if *failUnder > 0 {
			fmt.Printf("  threshold=%.0f%%", *failUnder*100)
		}
	}
	fmt.Println()

	if *reportDir != "" {
		st := *stamp
		if st == "" {
			st = time.Now().UTC().Format(time.RFC3339)
		}
		usage := counting.Total()
		rep := camp.Report(st, cfg.Model.Provider+"/"+cfg.Model.Model, usage, evalCostUSD(cfg, usage))
		// Carry the rates in the report so the scorecard renderer — which reads a
		// report from disk with no config in hand — can show the per-path cost split.
		if p := cfg.Model.Pricing; p != nil {
			rep.InputUSDPerMTok = p.InputUSDPerMTok
			rep.CachedInputUSDPerMTok = p.CachedInputUSDPerMTok
			rep.OutputUSDPerMTok = p.OutputUSDPerMTok
		}
		if b, err := rep.JSON(); err != nil {
			fmt.Fprintf(os.Stderr, "eval: report not written: %v\n", err)
		} else if mkErr := os.MkdirAll(*reportDir, 0o750); mkErr != nil {
			fmt.Fprintf(os.Stderr, "eval: report not written: %v\n", mkErr)
		} else {
			path := filepath.Join(*reportDir, strings.ReplaceAll(st, ":", "-")+"-replay.json")
			if wErr := os.WriteFile(path, b, 0o600); wErr != nil {
				fmt.Fprintf(os.Stderr, "eval: report not written: %v\n", wErr)
			} else {
				fmt.Printf("report: %s\n", path)
			}
		}
	}

	return eval.GateError(camp, *failUnder)
}

// runConfidenceReport prints the confidence report and keeps a copy in reportDir.
// Every run is paid for, so Ctrl-C stops the campaign and still reports it.
func runConfidenceReport(campaign context.Context, cfg *config.Config, runner *eval.Runner,
	budget *eval.CampaignBudget, cases []eval.Case, n int, reportDir, stamp string) error {
	ctx, stop := untilInterrupted(campaign)
	defer stop()
	runner.Answers = eval.NewAnswerCounter()
	rep := runner.ConfidenceCampaign(ctx, cases, n, cfg.Forge.MinConfidence)
	interrupted := ctx.Err() != nil && campaign.Err() == nil && rep.Missing > 0
	reportCampaignHalt(budget, (len(cases)*n-rep.Missing)/n, len(cases))
	md := fmt.Sprintf("model: %s/%s\n\n%s", cfg.Model.Provider, cfg.Model.Model, rep)
	fmt.Print(md)
	if reportDir != "" {
		if stamp == "" {
			stamp = time.Now().UTC().Format(time.RFC3339)
		}
		base := filepath.Join(reportDir, strings.ReplaceAll(stamp, ":", "-")+"-confidence")
		if err := writeConfidenceReport(base, md, rep); err != nil {
			fmt.Fprintf(os.Stderr, "eval: report not written: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "eval: report: %s.md / .json\n", base)
		}
	}
	if interrupted {
		return fmt.Errorf("interrupted: the report is missing %d runs", rep.Missing)
	}
	return nil
}

func writeConfidenceReport(base, md string, rep eval.ConfidenceReport) error {
	data, err := rep.JSON()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(base), 0o750); err != nil {
		return err
	}
	return errors.Join(os.WriteFile(base+".md", []byte(md), 0o600), os.WriteFile(base+".json", data, 0o600))
}

// shellStepRunner executes a scenario step as a shell command (kubectl/flux/test).
type shellStepRunner struct{}

func (shellStepRunner) Run(ctx context.Context, step string) error {
	// step is an operator-authored eval scenario command (kubectl/flux/test), not
	// untrusted input — executing it as a shell command is the runner's purpose.
	cmd := exec.CommandContext(ctx, "sh", "-c", step) //nolint:gosec // G204: step is operator-authored scenario YAML

	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr // step output is progress, not findings
	return cmd.Run()
}

// RunEvalLive runs the live-fire campaign and writes a dated report. budget bounds
// the whole campaign's model tokens (nil ⇒ no ceiling and no accounting).
func RunEvalLive(cfg *config.Config, budget *eval.CampaignBudget,
	scnDir, recordDir, reportDir, prevReport, stamp string, n int,
	jProvider, jBaseURL, jModel, jKeyEnv string) error {
	scns, err := eval.LoadScenarios(scnDir)
	if err != nil {
		return err
	}
	if len(scns) == 0 {
		return fmt.Errorf("no scenarios found in %s", scnDir)
	}
	log := logging.FromConfig(os.Stderr, cfg.Logging.Format, cfg.Logging.Level)
	campaign, cancel := campaignContext(budget)
	defer cancel()
	ctx, stop := untilInterrupted(campaign)
	defer stop()
	model, tools, recall, _ := BuildModelAndTools(ctx, cfg, GitOpsFromKube(cfg, log), nil, log)
	// Both models go through the campaign budget: the judge is called once per run,
	// so on a 10-scenario x n=10 campaign it is a hundred completions of a model
	// nothing was counting.
	judgeSpend := &eval.CountingModel{Inner: budget.Wrap(BuildJudgeModel(cfg, jProvider, jBaseURL, jModel, jKeyEnv))}
	judge := eval.ModelJudge{Model: judgeSpend}

	runner := &eval.LiveRunner{
		Model: budget.Wrap(model), BaseTools: tools, Judge: judge, Steps: shellStepRunner{},
		Log: log, N: n, Recall: recall, Spend: evalSpend(cfg),
		OnRecord: func(scn eval.Scenario, calls []eval.Call) {
			if err := eval.WriteCase(recordDir, eval.RecordedCase(scn, calls)); err != nil {
				log.Warn("record case failed", "id", scn.ID, "err", err)
			}
		},
	}
	var results []eval.LiveResult
	for _, scn := range scns {
		// A live scenario mutates a real cluster (setup/teardown shell steps), so a
		// halted campaign must stop STARTING scenarios, not merely stop paying for
		// their model calls.
		if ctx.Err() != nil {
			break
		}
		log.Info("running scenario", "id", scn.ID)
		results = append(results, runner.RunScenario(ctx, scn))
	}
	interrupted := ctx.Err() != nil && campaign.Err() == nil
	reportCampaignHalt(budget, len(results), len(scns))
	reportJudgeSpend(cfg, judgeSpend)

	if stamp == "" {
		stamp = time.Now().UTC().Format(time.RFC3339)
	}
	rep := eval.NewLiveReport(stamp, n, results)
	if err := os.MkdirAll(reportDir, 0o750); err != nil {
		return err
	}
	base := filepath.Join(reportDir, strings.ReplaceAll(stamp, ":", "-"))
	if err := os.WriteFile(base+".json", rep.JSON(), 0o600); err != nil {
		return err
	}
	md := rep.Markdown()
	if prevReport != "" {
		// prevReport is an operator-supplied --prev report path, not untrusted input.
		if data, rerr := os.ReadFile(prevReport); rerr == nil { //nolint:gosec // G304: operator-supplied baseline report path
			var prev eval.LiveReport
			if json.Unmarshal(data, &prev) == nil {
				if reg := rep.RegressionsVS(prev); len(reg) > 0 {
					md += "\n## ⚠️ Regressions vs baseline\n\n- " + strings.Join(reg, "\n- ") + "\n"
				}
			}
		}
	}
	if err := os.WriteFile(base+".md", []byte(md), 0o600); err != nil {
		return err
	}
	fmt.Print(md)
	fmt.Printf("\nreport: %s.md / .json\n", base)
	if interrupted {
		return fmt.Errorf("interrupted: the report covers %d of %d scenarios, and the runs after the signal failed", len(results), len(scns))
	}
	return nil
}
