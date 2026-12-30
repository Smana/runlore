// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/outcome"
)

// kbRepo makes a repository on branch main that holds the given files.
func kbRepo(t *testing.T, files ...string) string {
	t.Helper()
	src := t.TempDir()
	repo, err := git.PlainInitWithOptions(src, &git.PlainInitOptions{InitOptions: git.InitOptions{DefaultBranch: "refs/heads/main"}})
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, f)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, f), []byte("from the repository"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wt.Commit("kb", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1_700_000_000, 0)}}); err != nil {
		t.Fatal(err)
	}
	return src
}

// allStateIn is a config that keeps every state file under dir.
func allStateIn(dir string) *config.Config {
	cfg := &config.Config{}
	cfg.Outcome.LedgerPath = filepath.Join(dir, "outcomes.jsonl")
	cfg.Actions.AuditLogPath = filepath.Join(dir, "audit.jsonl")
	cfg.Catalog.InstantRecall.VectorCache.Dir = filepath.Join(dir, "vectors")
	cfg.GitOps.Mirror.Dir = filepath.Join(dir, "mirrors")
	return cfg
}

// The names are the ones RunLore really writes, copies included.
func TestCatalogSyncRefusesEveryStateFile(t *testing.T) {
	names := []string{
		"outcomes.jsonl", "threads.jsonl", "threads.jsonl.tmp", "factory.jsonl", "audit.jsonl", "vectors/vectors.gob",
		"mirrors/0123456789abcdef/HEAD", "mirrors/source/0123456789abcdef/HEAD",
	}
	made := t.TempDir()
	log := filepath.Join(made, "audit.jsonl")
	if err := os.WriteFile(log, []byte(`{"unfinished`), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := audit.Open(log) // sets the unfinished line aside
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if _, err := audit.Archive(log); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(made, "outcomes.jsonl")
	if err := os.WriteFile(ledger, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := outcome.OpenOrSetAside(ledger, 0, 0); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(made)
	if err != nil {
		t.Fatal(err)
	}
	for _, mark := range []string{"audit.jsonl.torn-", "audit.jsonl.archived-", "outcomes.jsonl.unreadable-"} {
		i := slices.IndexFunc(left, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), mark) })
		if i < 0 {
			t.Fatalf("no %s* among %v: this test is inert", mark, left)
		}
		names = append(names, left[i].Name())
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			src, dir := kbRepo(t, "a.md", name), t.TempDir()
			_, _, err := newSyncer(allStateIn(dir), src, "", dir, nil, discardLog()).Sync(context.Background())
			if err == nil || !strings.Contains(err.Error(), strings.Split(name, "/")[0]) {
				t.Errorf("Sync = %v, want a refusal", err)
			}
		})
	}
}

// A new setting that names a file or a directory is either RunLore's to write, and then in
// stateFiles, or listed here with the reason it is not.
func TestEveryPathSettingIsConsidered(t *testing.T) {
	notState := map[string]string{
		"catalog.dir":                              "the checkout itself",
		"catalog.commons.dir":                      "the checkout itself",
		"factory.ca_file":                          "only read",
		"clusters.registry.*.ca_file":              "only read",
		"clusters.registry.*.auth.token_file":      "only read",
		"clusters.registry.*.auth.kubeconfig.path": "only read",
	}
	pathName := regexp.MustCompile(`(^|_)(path|dir|file)$`)
	root := t.TempDir()
	cfg := &config.Config{}
	var walk func(v reflect.Value, prefix string)
	var found []string
	walk = func(v reflect.Value, prefix string) {
		if v.Type() == reflect.TypeFor[yaml.Node]() {
			return
		}
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			walk(v.Elem(), prefix)
		case reflect.Slice, reflect.Map:
			walk(reflect.New(v.Type().Elem()).Elem(), prefix+"*.")
		case reflect.Struct:
			for i := range v.NumField() {
				f := v.Type().Field(i)
				name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
				if !f.IsExported() || name == "-" {
					continue
				}
				if strings.Contains(opts, "inline") {
					walk(v.Field(i), prefix)
					continue
				}
				if f.Type.Kind() == reflect.String && pathName.MatchString(name) {
					found = append(found, prefix+name)
					v.Field(i).SetString(filepath.Join(root, prefix+name, "x"))
					continue
				}
				walk(v.Field(i), prefix+name+".")
			}
		}
	}
	walk(reflect.ValueOf(cfg).Elem(), "")
	for _, want := range []string{"outcome.ledger_path", "actions.audit_log_path", "gitops.mirror.dir"} {
		if !slices.Contains(found, want) {
			t.Fatalf("the walk no longer finds %q (found %v)", want, found)
		}
	}
	state := stateFiles(cfg)
	for _, name := range found {
		listed := slices.ContainsFunc(state, func(p string) bool { return strings.HasPrefix(p, filepath.Join(root, name, "x")) })
		if _, reason := notState[name]; listed == reason {
			t.Errorf("setting %q: add its file to stateFiles, or list it in notState with the reason", name)
		}
	}
}

// `lore catalog sync` and serve, for the catalog and for the commons, all refuse, and the
// outcome ledger RunLore has open is left as it is.
func TestCatalogSyncsLeaveTheOutcomeLedger(t *testing.T) {
	const ours = `{"event":"open"}` + "\n"
	src := kbRepo(t, "a.md", "outcomes.jsonl")

	t.Run("command", func(t *testing.T) {
		dir := t.TempDir()
		ledger := filepath.Join(dir, "outcomes.jsonl")
		cfgPath := filepath.Join(t.TempDir(), "runlore.yaml")
		for path, text := range map[string]string{
			ledger:  ours,
			cfgPath: fmt.Sprintf("catalog: {dir: %q, git: {url: %q}}\noutcome: {ledger_path: %q}\n", dir, src, ledger),
		} {
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := RunCatalogSync([]string{"--config", cfgPath}); err == nil || !strings.Contains(err.Error(), "outcomes.jsonl") {
			t.Errorf("lore catalog sync = %v, want a refusal that names outcomes.jsonl", err)
		}
		if b, err := os.ReadFile(ledger); err != nil || string(b) != ours {
			t.Errorf("ledger = %q, %v; want it untouched", b, err)
		}
	})

	for _, root := range []string{"catalog", "commons"} {
		t.Run(root, func(t *testing.T) {
			dir := t.TempDir()
			ledger := filepath.Join(dir, "outcomes.jsonl")
			if err := os.WriteFile(ledger, []byte(ours), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{}
			cfg.Outcome.LedgerPath = ledger
			if root == "catalog" {
				cfg.Catalog.Dir, cfg.Catalog.Git.URL = dir, src
			} else {
				cfg.Catalog.Dir = kbRepo(t, "own.md")
				cfg.Catalog.Commons.Dir, cfg.Catalog.Commons.URL = dir, src
			}
			logs := &lockedLog{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			BuildCatalog(ctx, cfg, nil, nil, slog.New(slog.NewTextHandler(logs, nil)))
			waitFor(t, "the refusal", func() bool {
				return strings.Contains(logs.String(), `level=ERROR msg="catalog git sync failed"`)
			})
			if b, err := os.ReadFile(ledger); err != nil || string(b) != ours {
				t.Errorf("ledger = %q, %v; want it untouched", b, err)
			}
		})
	}
}

type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

var _ io.Writer = (*lockedLog)(nil)

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
