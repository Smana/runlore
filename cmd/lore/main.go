// SPDX-License-Identifier: Apache-2.0

// Command lore is the RunLore CLI and in-cluster agent entrypoint.
//
// RunLore is a self-improving, GitOps-native SRE agent: it reacts to incidents,
// investigates by correlating "what changed" across the GitOps engine and the
// observability stack, and learns into an open knowledge catalog.
//
// See docs/design.md.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/Smana/runlore/internal/app"
)

// version is injected at build time via -ldflags "-X main.version=…" (see
// Dockerfile). It must stay in package main for the linker to set it.
var version = "0.0.0-dev"

const usage = `lore — the RunLore SRE agent

Usage:
  lore status [--config <path>] [--cluster <name>] [--namespace <ns>] [--kube-context <name>] [--json] [--exit-code]   zero-LLM snapshot of unhealthy pods, failing GitOps objects, and recent Warning events
  lore clusters [--config <path>] [--json] [--exit-code]   probe reachability and required RBAC permissions for every cluster in clusters.registry
  lore investigate [<ns>/<name> | <kind>/<ns>/<name>] [--alert <name>] [--namespace <ns>] [--message <text>] [--provider <p>] [--model <m>] [--effort <lvl>] [--cluster <name>] [--kube-context <ctx>] [--json] [--quiet]   investigate on-demand, print findings
  lore demo investigate --offline default                watch a REAL recorded investigation — no cluster, no API key, no network
  lore demo investigate [--scenario <name>]           watch a full investigation against fake providers (no cluster; needs a model API key)
  lore serve [--config <path>] [--addr <addr>]        run the in-cluster agent (react to incidents)
  lore catalog sync [--config <path>]                 clone/pull + index the knowledge catalog
  lore config check --config <file>                   say whether serve would start with this config: every error and start-up warning
  lore kb search <query> [--config <path>] [--dir <catalog>] [-k 10] [--json] [--ledger <jsonl>]   search the knowledge base
  lore kb show <entry> [--config <path>] [--dir <catalog>]   print one KB entry (frontmatter card + body)
  lore kb serve [--config <path>] [--dir <catalog>] [--ledger <jsonl>] [--addr 127.0.0.1:8081]   serve the read-only KB HTML explorer locally
  lore kb import <src-dir> [--into <kb-dir>] [--dry-run] [--model]   convert existing runbooks/postmortems into OKF entries (cold-start seeding)
  lore kb index <dir> [--check] [--init]   rebuild the generated blocks of index.md and log.md
  lore kb resolve --pr <n> --fix <url> --verdict resolved|persisting [--merge-sha <sha>] [--evidence <file>]   record an applied fix on an entry
  lore eval [--config <path>] [--cases <dir>]         replay recorded cases, score RCA identification
  lore eval --live [--scenarios <dir>] [--n 3]        live-fire on the cluster: grade coverage + RCA
  lore eval --compare <spec.yaml> [--n 3]             benchmark several models over the replay suite
  lore eval scorecard -report <replay.json> -dir <out>  render the public scorecard (markdown + badge + history) from a replay report
  lore curate [--config <path>] [--dry-run]           groom the KB backlog (dedup/stale/suppress…)
  lore curate queue-issue [--config <path>] [--dry-run]   reconcile ready-to-merge, rebuild conflicting entry PRs, rewrite the Knowledge queue issue (force-pushes RunLore's own branches, adds and strips labels)
  lore curate refresh-entries [--pr <n>] [--config <path>] [--dry-run]   rebuild conflicting entry PRs on the current base: labelled or held ones, at most 10 a run, or the one named (force-pushes RunLore's own branches, strips labels)
  lore mcp [--config <path>] [<catalog-dir>]          serve what-changed + KB search over MCP (stdio; Claude Code, HolmesGPT, …)
  lore audit verify --path <audit.jsonl>              re-walk the action audit log; report the first broken link
  lore audit archive --path <audit.jsonl>             put a damaged action log aside and start a new one
  lore validate-kb [--semantic] [--format text|github] [--config <path>] <catalog-dir>   validate every OKF entry (the KB merge gate); --semantic adds the advisory model review
  lore version                                        print version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Printf("lore %s\n", version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	case "serve":
		if err := app.RunServe(version, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "serve:", err)
			os.Exit(1)
		}
	case "eval":
		if err := app.RunEval(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "eval:", err)
			os.Exit(1)
		}
	case "status":
		if err := app.RunStatus(os.Args[2:]); err != nil {
			if !errors.Is(err, app.ErrStatusUnhealthy) {
				fmt.Fprintln(os.Stderr, "status:", err)
			}
			os.Exit(1)
		}
	case "clusters":
		if err := app.RunClusters(os.Args[2:]); err != nil {
			if !errors.Is(err, app.ErrClustersUnhealthy) {
				fmt.Fprintln(os.Stderr, "clusters:", err)
			}
			os.Exit(1)
		}
	case "investigate":
		if err := app.RunInvestigate(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "investigate:", err)
			os.Exit(1)
		}
	case "demo":
		if err := app.RunDemo(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "demo:", err)
			os.Exit(1)
		}
	case "catalog":
		if err := app.RunCatalog(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "catalog:", err)
			os.Exit(1)
		}
	case "kb":
		if err := app.RunKB(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "kb:", err)
			if errors.Is(err, app.ErrUsage) {
				os.Exit(2)
			}
			os.Exit(1)
		}
	case "curate":
		if err := app.RunCurate(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "curate:", err)
			os.Exit(1)
		}
	case "mcp":
		if err := app.RunMCP(version, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "mcp:", err)
			os.Exit(1)
		}
	case "config":
		os.Exit(runConfig(os.Args[2:], os.Stdout, os.Stderr))
	case "audit":
		if err := runAudit(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "audit:", err)
			os.Exit(1)
		}
	case "validate-kb":
		if err := runValidateKB(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "validate-kb:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
}
