// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
)

// runAudit is the `lore audit` subcommand dispatcher. `verify` re-walks the
// hash-chained action audit log and reports the first broken link: the
// operator-facing counterpart to the check the leader makes when it opens the log.
// `archive` puts a damaged log aside and starts a new one.
func runAudit(args []string) error {
	const usage = "usage: lore audit verify|archive --path <audit.jsonl> | --config <runlore.yaml>"
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "verify":
		return runAuditVerify(args[1:])
	case "archive":
		return runAuditArchive(args[1:])
	default:
		return fmt.Errorf("unknown audit verb %q (%s)", args[0], usage)
	}
}

// auditPath parses the flags of an audit verb and resolves the audit-log path:
// --path is the simple required form; --config reads actions.audit_log_path from a
// RunLore config instead.
func auditPath(verb string, args []string) (string, error) {
	fs := flag.NewFlagSet("audit "+verb, flag.ContinueOnError)
	path := fs.String("path", "", "path to the hash-chained audit log (JSONL)")
	cfgPath := fs.String("config", "", "read actions.audit_log_path from this RunLore config instead of --path")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if *path != "" {
		return *path, nil
	}
	if *cfgPath == "" {
		return "", fmt.Errorf("audit %s: --path (or a --config with actions.audit_log_path) is required", verb)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	if cfg.Actions.AuditLogPath == "" {
		return "", fmt.Errorf("config %s has no actions.audit_log_path", *cfgPath)
	}
	return cfg.Actions.AuditLogPath, nil
}

// runAuditVerify exits non-zero (via a returned error) when the chain is broken.
func runAuditVerify(args []string) error {
	p, err := auditPath("verify", args)
	if err != nil {
		return err
	}
	return auditVerify(os.Stdout, p)
}

// runAuditArchive starts a new action log, keeping the old one beside it.
func runAuditArchive(args []string) error {
	p, err := auditPath("archive", args)
	if err != nil {
		return err
	}
	aside, err := audit.Archive(p)
	if err != nil {
		return err
	}
	fmt.Printf("archived to %s\nRunLore accepts actions again after its next start.\n", aside)
	return nil
}

// auditVerify verifies the audit log at path, which a server may be writing, and
// writes the result to w: "OK: chain intact (<N> records)" on success, then one line
// per attempt that has no recorded result. An empty path is a usage error. The
// caller maps a non-nil error to a non-zero exit.
func auditVerify(w io.Writer, path string) error {
	if path == "" {
		return fmt.Errorf("audit verify: --path (or a --config with actions.audit_log_path) is required")
	}
	report, err := audit.VerifyFile(path)
	if err != nil {
		return fmt.Errorf("audit verify: %w", err)
	}
	_, _ = fmt.Fprintf(w, "OK: chain intact (%d records)\n", report.Records)
	for _, r := range report.Unanswered {
		_, _ = fmt.Fprintf(w, "no recorded result: %s %s by %s at %s\n", r.Op, r.Target, r.Actor, r.Time.UTC().Format(time.RFC3339))
	}
	return nil
}
