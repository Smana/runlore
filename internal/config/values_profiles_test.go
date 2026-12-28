// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xeipuuv/gojsonschema"
	"gopkg.in/yaml.v3"
)

// chartDir is the packaged Helm chart, relative to this package.
const chartDir = "../../deploy/helm/runlore"

// valuesProfiles are the ready-made chart values files Getting Started's
// production tier offers as starting points, in escalating order: minimal is
// investigate + notify, standard adds the knowledge catalog / curation loop plus
// the metrics + logs evidence backends, full adds HA, persistence, a locked-down
// NetworkPolicy, the action ladder and the optional cloud / network signals.
//
// They are the copy-paste entry point for every in-cluster install — the literal
// first YAML a new operator runs — so all three are pinned here rather than left
// to rot behind the one that happened to be guarded first. Add any new profile
// to this list.
var valuesProfiles = []string{
	"values-minimal.yaml",
	"values-standard.yaml",
	"values-full.yaml",
}

// readValuesProfile decodes a whole values profile into the generic shape Helm
// itself sees (the raw values tree), failing the test if the file is missing or
// is not valid YAML.
func readValuesProfile(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(chartDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var v map[string]any
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s is not valid YAML: %v", name, err)
	}
	return v
}

// TestValuesProfilesConfigPassesStrictLoader pins every shipped values profile to
// the real config schema: the `config:` block of each file must survive the strict
// (KnownFields) loader AND Validate. The chart renders that block verbatim into the
// agent's config file, so a schema change that breaks a profile fails here instead
// of on a new user's first install.
//
// Note the shape: a values profile is NOT a runlore.yaml. Everything the agent
// reads is nested under `config:` (the chart unwraps it into the ConfigMap), while
// the sibling top-level keys — replicaCount, catalog, persistence, rbac… — are
// chart-level and never reach the loader. Only the `config:` sub-tree is fed to
// Load below; the rest is covered by TestValuesProfilesMatchChartSchema.
func TestValuesProfilesConfigPassesStrictLoader(t *testing.T) {
	for _, name := range valuesProfiles {
		t.Run(name, func(t *testing.T) {
			values := readValuesProfile(t, name)
			block, ok := values["config"].(map[string]any)
			if !ok || len(block) == 0 {
				t.Fatalf("%s carries no config block", name)
			}
			blob, err := yaml.Marshal(block)
			if err != nil {
				t.Fatalf("marshal config block: %v", err)
			}
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, blob, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			cfg, err := Load(p)
			if err != nil {
				t.Fatalf("strict Load rejected the %s config: %v", name, err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate rejected the %s config: %v", name, err)
			}
		})
	}
}

// TestValuesProfilesMatchChartSchema validates every shipped profile against the
// chart's own values.schema.json — the same file Helm enforces at install time —
// so a profile that drifts from it fails CI rather than a user's install.
func TestValuesProfilesMatchChartSchema(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.schema.json"))
	if err != nil {
		t.Fatalf("read values.schema.json: %v", err)
	}
	schema := gojsonschema.NewBytesLoader(raw)
	for _, name := range valuesProfiles {
		t.Run(name, func(t *testing.T) {
			for _, problem := range validateJSON(t, schema, readValuesProfile(t, name)) {
				t.Errorf("values.schema.json violation: %s", problem)
			}
		})
	}
}
