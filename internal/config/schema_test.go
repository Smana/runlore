// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/xeipuuv/gojsonschema"
	"gopkg.in/yaml.v3"
)

var update = flag.Bool("update", false, "rewrite the config part of the chart's values.schema.json")

const updateCommand = "go test ./internal/config -run TestSchemaIsUpToDate -update"

// spliceConfig replaces the value of properties.config, and nothing else.
func spliceConfig(t *testing.T, file, schema []byte) []byte {
	t.Helper()
	const key = "\n    \"config\": "
	start := bytes.Index(file, []byte(key))
	if start < 0 {
		t.Fatal(`values.schema.json has no "config" property`)
	}
	start += len(key)
	dec := json.NewDecoder(bytes.NewReader(file[start:]))
	var old json.RawMessage
	if err := dec.Decode(&old); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, bytes.TrimSpace(schema), "    ", "  "); err != nil {
		t.Fatal(err)
	}
	return append(append(append([]byte{}, file[:start]...), out.Bytes()...), file[start+int(dec.InputOffset()):]...)
}

func TestSchemaIsUpToDate(t *testing.T) {
	name := filepath.Join(chartDir, "values.schema.json")
	file, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	want := spliceConfig(t, file, schema)
	if *update {
		if err := os.WriteFile(name, want, 0o644); err != nil { //nolint:gosec // G306: a published chart file
			t.Fatal(err)
		}
		return
	}
	if !bytes.Equal(file, want) {
		t.Errorf("%s is out of date. Rewrite it with: %s", name, updateCommand)
	}
}

// schemaErrors validates a config against Schema() with the library Helm 3.14 uses.
func schemaErrors(t *testing.T, doc any) []string {
	t.Helper()
	schema, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	return validateJSON(t, gojsonschema.NewBytesLoader(schema), doc)
}

func validateJSON(t *testing.T, schema gojsonschema.JSONLoader, doc any) []string {
	t.Helper()
	res, err := gojsonschema.Validate(schema, gojsonschema.NewGoLoader(doc))
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	var out []string
	for _, e := range res.Errors() {
		out = append(out, e.String())
	}
	return out
}

var yamlBlock = regexp.MustCompile("(?ms)^```ya?ml[^\n]*\n(.*?)^```")

// docConfigs returns the configuration blocks of the docs: a runlore.yaml, or the `config`
// of a values file.
func docConfigs(t *testing.T) map[string]string {
	t.Helper()
	known := map[string]bool{}
	for _, f := range yamlFields(reflect.TypeFor[Config]()) {
		known[f.name] = true
	}
	out := map[string]string{}
	err := filepath.WalkDir(filepath.Join(repoRoot(t), "website", "content", "docs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") {
			return err
		}
		text, err := os.ReadFile(path) //nolint:gosec // G304: a docs page of this repository
		if err != nil {
			return err
		}
		for i, m := range yamlBlock.FindAllStringSubmatch(string(text), -1) {
			var doc map[string]any
			if yaml.Unmarshal([]byte(m[1]), &doc) != nil {
				continue
			}
			if c, ok := doc["config"].(map[string]any); ok {
				doc = c
			}
			isConfig := len(doc) > 0
			for k := range doc {
				isConfig = isConfig && known[k]
			}
			if isConfig {
				b, err := yaml.Marshal(doc)
				if err != nil {
					return err
				}
				out[filepath.Base(path)+" block "+string(rune('a'+i%26))+string(rune('a'+i/26))] = string(b)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSchemaAcceptsWhatLoads(t *testing.T) {
	docs := map[string]string{
		"durations":         "investigation: {timeout: 0, tool_timeout: 90s}\noutcome: {forget_after: 7d12h}\ncurate: {stale_after: 1h30m, sweeps: {interval: 0}}",
		"nulls":             "model: null\nlogging: {level: null}\ncatalog: {instant_recall: {rerank: null, enabled: true}}\nnotify: {silence: {windows: null}}\nsources: null",
		"announce boolean":  "notify: {thread: {announce_kb_updates: true}}",
		"announce word":     "notify: {thread: {announce_kb_updates: thread}}",
		"yaml 1.1 booleans": "telemetry: {metrics_enabled: yes}\nnotify: {thread: {announce_kb_updates: off}}",
		"scalars as text":   "model: {provider: openai, base_url: http://m, model: 4}",
		"free names":        "notify: {my_notifier: {url: x}}\nsources: {alertmanager: {}}\nmetrics: {url: http://m:1, headers: {X-Scope-OrgID: 1}}",
		"minus one":         "investigation: {max_tool_output_bytes: -1, max_tokens_per_investigation: -1}",
		"level casing":      "logging: {level: Info, format: Text}",
		"disabled blocks":   "curate: {retirement: {enabled: false, floor: 7}}\ndecision_model: {provider: other}",
	}
	for name, text := range docConfigs(t) {
		docs[name] = text
	}
	for _, name := range valuesProfiles {
		cfg, ok := readValuesProfile(t, name)["config"].(map[string]any)
		if !ok {
			t.Fatalf("%s has no config", name)
		}
		b, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		docs[name] = string(b)
	}
	loaded := 0
	for name, text := range docs {
		t.Run(name, func(t *testing.T) {
			if err := loadText(t, text); err != nil {
				// Docs show fragments that need more settings; what is ours must load.
				if !strings.Contains(name, " block ") {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			loaded++
			var doc any
			if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
				t.Fatal(err)
			}
			for _, e := range schemaErrors(t, doc) {
				t.Errorf("Load accepts it and the schema does not: %s\n%s", e, text)
			}
		})
	}
	if loaded < 30 {
		t.Errorf("only %d configs loaded, so the docs blocks are no longer read", loaded)
	}
}

func TestSchemaRefusesWhatRulesRefuse(t *testing.T) {
	for _, b := range brokenRules() {
		if len(schemaErrors(t, b.doc)) == 0 {
			t.Errorf("the schema accepts %s", b.name)
		}
	}
	for _, path := range []string{"bogus", "actions.bogus", "actions.auto.bogus", "network.hubble.bogus"} {
		if errs := schemaErrors(t, docFor(path, 1)); len(errs) == 0 || !strings.Contains(errs[0], "bogus") {
			t.Errorf("the schema on an unknown name %s: %v", path, errs)
		}
	}
}

// TestHelmRefusesAWrongValue runs the real chart: what Helm prints must name the setting.
func TestHelmRefusesAWrongValue(t *testing.T) {
	for _, row := range []struct{ values, setting string }{
		{"config: {model: {provider: antropic}}", "config.model.provider"},
		{"config: {forge: {min_confidence: 80}}", "config.forge.min_confidence"},
		{"config: {logging: {lgo_level: info}}", "lgo_level"},
		{"config: {investigation: {timeout: -1m}}", "config.investigation.timeout"},
	} {
		_, err := runChartHelm(t, row.values, "template", "runlore", chartDir)
		// Helm writes config.model.provider, and since 3.18 '/config/model/provider'.
		if err == nil || !strings.Contains(strings.ReplaceAll(err.Error(), "/", "."), row.setting) {
			t.Errorf("helm template with %s = %v, want it to name %s", row.values, err, row.setting)
		}
	}
	// A key set to null is allowed wherever it stays in the merged values.
	if _, err := runChartHelm(t, "config: {model: {provider: null}, logging: null}", "lint", chartDir); err != nil {
		t.Errorf("helm lint with nulls: %v", err)
	}
}
