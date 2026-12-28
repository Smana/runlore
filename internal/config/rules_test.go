// SPDX-License-Identifier: Apache-2.0

package config

import (
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// loadText loads text as a config file.
func loadText(t *testing.T, text string) error {
	t.Helper()
	f := filepath.Join(t.TempDir(), "runlore.yaml")
	if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(f)
	return err
}

// docFor builds the config that sets one setting. A "*" is a list, except under a map.
func docFor(path string, value any) map[string]any {
	segs := strings.Split(path, ".")
	for i := len(segs) - 1; i >= 0; i-- {
		switch {
		case segs[i] != "*":
			value = map[string]any{segs[i]: value}
		case segs[i-1] == "flow_fields":
			value = map[string]any{"srcaddr": value}
		default:
			value = []any{value}
		}
	}
	return value.(map[string]any)
}

// switchOn sets `enabled: true` on the object a conditional rule depends on.
func switchOn(doc map[string]any, at string) {
	for _, s := range strings.Split(at, ".") {
		doc = doc[s].(map[string]any)
	}
	doc["enabled"] = true
}

type brokenRule struct {
	name, path, shown string
	doc               map[string]any
}

// brokenRules breaks every rule of the table once, or twice for a range with two ends.
func brokenRules() []brokenRule {
	durations := durationPaths()
	var out []brokenRule
	add := func(r Rule, value any, shown string) {
		doc := docFor(r.Path, value)
		if r.when != nil {
			switchOn(doc, r.when.at)
		}
		out = append(out, brokenRule{name: r.Path + "=" + shown, path: r.Path, shown: shown, doc: doc})
	}
	for _, r := range Rules() {
		switch {
		case slices.Contains(durations, r.Path):
			add(r, "-1m", "-1m0s")
		case r.OneOf != nil || r.Match != "":
			add(r, "no-such-value", "no-such-value")
		default:
			if r.Min != nil {
				add(r, *r.Min-1, trimFloat(*r.Min-1))
			}
			if r.Max != nil {
				add(r, *r.Max+1, trimFloat(*r.Max+1))
			}
		}
	}
	return out
}

// shownPath is the path as an error names it: a list item by its index.
func shownPath(path string) string {
	if strings.HasSuffix(path, "flow_fields.*") {
		return strings.TrimSuffix(path, "*") + "srcaddr"
	}
	return strings.ReplaceAll(path, ".*", "[0]")
}

func TestWrongValues(t *testing.T) {
	rows := []struct{ name, yaml, setting, value, accepted string }{
		{"provider typo", "model: {provider: antropic}", "model.provider", "antropic", "anthropic"},
		{"provider case", "model: {provider: Anthropic}", "model.provider", "Anthropic", "anthropic"},
		{"verify provider", "model: {provider: anthropic, verify: {provider: antropic}}", "model.verify.provider", "antropic", "anthropic"},
		{"engine", "gitops: {engine: argo}", "gitops.engine", "argo", "argocd"},
		{"network", "network: {provider: hubbel}", "network.provider", "hubbel", "hubble"},
		{"level", "logging: {level: verbose}", "logging.level", "verbose", "debug"},
		{"format", "logging: {format: yaml}", "logging.format", "yaml", "json"},
		{"min confidence", "forge: {min_confidence: 80}", "forge.min_confidence", "80", "0 to 1"},
		{"kb repo", "forge: {kb_repo: justname}", "forge.kb_repo", "justname", "owner/name"},
		{"kb repo too deep", "forge: {kb_repo: a/b/c}", "forge.kb_repo", "a/b/c", "owner/name"},
		{"timeout", "investigation: {timeout: -1m}", "investigation.timeout", "-1m0s", "at least 0"},
		{"floor", "catalog: {instant_recall: {enabled: true, outcome_floor: 7}}", "catalog.instant_recall.outcome_floor", "7", "0 to 1"},
		{"mistral effort", "model: {provider: mistral, effort: high}", "model.effort", "mistral", "not supported"},
		{"unknown name under network", "network: {provder: hubble}", "provder", "not found", "config.Network"},
		{"unknown name under a network provider", "network: {hubble: {uri: x}}", "uri", "not found", "config.HubbleCfg"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			err := loadText(t, row.yaml)
			if err == nil {
				t.Fatalf("%s loaded", row.yaml)
			}
			for _, want := range []string{row.setting, row.value, row.accepted} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		})
	}
	for _, b := range brokenRules() {
		t.Run(b.name, func(t *testing.T) {
			text, err := yaml.Marshal(b.doc)
			if err != nil {
				t.Fatal(err)
			}
			err = loadText(t, string(text))
			if err == nil {
				t.Fatalf("loaded:\n%s", text)
			}
			for _, want := range []string{shownPath(b.path), b.shown, "want"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		})
	}
}

// Values that mean something and must keep loading.
func TestMeantValuesStillLoad(t *testing.T) {
	for _, text := range []string{
		"investigation: {max_tool_output_bytes: -1, max_tokens_per_investigation: -1}",
		"investigation: {rate_limit: {max_per_window: 0, max_wait: 0}, max_steps: 0}",
		"logging: {level: DEBUG, format: JSON}",
		"logging: {level: warning}",
		"decision_model: {enabled: false, provider: other}",
		"curate: {retirement: {enabled: false, floor: 7}}",
		"catalog: {instant_recall: {enabled: true, rerank: false, rerank_threshold: 7}}",
		"actions: {revert_pr: {enabled: false, forge: {provider: other}}}",
		"notify: {thread: {announce_kb_updates: on}}",
		"model: {provider: anthropic, effort: xhigh}",
		"forge: {provider: gitlab, kb_repo: group/sub/project, gitlab: {token_env: T}}",
		"forge: {kb_repo: acme/.github}",
		"network: {url: relay:80}",
	} {
		if err := loadText(t, text); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
}

func TestEveryMistakeAtOnce(t *testing.T) {
	err := loadText(t, "gitops: {engine: argo}\nlogging: {level: verbose}\nforge: {min_confidence: 80}\n"+
		"model: {provider: anthropic, thinking: adaptive, chat: {}}\nactions: {mode: approve}\n")
	if err == nil {
		t.Fatal("loaded")
	}
	// Three from the table, then two that no table can say.
	for _, want := range []string{"gitops.engine", "logging.level", "forge.min_confidence", "model.chat.model", "approval_token_env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestRemovedSettings(t *testing.T) {
	for _, row := range []struct{ name, yaml, setting, instead string }{
		{"require_approval", "actions: {require_approval: false}", "actions.require_approval", "actions.mode: approve"},
		{"private_key_ref", "forge: {github_app: {private_key_ref: x}}", "forge.github_app.private_key_ref", "private_key_env"},
		{"revert private_key_ref", "actions: {revert_pr: {forge: {github_app: {private_key_ref: x}}}}",
			"actions.revert_pr.forge.github_app.private_key_ref", "private_key_env"},
		{"otlp_endpoint", "telemetry: {otlp_endpoint: \"\"}", "telemetry.otlp_endpoint", "/metrics"},
	} {
		t.Run(row.name, func(t *testing.T) {
			err := loadText(t, row.yaml)
			if err == nil || !strings.Contains(err.Error(), row.setting) || !strings.Contains(err.Error(), row.instead) {
				t.Errorf("Load = %v, want %s and %s", err, row.setting, row.instead)
			}
		})
	}
}

func TestUnknownProviderWithAddress(t *testing.T) {
	err := loadText(t, "model: {provider: vllm, base_url: http://vllm:8000/v1, model: m}")
	if err == nil || !strings.Contains(err.Error(), `write "openai"`) {
		t.Fatalf("Load = %v, want it to say to write openai", err)
	}
}

// comparedSettings type-checks the packages in dirs and returns, for every Config field
// compared with a non-empty string constant, the paths it has in the file.
func comparedSettings(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	args := append([]string{"list", "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}"}, dirs...)
	out, err := exec.Command("go", args...).Output() //nolint:gosec // G204: test-owned arguments
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	exports := map[string]string{}
	for _, line := range strings.Fields(string(out)) {
		if path, file, ok := strings.Cut(line, "="); ok {
			exports[path] = file
		}
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) }) //nolint:gosec // G304: the build cache

	// Keyed by "Type.Field", which is the same whichever package sees the type.
	paths := map[string][]string{}
	walkSettings(reflect.TypeFor[Config](), "", nil, func(path string, parent reflect.Type, field string, _ reflect.Type) {
		key := parent.Name() + "." + field
		paths[key] = append(paths[key], path)
	})

	found := map[string]string{}
	for _, dir := range dirs {
		var files []*ast.File
		entries, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, e, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
		conf := types.Config{Importer: imp}
		if _, err := conf.Check("p", fset, files, info); err != nil {
			t.Fatalf("type-check %s: %v", dir, err)
		}
		note := func(setting, value ast.Expr) {
			sel, ok := setting.(*ast.SelectorExpr)
			v := info.Types[value].Value
			if !ok || v == nil || v.Kind() != constant.String || constant.StringVal(v) == "" {
				return
			}
			s := info.Selections[sel]
			if s == nil {
				return
			}
			recv := s.Recv()
			if p, ok := recv.(*types.Pointer); ok {
				recv = p.Elem()
			}
			named, ok := recv.(*types.Named)
			if !ok || !strings.HasSuffix(named.Obj().Pkg().Path(), "config") && named.Obj().Pkg().Path() != "p" {
				return
			}
			for _, path := range paths[named.Obj().Name()+"."+sel.Sel.Name] {
				found[path] = fset.Position(sel.Pos()).String()
			}
		}
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BinaryExpr:
					if n.Op == token.EQL || n.Op == token.NEQ {
						note(n.X, n.Y)
						note(n.Y, n.X)
					}
				case *ast.SwitchStmt:
					for _, c := range n.Body.List {
						for _, v := range c.(*ast.CaseClause).List {
							note(n.Tag, v)
						}
					}
				}
				return true
			})
		}
	}
	return found
}

func TestEveryFixedValueHasARule(t *testing.T) {
	ruled := map[string]bool{}
	for _, r := range Rules() {
		ruled[r.Path] = true
	}
	found := comparedSettings(t, ".", "../app")
	if len(found) < 10 {
		t.Fatalf("the scan found only %d settings, so it has stopped seeing them: %v", len(found), found)
	}
	for path, where := range found {
		if !ruled[path] {
			t.Errorf("%s is compared with fixed values at %s and has no rule in Rules()", path, where)
		}
	}
}
