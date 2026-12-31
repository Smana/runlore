// SPDX-License-Identifier: Apache-2.0

package docsguard

import (
	"bytes"
	"errors"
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

const (
	mainChartDir   = "../../deploy/helm/runlore"
	readerChartDir = "../../deploy/helm/runlore-reader"
)

// runHelmChart runs `helm template` on chartDir with valuesYAML overlaid on the
// chart's defaults. Matches internal/config/chart_render_test.go: skips locally
// without helm, fatal in CI.
func runHelmChart(t *testing.T, chartDir, valuesYAML string, extraArgs ...string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not on PATH, and CI must render the chart")
		}
		t.Skip("helm is not installed")
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, []byte(valuesYAML), 0o600); err != nil {
		t.Fatalf("write values: %v", err)
	}
	args := append([]string{"template", "test-release", chartDir}, extraArgs...)
	args = append(args, "-f", f)
	cmd := exec.Command(bin, args...) //nolint:gosec // G204: helm with test-owned arguments
	cmd.Env = append(os.Environ(), "KUBECONFIG="+os.DevNull)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.String(), errors.New(errOut.String())
	}
	return out.String(), nil
}

// renderHelmChartWithValues renders chartDir with valuesYAML overlaid and decodes
// all YAML documents.
func renderHelmChartWithValues(t *testing.T, chartDir, valuesYAML string, extraArgs ...string) []map[string]any {
	t.Helper()
	out, err := runHelmChart(t, chartDir, valuesYAML, extraArgs...)
	if err != nil {
		t.Fatalf("helm template %s: %v", chartDir, err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatalf("rendered chart %s is not valid YAML: %v", chartDir, err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

// renderHelmChart runs `helm template` on chartDir and returns the parsed YAML documents.
func renderHelmChart(t *testing.T, chartDir string, extraArgs ...string) []map[string]any {
	t.Helper()
	return renderHelmChartWithValues(t, chartDir, "", extraArgs...)
}

func docsOfKind(docs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, d := range docs {
		if d["kind"] == kind {
			out = append(out, d)
		}
	}
	return out
}

func extractClusterRoleRules(t *testing.T, docs []map[string]any, chartDir string) []clusterRoleRule {
	t.Helper()
	crs := docsOfKind(docs, "ClusterRole")
	if len(crs) != 1 {
		t.Fatalf("%s rendered %d ClusterRole documents, want 1", chartDir, len(crs))
	}
	raw, err := yaml.Marshal(crs[0])
	if err != nil {
		t.Fatalf("marshal ClusterRole from %s: %v", chartDir, err)
	}
	var cr clusterRoleDoc
	if err := yaml.Unmarshal(raw, &cr); err != nil {
		t.Fatalf("unmarshal ClusterRole from %s: %v", chartDir, err)
	}
	if len(cr.Rules) == 0 {
		t.Fatalf("%s ClusterRole has no rules", chartDir)
	}
	return cr.Rules
}

func normalizeRules(rules []clusterRoleRule) []clusterRoleRule {
	out := make([]clusterRoleRule, len(rules))
	for i, r := range rules {
		cp := clusterRoleRule{
			APIGroups:     slices.Clone(r.APIGroups),
			Resources:     slices.Clone(r.Resources),
			Verbs:         slices.Clone(r.Verbs),
			ResourceNames: slices.Clone(r.ResourceNames),
		}
		slices.Sort(cp.APIGroups)
		slices.Sort(cp.Resources)
		slices.Sort(cp.Verbs)
		slices.Sort(cp.ResourceNames)
		out[i] = cp
	}
	slices.SortFunc(out, func(a, b clusterRoleRule) int {
		if c := slices.Compare(a.APIGroups, b.APIGroups); c != 0 {
			return c
		}
		if c := slices.Compare(a.Resources, b.Resources); c != 0 {
			return c
		}
		if c := slices.Compare(a.Verbs, b.Verbs); c != 0 {
			return c
		}
		return slices.Compare(a.ResourceNames, b.ResourceNames)
	})
	return out
}

// TestReaderRulesEqualMainRules pins that the rendered default ClusterRole of
// deploy/helm/runlore-reader has the exact same rules (static rules + default
// resourceSpecRules) as deploy/helm/runlore.
func TestReaderRulesEqualMainRules(t *testing.T) {
	mainRules := normalizeRules(extractClusterRoleRules(t, renderHelmChart(t, mainChartDir), mainChartDir))
	readerRules := normalizeRules(extractClusterRoleRules(t, renderHelmChart(t, readerChartDir), readerChartDir))
	if !reflect.DeepEqual(mainRules, readerRules) {
		t.Errorf("rendered default ClusterRole rules differ between %s and %s:\nmain:   %+v\nreader: %+v",
			mainChartDir, readerChartDir, mainRules, readerRules)
	}
}

// TestReaderGrantsNoSecretsOrConfigMaps pins that neither chart's default ClusterRole
// grants access to secrets, configmaps, or a resource wildcard.
func TestReaderGrantsNoSecretsOrConfigMaps(t *testing.T) {
	forbidden := []string{"secrets", "configmaps", "*"}
	for _, dir := range []string{mainChartDir, readerChartDir} {
		rules := extractClusterRoleRules(t, renderHelmChart(t, dir), dir)
		for _, r := range rules {
			for _, res := range r.Resources {
				if slices.Contains(forbidden, res) {
					t.Errorf("%s default ClusterRole must not grant resource %q (rule: %+v)", dir, res, r)
				}
			}
		}
	}
}

// TestReaderPodLogsAreNamespaced verifies that pod-log access renders as a namespaced
// Role + RoleBinding in flux-system granting get and list on pods and pods/log.
func TestReaderPodLogsAreNamespaced(t *testing.T) {
	docs := renderHelmChart(t, readerChartDir, "--set", "skipMissingPodLogNamespaces=false")
	roles := docsOfKind(docs, "Role")
	bindings := docsOfKind(docs, "RoleBinding")
	if len(roles) != 1 {
		t.Fatalf("want 1 Role, got %d", len(roles))
	}
	if len(bindings) != 1 {
		t.Fatalf("want 1 RoleBinding, got %d", len(bindings))
	}
	roleMeta, _ := roles[0]["metadata"].(map[string]any)
	if ns, _ := roleMeta["namespace"].(string); ns != "flux-system" {
		t.Errorf("Role namespace = %q, want %q", ns, "flux-system")
	}
	bindingMeta, _ := bindings[0]["metadata"].(map[string]any)
	if ns, _ := bindingMeta["namespace"].(string); ns != "flux-system" {
		t.Errorf("RoleBinding namespace = %q, want %q", ns, "flux-system")
	}

	raw, err := yaml.Marshal(roles[0])
	if err != nil {
		t.Fatalf("marshal Role: %v", err)
	}
	var roleDoc clusterRoleDoc
	if err := yaml.Unmarshal(raw, &roleDoc); err != nil {
		t.Fatalf("unmarshal Role: %v", err)
	}
	want := []clusterRoleRule{{
		APIGroups: []string{""},
		Resources: []string{"pods", "pods/log"},
		Verbs:     []string{"get", "list"},
	}}
	if !reflect.DeepEqual(normalizeRules(roleDoc.Rules), normalizeRules(want)) {
		t.Errorf("pod-log Role rules = %+v, want %+v", roleDoc.Rules, want)
	}
}

// TestReaderServiceAccountWithoutTokenSecret pins the ServiceAccount and token Secret
// gating: serviceAccount.create=true with tokenSecret.create=false renders no Secret;
// enabling both renders a kubernetes.io/service-account-token Secret referencing the SA.
func TestReaderServiceAccountWithoutTokenSecret(t *testing.T) {
	t.Run("serviceAccount without tokenSecret", func(t *testing.T) {
		docs := renderHelmChart(t, readerChartDir,
			"--set", "serviceAccount.create=true",
			"--set", "tokenSecret.create=false",
		)
		if got := len(docsOfKind(docs, "ServiceAccount")); got != 1 {
			t.Errorf("want 1 ServiceAccount, got %d", got)
		}
		if got := len(docsOfKind(docs, "Secret")); got != 0 {
			t.Errorf("want 0 Secrets when tokenSecret.create=false, got %d", got)
		}
	})

	t.Run("serviceAccount with tokenSecret", func(t *testing.T) {
		docs := renderHelmChart(t, readerChartDir,
			"--set", "serviceAccount.create=true",
			"--set", "tokenSecret.create=true",
		)
		if got := len(docsOfKind(docs, "ServiceAccount")); got != 1 {
			t.Errorf("want 1 ServiceAccount, got %d", got)
		}
		secrets := docsOfKind(docs, "Secret")
		if len(secrets) != 1 {
			t.Fatalf("want 1 Secret when tokenSecret.create=true, got %d", len(secrets))
		}
		if typ, _ := secrets[0]["type"].(string); typ != "kubernetes.io/service-account-token" {
			t.Errorf("Secret type = %q, want %q", typ, "kubernetes.io/service-account-token")
		}
		meta, _ := secrets[0]["metadata"].(map[string]any)
		ann, _ := meta["annotations"].(map[string]any)
		if sa, _ := ann["kubernetes.io/service-account.name"].(string); sa != "runlore-reader" {
			t.Errorf("Secret annotation kubernetes.io/service-account.name = %q, want %q", sa, "runlore-reader")
		}
	})
}

func TestReaderExtraResourceSpecRules(t *testing.T) {
	const (
		staticRuleCount      = 10
		defaultSpecRuleCount = 10
		defaultTotalRules    = staticRuleCount + defaultSpecRuleCount
	)

	defaultRules := extractClusterRoleRules(t, renderHelmChartWithValues(t, readerChartDir, ""), readerChartDir)
	if len(defaultRules) != defaultTotalRules {
		t.Fatalf("default reader ClusterRole rule count = %d, want %d (%d static + %d default resourceSpecRules)",
			len(defaultRules), defaultTotalRules, staticRuleCount, defaultSpecRuleCount)
	}

	wantExtra := []clusterRoleRule{
		{
			APIGroups: []string{"postgresql.cnpg.io"},
			Resources: []string{"clusters"},
			Verbs:     []string{"get", "list", "watch"},
		},
		{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			Verbs:         []string{"get"},
			ResourceNames: []string{"cluster-metadata"},
		},
	}

	const extraValues = `
extraResourceSpecRules:
  - apiGroups: ["postgresql.cnpg.io"]
    resources: ["clusters"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["configmaps"]
    resourceNames: ["cluster-metadata"]
    verbs: ["get"]
`

	t.Run("appends extra rules after defaults preserving order", func(t *testing.T) {
		got := extractClusterRoleRules(t, renderHelmChartWithValues(t, readerChartDir, extraValues), readerChartDir)
		if wantLen := len(defaultRules) + len(wantExtra); len(got) != wantLen {
			t.Fatalf("reader ClusterRole rule count = %d, want %d", len(got), wantLen)
		}
		if !reflect.DeepEqual(got[:len(defaultRules)], defaultRules) {
			t.Errorf("default rule prefix changed:\ngot:  %+v\nwant: %+v", got[:len(defaultRules)], defaultRules)
		}
		if !reflect.DeepEqual(got[len(defaultRules):], wantExtra) {
			t.Errorf("trailing extra rules mismatch:\ngot:  %+v\nwant: %+v", got[len(defaultRules):], wantExtra)
		}
	})

	t.Run("empty resourceSpecRules with non-empty extraResourceSpecRules", func(t *testing.T) {
		values := "resourceSpecRules: []\n" + extraValues
		got := extractClusterRoleRules(t, renderHelmChartWithValues(t, readerChartDir, values), readerChartDir)
		if wantLen := staticRuleCount + len(wantExtra); len(got) != wantLen {
			t.Fatalf("reader ClusterRole rule count = %d, want %d (%d static + %d extra)",
				len(got), wantLen, staticRuleCount, len(wantExtra))
		}
		if !reflect.DeepEqual(got[:staticRuleCount], defaultRules[:staticRuleCount]) {
			t.Errorf("static rule prefix mismatch:\ngot:  %+v\nwant: %+v",
				got[:staticRuleCount], defaultRules[:staticRuleCount])
		}
		if !reflect.DeepEqual(got[staticRuleCount:], wantExtra) {
			t.Errorf("trailing extra rules mismatch:\ngot:  %+v\nwant: %+v", got[staticRuleCount:], wantExtra)
		}
	})

	for _, tc := range []struct {
		name   string
		values string
	}{
		{
			name:   "explicit empty extraResourceSpecRules matches default",
			values: "extraResourceSpecRules: []\n",
		},
		{
			name:   "explicit null extraResourceSpecRules matches default",
			values: "extraResourceSpecRules: null\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractClusterRoleRules(t, renderHelmChartWithValues(t, readerChartDir, tc.values), readerChartDir)
			if !reflect.DeepEqual(got, defaultRules) {
				t.Errorf("reader ClusterRole rules differ from default:\ngot:  %+v\nwant: %+v", got, defaultRules)
			}
		})
	}

	t.Run("accepts real-world secret-adjacent CRDs and matches main chart", func(t *testing.T) {
		readerValues := `
extraResourceSpecRules:
  - apiGroups: ["external-secrets.io"]
    resources: ["externalsecrets", "secretstores", "clustersecretstores"]
    verbs: ["get", "list"]
  - apiGroups: ["bitnami.com"]
    resources: ["sealedsecrets"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["apps"]
    resources: ["deployments/status"]
    verbs: ["get"]
`
		mainValues := `
rbac:
  extraResourceSpecRules:
    - apiGroups: ["external-secrets.io"]
      resources: ["externalsecrets", "secretstores", "clustersecretstores"]
      verbs: ["get", "list"]
    - apiGroups: ["bitnami.com"]
      resources: ["sealedsecrets"]
      verbs: ["get", "list", "watch"]
    - apiGroups: ["apps"]
      resources: ["deployments/status"]
      verbs: ["get"]
`
		readerRules := extractClusterRoleRules(t, renderHelmChartWithValues(t, readerChartDir, readerValues), readerChartDir)
		mainRules := extractClusterRoleRules(t, renderHelmChartWithValues(t, mainChartDir, mainValues), mainChartDir)
		if !reflect.DeepEqual(readerRules, mainRules) {
			t.Errorf("rendered ClusterRole rules with extraResourceSpecRules differ between %s and %s:\nmain:   %+v\nreader: %+v",
				mainChartDir, readerChartDir, mainRules, readerRules)
		}
	})
}

func TestReaderExtraResourceSpecRulesSchemaRejections(t *testing.T) {
	tests := []struct {
		name   string
		values string
	}{
		{
			name:   "extra verb create",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"create\"]\n",
		},
		{
			name:   "extra verb update",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"update\"]\n",
		},
		{
			name:   "extra verb patch",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"patch\"]\n",
		},
		{
			name:   "extra verb delete",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"delete\"]\n",
		},
		{
			name:   "extra verb wildcard",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"*\"]\n",
		},
		{
			name:   "extra mixed verb get and patch",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"get\", \"patch\"]\n",
		},
		{
			name:   "extra resource wildcard",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"*\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource wildcard subresource all",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"*/*\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource wildcard prefix subresource",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"*/status\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource pods wildcard subresource",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"pods/*\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource padded wildcard",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\" * \"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"secrets\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets uppercase",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"SECRETS\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets subresource",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"secrets/status\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets wildcard subresource",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"secrets/*\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource padded secrets",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\" secrets \"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource whitespace only",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"   \"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra mixed resource widgets and secrets",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"widgets\", \"secrets\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource empty string",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra empty verbs",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: []\n",
		},
		{
			name:   "extra empty resources",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: []\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra apiGroup wildcard",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"*\"]\n    resources: [\"widgets\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra empty apiGroups",
			values: "extraResourceSpecRules:\n  - apiGroups: []\n    resources: [\"widgets\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "extra missing required verbs",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n",
		},
		{
			name:   "extra unknown field nonResourceURLs",
			values: "extraResourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"get\"]\n    nonResourceURLs: [\"/metrics\"]\n",
		},
		{
			name:   "resourceSpecRules resource secrets",
			values: "resourceSpecRules:\n  - apiGroups: [\"\"]\n    resources: [\"secrets\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "resourceSpecRules resource wildcard",
			values: "resourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"*\"]\n    verbs: [\"get\"]\n",
		},
		{
			name:   "resourceSpecRules verb patch",
			values: "resourceSpecRules:\n  - apiGroups: [\"example.com\"]\n    resources: [\"widgets\"]\n    verbs: [\"patch\"]\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := runHelmChart(t, readerChartDir, tc.values); err == nil {
				t.Errorf("helm template succeeded for %s, want schema validation error", tc.name)
			}
		})
	}
}

// TestValuesResourceSpecRulesStrictParity directly parses values.yaml in both charts
// (no helm binary required) and asserts that default resourceSpecRules are strictly
// identical in order and content, and both charts default extraResourceSpecRules to empty.
func TestValuesResourceSpecRulesStrictParity(t *testing.T) {
	mainPath := filepath.Join(mainChartDir, "values.yaml")
	mainRaw, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read %s: %v", mainPath, err)
	}
	var mainValues struct {
		RBAC struct {
			ResourceSpecRules      []clusterRoleRule `yaml:"resourceSpecRules"`
			ExtraResourceSpecRules []clusterRoleRule `yaml:"extraResourceSpecRules"`
		} `yaml:"rbac"`
	}
	if err := yaml.Unmarshal(mainRaw, &mainValues); err != nil {
		t.Fatalf("unmarshal %s: %v", mainPath, err)
	}

	readerPath := filepath.Join(readerChartDir, "values.yaml")
	readerRaw, err := os.ReadFile(readerPath)
	if err != nil {
		t.Fatalf("read %s: %v", readerPath, err)
	}
	var readerValues struct {
		ResourceSpecRules      []clusterRoleRule `yaml:"resourceSpecRules"`
		ExtraResourceSpecRules []clusterRoleRule `yaml:"extraResourceSpecRules"`
	}
	if err := yaml.Unmarshal(readerRaw, &readerValues); err != nil {
		t.Fatalf("unmarshal %s: %v", readerPath, err)
	}

	if len(mainValues.RBAC.ResourceSpecRules) == 0 {
		t.Fatalf("%s rbac.resourceSpecRules is empty", mainPath)
	}
	if !reflect.DeepEqual(mainValues.RBAC.ResourceSpecRules, readerValues.ResourceSpecRules) {
		t.Errorf("default resourceSpecRules differ between %s and %s:\nmain:   %+v\nreader: %+v",
			mainPath, readerPath, mainValues.RBAC.ResourceSpecRules, readerValues.ResourceSpecRules)
	}
	if len(mainValues.RBAC.ExtraResourceSpecRules) != 0 {
		t.Errorf("%s rbac.extraResourceSpecRules must default to empty, got %+v",
			mainPath, mainValues.RBAC.ExtraResourceSpecRules)
	}
	if len(readerValues.ExtraResourceSpecRules) != 0 {
		t.Errorf("%s extraResourceSpecRules must default to empty, got %+v",
			readerPath, readerValues.ExtraResourceSpecRules)
	}
}
