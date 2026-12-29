// SPDX-License-Identifier: Apache-2.0

package app

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
)

// stateFiles lists every file and directory RunLore writes on its own, whether or not the
// feature behind it is on. The code that writes each one takes its path from here.
func stateFiles(cfg *config.Config) []string {
	return []string{
		cfg.Outcome.LedgerPath,
		threadRegistryPath(cfg),
		factoryLedgerPath(cfg),
		cfg.Actions.AuditLogPath,
		vectorCachePath(cfg),
		mirrorDir(cfg),
	}
}

func threadRegistryPath(cfg *config.Config) string { return besideLedger(cfg, "threads.jsonl") }

func factoryLedgerPath(cfg *config.Config) string { return besideLedger(cfg, "factory.jsonl") }

// besideLedger is empty without an outcome ledger.
func besideLedger(cfg *config.Config, name string) string {
	if cfg.Outcome.LedgerPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.Outcome.LedgerPath), name)
}

func vectorCachePath(cfg *config.Config) string {
	dir := cfg.Catalog.InstantRecall.VectorCache.Dir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "runlore-veccache")
	}
	return filepath.Join(dir, "vectors.gob")
}

// mirrorDir holds the clones of what_changed, and those of source_diff in "source".
func mirrorDir(cfg *config.Config) string {
	if dir := cfg.GitOps.Mirror.Dir; dir != "" {
		return dir
	}
	return filepath.Join(os.TempDir(), "runlore-mirrors")
}

// newSyncer builds the sync of one catalog repository into dir. Every one refuses a
// repository that tracks RunLore's own files.
func newSyncer(cfg *config.Config, url, branch, dir string, token catalog.TokenFunc, log *slog.Logger) *catalog.Syncer {
	return &catalog.Syncer{URL: url, Branch: branch, Dir: dir, Token: token, Log: log, State: stateFiles(cfg)}
}
