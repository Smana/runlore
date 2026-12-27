// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadLogs(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLimitNeedsAField(t *testing.T) {
	for name, y := range map[string]string{
		"empty field":          "investigation:\n  log_namespaces: [apps]\nlogs:\n  fields:\n    namespace_field: ' '\n",
		"dotted loki label":    "investigation:\n  log_namespaces: [apps]\nlogs:\n  provider: loki\n  fields:\n    namespace_field: k8s.namespace\n",
		"empty namespace":      "investigation:\n  log_namespaces: ['']\n",
		"pattern":              "investigation:\n  log_namespaces: ['team-*']\n",
		"not a namespace name": "investigation:\n  log_namespaces: ['a|b']\n",
	} {
		if _, err := loadLogs(t, y); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestLogNamespacesAbsentAndEmptyDiffer(t *testing.T) {
	for y, want := range map[string]bool{
		"investigation: {}\n":                     false,
		"investigation:\n  log_namespaces: []\n":  true,
		"investigation:\n  log_namespaces: [a]\n": true,
	} {
		c, err := loadLogs(t, y)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Investigation.LogNamespaces != nil; got != want {
			t.Errorf("%q: limited=%v, want %v", y, got, want)
		}
	}
}
