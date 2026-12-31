// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

// TestEveryLoopInvestigatorCarriesToolTimeout pins that every LoopInvestigator
// construction site in package app wires ToolTimeout (serve, reinvestigate,
// lore investigate, demo), so a hung tool call cannot consume the entire
// investigation budget on any path.
func TestEveryLoopInvestigatorCarriesToolTimeout(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(".", "*.go"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	fset := token.NewFileSet()
	sites := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path) //nolint:gosec // test-owned path in this package
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isLoopInvestigatorType(lit.Type) {
				return true
			}
			sites++
			hasToolTimeout := false
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "ToolTimeout" {
					hasToolTimeout = true
				}
			}
			if !hasToolTimeout {
				t.Errorf("%s:%d builds an investigate.LoopInvestigator without ToolTimeout",
					filepath.Base(path), fset.Position(lit.Pos()).Line)
			}
			return true
		})
	}
	if sites == 0 {
		t.Fatal("no investigate.LoopInvestigator literals found in package app")
	}
}

type blockingAppTool struct{ name string }

func (b blockingAppTool) Name() string        { return b.name }
func (b blockingAppTool) Description() string { return "blocks until ctx done" }
func (b blockingAppTool) Schema() string      { return `{"type":"object"}` }
func (b blockingAppTool) Call(ctx context.Context, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

type timeoutScriptModel struct {
	turns []providers.CompletionResponse
	idx   int
}

func (m *timeoutScriptModel) Complete(_ context.Context, _ providers.CompletionRequest) (providers.CompletionResponse, error) {
	if m.idx >= len(m.turns) {
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{{
				ID:   "submit",
				Name: "submit_findings",
				Args: `{"confidence":0.8,"root_causes":[{"summary":"done"}]}`,
			}},
		}, nil
	}
	r := m.turns[m.idx]
	m.idx++
	return r, nil
}

// TestReinvestigateRunHonorsToolTimeout verifies that reinvestigateRun (used by
// BuildReinvestigator) bounds slow tool calls with cfg.Investigation.ToolTimeout.
func TestReinvestigateRunHonorsToolTimeout(t *testing.T) {
	cfg := &config.Config{
		Investigation: config.Investigation{
			MaxSteps:    5,
			Timeout:     config.Duration(5 * time.Second),
			ToolTimeout: config.Duration(30 * time.Millisecond),
		},
	}
	model := &timeoutScriptModel{
		turns: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "c1", Name: "slow_tool", Args: `{}`}}},
		},
	}
	deps := &Deps{
		Model: model,
		Tools: []investigate.Tool{blockingAppTool{name: "slow_tool"}},
	}
	run := reinvestigateRun(cfg, deps, nil, discardLog(), 5)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	inv, err := run(ctx, investigate.Request{Title: "reinvestigate timeout test"})
	if err != nil {
		t.Fatalf("reinvestigateRun: %v", err)
	}
	if len(inv.Unchecked) == 0 || !strings.Contains(inv.Unchecked[0], "timed out") {
		t.Fatalf("Unchecked = %q, want a per-tool timeout gap", inv.Unchecked)
	}
}

func TestEffectiveToolTimeout(t *testing.T) {
	if got := effectiveToolTimeout(&config.Config{}); got != defaultToolTimeout {
		t.Fatalf("unset ToolTimeout = %v, want %v", got, defaultToolTimeout)
	}
	cfg := &config.Config{Investigation: config.Investigation{ToolTimeout: config.Duration(15 * time.Second)}}
	if got := effectiveToolTimeout(cfg); got != 15*time.Second {
		t.Fatalf("explicit ToolTimeout = %v, want 15s", got)
	}
}
