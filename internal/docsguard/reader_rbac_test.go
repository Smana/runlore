// SPDX-License-Identifier: Apache-2.0

package docsguard

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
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

// renderHelmChart runs `helm template` on chartDir and returns the parsed YAML documents.
// Matches internal/config/chart_render_test.go: skips locally without helm, fatal in CI.
func renderHelmChart(t *testing.T, chartDir string, extraArgs ...string) []map[string]any {
	t.Helper()
	bin, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not on PATH, and CI must render the chart")
		}
		t.Skip("helm is not installed")
	}
	args := append([]string{"template", "test-release", chartDir}, extraArgs...)
	cmd := exec.Command(bin, args...) //nolint:gosec // G204: helm with test-owned arguments
	cmd.Env = append(os.Environ(), "KUBECONFIG="+os.DevNull)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, errOut.String())
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(out.String()))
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
			APIGroups: slices.Clone(r.APIGroups),
			Resources: slices.Clone(r.Resources),
			Verbs:     slices.Clone(r.Verbs),
		}
		slices.Sort(cp.APIGroups)
		slices.Sort(cp.Resources)
		slices.Sort(cp.Verbs)
		out[i] = cp
	}
	slices.SortFunc(out, func(a, b clusterRoleRule) int {
		if c := slices.Compare(a.APIGroups, b.APIGroups); c != 0 {
			return c
		}
		if c := slices.Compare(a.Resources, b.Resources); c != 0 {
			return c
		}
		return slices.Compare(a.Verbs, b.Verbs)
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
