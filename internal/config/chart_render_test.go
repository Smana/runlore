// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// runChartHelm runs helm on the chart with values laid over its defaults. The
// tests skip without helm, except in CI, where a skip would hide a broken chart.
func runChartHelm(t *testing.T, values string, args ...string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not on PATH, and CI must render the chart")
		}
		t.Skip("helm is not installed")
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
		t.Fatalf("write values: %v", err)
	}
	cmd := exec.Command(bin, append(args, "-f", f)...) //nolint:gosec // G204: helm with test-owned arguments
	// Never the developer's cluster: rendering needs none.
	cmd.Env = append(os.Environ(), "KUBECONFIG="+os.DevNull)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.String(), errors.New(errOut.String())
	}
	return out.String(), nil
}

// renderChart returns the rendered manifests, one map per document.
func renderChart(t *testing.T, values string) []map[string]any {
	t.Helper()
	out, err := runChartHelm(t, values, "template", "runlore", chartDir)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatalf("rendered chart is not YAML: %v", err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

// renderNotes returns the install notes. `helm template` leaves them out and
// `helm install --dry-run` wants a cluster, so a copy of the chart renders them
// as a manifest.
func renderNotes(t *testing.T, values string) string {
	t.Helper()
	chart := t.TempDir()
	if err := os.CopyFS(chart, os.DirFS(chartDir)); err != nil {
		t.Fatalf("copy chart: %v", err)
	}
	notes, err := os.ReadFile(filepath.Join(chart, "templates", "NOTES.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"_notes.tpl": `{{- define "test.notes" -}}` + string(notes) + `{{- end -}}`,
		"notes.yaml": `notes: {{ include "test.notes" . | toJson }}`,
	} {
		if err := os.WriteFile(filepath.Join(chart, "templates", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runChartHelm(t, values, "template", "runlore", chart, "--namespace", "runlore", "--show-only", "templates/notes.yaml")
	if err != nil {
		t.Fatalf("helm template NOTES: %v", err)
	}
	var doc struct{ Notes string }
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil || doc.Notes == "" {
		t.Fatalf("no notes in %q: %v", out, err)
	}
	return doc.Notes
}

func ofKind(docs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, d := range docs {
		if d["kind"] == kind {
			out = append(out, d)
		}
	}
	return out
}

// openPorts lists the TCP ports the network rule opens to any destination.
func openPorts(t *testing.T, docs []map[string]any) []int {
	t.Helper()
	policies := ofKind(docs, "NetworkPolicy")
	if len(policies) != 1 {
		t.Fatalf("want one NetworkPolicy, got %d", len(policies))
	}
	var ports []int
	egress, _ := policies[0]["spec"].(map[string]any)["egress"].([]any)
	for _, r := range egress {
		rule := r.(map[string]any)
		if _, scoped := rule["to"]; scoped {
			continue
		}
		list, _ := rule["ports"].([]any)
		for _, p := range list {
			if port := p.(map[string]any); port["protocol"] == "TCP" {
				ports = append(ports, port["port"].(int))
			}
		}
	}
	slices.Sort(ports)
	return ports
}

// The kinds of address a setting takes; they differ in what a missing port means.
const (
	urlAddress  = "url"  // scheme://host[:port]
	grpcAddress = "grpc" // host[:port]
	gitAddress  = "git"  // a URL, or user@host:path
	repoAddress = "repo" // a host[:port]/org/repo pattern
)

// chartAddressSettings are the settings whose ports the chart opens. A setting
// listed here is rendered by TestPortsFollowTheConfig, so "read" is proven.
var chartAddressSettings = map[string]string{
	"model.base_url":                          urlAddress,
	"model.verify.base_url":                   urlAddress,
	"model.chat.base_url":                     urlAddress,
	"model.embeddings.base_url":               urlAddress,
	"decision_model.base_url":                 urlAddress,
	"metrics.url":                             urlAddress,
	"logs.url":                                urlAddress,
	"network.url":                             grpcAddress,
	"network.hubble.url":                      grpcAddress,
	"sources.alertmanager.url":                urlAddress,
	"factory.url":                             urlAddress,
	"factory.token_url":                       urlAddress,
	"factory.verify.alertmanager_url":         urlAddress,
	"notify.matrix.homeserver":                urlAddress,
	"forge.github_api_url":                    urlAddress,
	"forge.gitlab.base_url":                   urlAddress,
	"gitops.clone.github_app.api_url":         urlAddress,
	"actions.revert_pr.forge.github_api_url":  urlAddress,
	"actions.revert_pr.forge.gitlab.base_url": urlAddress,
	"catalog.git.url":                         gitAddress,
	"catalog.commons.url":                     gitAddress,
	"mcp.servers.*.url":                       urlAddress,
	"clusters.registry.*.server":              urlAddress,
	"clusters.registry.*.proxy_url":           urlAddress,
	"source_repos.allow":                      repoAddress,
}

// addressesNotRead are the address settings the chart opens nothing for, and why.
var addressesNotRead = map[string]string{
	"forge.git_host":                          "a bare host name, always cloned over 443",
	"gitops.clone.github_app.git_host":        "a bare host name, always cloned over 443",
	"actions.revert_pr.forge.gitlab.git_host": "a bare host name, always cloned over 443",
	"notify.slack.webhook_url_env":            "the address is in an environment variable, which the chart cannot read",
	"notify.webhook.url_env":                  "the address is in an environment variable, which the chart cannot read",
	"notify.templated.*.url_env":              "the address is in an environment variable, which the chart cannot read",
	"telemetry.otlp_endpoint":                 "nothing reads it",
}

// configWith builds values that set one config path: "*" is a list of one.
func configWith(path, value string) string {
	var v any = value
	if path == "source_repos.allow" {
		v = []any{value}
	}
	segs := strings.Split(path, ".")
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i] == "*" {
			v = []any{v}
			continue
		}
		v = map[string]any{segs[i]: v}
	}
	cfg := v.(map[string]any)
	if path == "catalog.commons.url" {
		cfg["catalog"].(map[string]any)["commons"].(map[string]any)["dir"] = "/var/lib/runlore/commons"
	}
	if strings.HasPrefix(path, "clusters.registry.*.") {
		entry := cfg["clusters"].(map[string]any)["registry"].([]any)[0].(map[string]any)
		entry["name"] = "prod-a"
		entry["environment"] = "production"
		entry["auth"] = map[string]any{"type": "eks"}
		if path == "clusters.registry.*.proxy_url" {
			entry["server"] = "https://a.example.net"
		}
	}
	b, err := yaml.Marshal(map[string]any{"config": cfg})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestPortsFollowTheConfig(t *testing.T) {
	forms := map[string]map[string]int{ // address → port opened besides 443 and 6443; 0 for none
		urlAddress: {
			"http://svc.monitoring.svc:8429/api":   8429,
			"http://svc.monitoring.svc":            80,
			"https://api.example.com/v1":           0,
			"https://api.example.com:443":          0,
			"https://api.example.com:6443":         0,
			"https://bot:s3cr3t@host.example:8443": 8443,
			"http://[fd00::1]:9093":                9093,
		},
		grpcAddress: {"hubble-relay.kube-system:80": 80, "relay.example.com": 0, "dns:///relay:4245": 4245},
		gitAddress: {
			"https://git.example.com/org/kb":        0,
			"http://gitea.svc:3000/org/kb":          3000,
			"git@git.example.com:org/kb.git":        22,
			"ssh://git@git.example.com:2222/org/kb": 2222,
		},
		repoAddress: {"github.com/acme/*": 0, "git.example.com:8443/acme/*": 8443},
	}
	for path, kind := range chartAddressSettings {
		for addr, extra := range forms[kind] {
			t.Run(path+"="+addr, func(t *testing.T) {
				want := []int{443, 6443}
				if extra != 0 {
					want = append(want, extra)
					slices.Sort(want)
				}
				if got := openPorts(t, renderChart(t, configWith(path, addr))); !slices.Equal(got, want) {
					t.Errorf("open ports = %v, want %v", got, want)
				}
			})
		}
	}

	t.Run("a shared port appears once", func(t *testing.T) {
		got := openPorts(t, renderChart(t, "config:\n  metrics: {url: 'http://a:9000'}\n  logs: {url: 'http://b:9000'}\n"))
		if want := []int{443, 6443, 9000}; !slices.Equal(got, want) {
			t.Errorf("open ports = %v, want %v", got, want)
		}
	})
}

func TestRegistryPortsOpenInPermissiveMode(t *testing.T) {
	values := `
config:
  clusters:
    registry:
      - name: prod-a
        environment: production
        server: https://a.example.net
        auth: {type: eks}
      - name: prod-b
        environment: production
        server: https://b.example.net:6443
        proxy_url: http://proxy.example.net:3128
        auth: {type: eks}
      - name: prod-c
        environment: staging
        server: https://c.example.net
        proxy_url: socks5://socks.example.net
        auth: {type: eks}
`
	got := openPorts(t, renderChart(t, values))
	want := []int{443, 1080, 3128, 6443}
	if !slices.Equal(got, want) {
		t.Errorf("open ports = %v, want %v", got, want)
	}
}

// An address the chart cannot read opens nothing and is named, never printed:
// it can hold a credential.
func TestUnreadableAddressIsNamedNotPrinted(t *testing.T) {
	for _, addr := range []string{"vm-s3cr3t:8429", "http://user:8429/s3cr3t@host", "http://s3cr3t:99999", "ftp://s3cr3t"} {
		values := configWith("metrics.url", addr)
		if got := openPorts(t, renderChart(t, values)); !slices.Equal(got, []int{443, 6443}) {
			t.Errorf("%q: open ports = %v, want only 443 and 6443", addr, got)
		}
		notes := renderNotes(t, values)
		if !strings.Contains(notes, "metrics.url") {
			t.Errorf("%q: the notes do not name metrics.url:\n%s", addr, notes)
		}
		if strings.Contains(notes, "s3cr3t") {
			t.Errorf("%q: the notes print the address:\n%s", addr, notes)
		}
	}

	values := configWith("metrics.url", "https://bot:s3cr3t@vm.example:8443")
	policy, err := yaml.Marshal(ofKind(renderChart(t, values), "NetworkPolicy"))
	if err != nil {
		t.Fatal(err)
	}
	if out := string(policy) + renderNotes(t, values); strings.Contains(out, "s3cr3t") {
		t.Errorf("a credential in an address reached the policy or the notes:\n%s", out)
	}
}

func TestStrictOpensNothing(t *testing.T) {
	values := `
networkPolicy:
  strict: true
  extraEgress:
    - ports: [{protocol: TCP, port: 9428}]
config:
  metrics: {url: 'http://vm.svc:8429'}
  logs: {url: 'http://vl.svc:9428'}
  notify: {webhook: {url_env: HOOK}}
  clusters:
    registry:
      - name: prod-a
        environment: production
        server: https://a.example.net
        auth: {type: eks}
      - name: prod-b
        environment: production
        server: https://b.example.net:6443
        proxy_url: http://proxy.example.net:3128
        auth: {type: eks}
`
	var open []int
	for _, p := range openPorts(t, renderChart(t, values)) {
		if p != 9428 { // the operator's own extraEgress rule
			open = append(open, p)
		}
	}
	if len(open) != 0 {
		t.Errorf("strict mode opens %v to any destination", open)
	}
	notes := renderNotes(t, values)
	for _, want := range []string{
		"8429 (metrics.url) — no extraEgress rule names this port",
		"9428 (logs.url)\n",
		"networkPolicy.extraEgress",
		"notify.webhook.url_env",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
}

// The policy is checked after the Service is resolved, so the port in the address
// is not always the one to open.
func TestHubbleRelayServicePortIsExplained(t *testing.T) {
	values := configWith("network.hubble.url", "hubble-relay.kube-system:80")
	if notes := renderNotes(t, values); !strings.Contains(notes, "4245") {
		t.Errorf("notes do not mention Hubble Relay's pod port:\n%s", notes)
	}
	strict := values + "networkPolicy: {strict: true, extraEgress: [{ports: [{protocol: TCP, port: 4245}]}]}\n"
	if notes := renderNotes(t, strict); strings.Contains(notes, "no extraEgress rule") {
		t.Errorf("4245 is allowed, yet the notes report a missing port:\n%s", notes)
	}
}

func TestEveryAddressIsConsidered(t *testing.T) {
	addressName := regexp.MustCompile(`(^|_)(url|url_env|endpoint|homeserver|host|addr|address|allow|server)$`)
	var found []string
	var walk func(typ reflect.Type, prefix string)
	walk = func(typ reflect.Type, prefix string) {
		// A source's block is kept as a yaml.Node, a type that contains itself.
		if typ == reflect.TypeFor[yaml.Node]() {
			return
		}
		switch typ.Kind() {
		case reflect.Pointer:
			walk(typ.Elem(), prefix)
		case reflect.Slice, reflect.Map:
			walk(typ.Elem(), prefix+"*.")
		case reflect.Struct:
			for i := range typ.NumField() {
				f := typ.Field(i)
				name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
				if !f.IsExported() || name == "-" {
					continue
				}
				if strings.Contains(opts, "inline") {
					walk(f.Type, prefix)
					continue
				}
				// source_repos.allow is a list of addresses; actions.allow is a block.
				leaf := f.Type.Kind() == reflect.String || (f.Type.Kind() == reflect.Slice && f.Type.Elem().Kind() == reflect.String)
				if leaf && addressName.MatchString(name) {
					found = append(found, prefix+name)
					continue
				}
				walk(f.Type, prefix+name+".")
			}
		}
	}
	walk(reflect.TypeFor[Config](), "")
	// A source's block is decoded late, so Config's type does not reach it.
	walk(reflect.TypeFor[AlertmanagerSource](), "sources.alertmanager.")

	for _, path := range found {
		if _, read := chartAddressSettings[path]; read {
			continue
		}
		if _, listed := addressesNotRead[path]; listed {
			continue
		}
		t.Errorf("address setting %q: read it in the chart (runlore.addresses) and add it to "+
			"chartAddressSettings, or list it in addressesNotRead with the reason", path)
	}
	for _, path := range []string{"metrics.url", "mcp.servers.*.url", "sources.alertmanager.url"} {
		if !slices.Contains(found, path) {
			t.Errorf("the walk no longer finds %q (found %v)", path, found)
		}
	}
}

func TestStandardProfileReachesItsBackends(t *testing.T) {
	values, err := os.ReadFile(filepath.Join(chartDir, "values-standard.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := openPorts(t, renderChart(t, string(values)))
	for _, p := range []int{8429, 9428} {
		if !slices.Contains(got, p) {
			t.Errorf("port %d is closed: open ports = %v", p, got)
		}
	}
}

func TestVolumeIsKept(t *testing.T) {
	claims := ofKind(renderChart(t, "persistence: {enabled: true}\n"), "PersistentVolumeClaim")
	if len(claims) != 1 {
		t.Fatalf("want one PVC, got %d", len(claims))
	}
	annotations, _ := claims[0]["metadata"].(map[string]any)["annotations"].(map[string]any)
	if annotations["helm.sh/resource-policy"] != "keep" {
		t.Errorf("annotations = %v, want helm.sh/resource-policy: keep", annotations)
	}
}

func TestVolumeIsWritable(t *testing.T) {
	for values, want := range map[string]any{
		"":                                      65532,
		"podSecurityContext: {fsGroup: null}\n": nil, // OpenShift assigns its own
	} {
		for _, kind := range []string{"Deployment", "StatefulSet"} {
			workloads := ofKind(renderChart(t, values+"workloadKind: "+kind+"\n"), kind)
			if len(workloads) != 1 {
				t.Fatalf("want one %s, got %d", kind, len(workloads))
			}
			spec := workloads[0]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			sc, _ := spec["securityContext"].(map[string]any)
			if sc["fsGroup"] != want {
				t.Errorf("%s with %q: fsGroup = %v, want %v", kind, values, sc["fsGroup"], want)
			}
			if sc["runAsNonRoot"] != true {
				t.Errorf("%s: runAsNonRoot was lost: %v", kind, sc)
			}
		}
	}
}

func TestCronJobIsRefused(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		values := "curate: {cronjob: {enabled: " + strconv.FormatBool(enabled) + "}}\n"
		out, err := runChartHelm(t, values, "template", "runlore", chartDir)
		if enabled {
			if err == nil || !strings.Contains(err.Error(), "config.curate.sweeps") {
				t.Errorf("enabled: want an error naming config.curate.sweeps, got %v", err)
			}
			continue
		}
		if err != nil {
			t.Errorf("disabled must render: %v", err)
		}
		if strings.Contains(out, "kind: CronJob\n") {
			t.Error("the chart still renders a CronJob")
		}
	}
}

// Every credential the full profile names must be in the Secret recipe at its top:
// a missing one disables the feature that needs it.
func TestFullProfileSlack(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(chartDir, "values-full.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				if s, ok := child.(string); ok && strings.HasSuffix(k, "_env") {
					names = append(names, s)
				}
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(readValuesProfile(t, "values-full.yaml")["config"])
	if !slices.Contains(names, "SLACK_SIGNING_SECRET") {
		t.Fatalf("the walk found no signing secret in %v", names)
	}
	for _, name := range names {
		if !regexp.MustCompile(`(?m)^#\s+--from-(literal|file)=` + name + `=`).Match(raw) {
			t.Errorf("%s is used by the profile and missing from its `kubectl create secret` recipe", name)
		}
	}
}

// renderedRunloreConfig extracts and decodes data["runlore.yaml"] from the
// rendered ConfigMap manifest, returning both the raw YAML and decoded map.
func renderedRunloreConfig(t *testing.T, docs []map[string]any) (string, map[string]any) {
	t.Helper()
	cms := ofKind(docs, "ConfigMap")
	if len(cms) != 1 {
		t.Fatalf("want one ConfigMap, got %d", len(cms))
	}
	data, _ := cms[0]["data"].(map[string]any)
	raw, _ := data["runlore.yaml"].(string)
	if raw == "" {
		t.Fatal("ConfigMap data[runlore.yaml] is empty")
	}
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("ConfigMap runlore.yaml is not valid YAML: %v\n%s", err, raw)
	}
	return raw, cfg
}

// renderedMirrorDir reads config.gitops.mirror.dir from a decoded runlore.yaml
// map, reporting whether the dir key was present at all.
func renderedMirrorDir(cfg map[string]any) (string, bool) {
	gitops, _ := cfg["gitops"].(map[string]any)
	mirror, _ := gitops["mirror"].(map[string]any)
	v, ok := mirror["dir"]
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return s, true
}

func TestMirrorDirDefaultsToPVC(t *testing.T) {
	tests := []struct {
		name    string
		values  string
		wantDir string
		wantSet bool
		wantEng string
		wantMax int
	}{
		{
			name:    "persistence enabled default mountPath",
			values:  "persistence: {enabled: true}\n",
			wantDir: "/var/lib/runlore/catalog/.mirrors",
			wantSet: true,
		},
		{
			name:    "persistence enabled custom mountPath",
			values:  "persistence: {enabled: true}\ncatalog: {mountPath: /data/kb}\n",
			wantDir: "/data/kb/.mirrors",
			wantSet: true,
		},
		{
			name:    "persistence enabled custom mountPath with trailing slash",
			values:  "persistence: {enabled: true}\ncatalog: {mountPath: /data/kb/}\n",
			wantDir: "/data/kb/.mirrors",
			wantSet: true,
		},
		{
			name:    "persistence disabled does not default to PVC",
			values:  "persistence: {enabled: false}\n",
			wantDir: "",
			wantSet: false,
		},
		{
			name:    "persistence enabled with static catalog ConfigMap stays read-only",
			values:  "persistence: {enabled: true}\ncatalog: {configMap: my-kb}\n",
			wantDir: "",
			wantSet: false,
		},
		{
			name:    "persistence enabled explicit empty opt-out keeps emptyDir",
			values:  "persistence: {enabled: true}\nconfig:\n  gitops:\n    mirror:\n      dir: \"\"\n",
			wantDir: "",
			wantSet: true,
		},
		{
			name:    "persistence enabled explicit custom dir is preserved",
			values:  "persistence: {enabled: true}\nconfig:\n  gitops:\n    mirror:\n      dir: /custom/mirrors\n",
			wantDir: "/custom/mirrors",
			wantSet: true,
		},
		{
			name:    "persistence enabled preserves sibling gitops and mirror fields",
			values:  "persistence: {enabled: true}\nconfig:\n  gitops:\n    engine: argocd\n    mirror:\n      max: 20\n",
			wantDir: "/var/lib/runlore/catalog/.mirrors",
			wantSet: true,
			wantEng: "argocd",
			wantMax: 20,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, cfgMap := renderedRunloreConfig(t, renderChart(t, tt.values))
			gotDir, gotSet := renderedMirrorDir(cfgMap)
			if gotSet != tt.wantSet || gotDir != tt.wantDir {
				t.Errorf("gitops.mirror.dir = (%q, present=%v), want (%q, present=%v)\nrendered:\n%s",
					gotDir, gotSet, tt.wantDir, tt.wantSet, raw)
			}
			// Every rendered runlore.yaml must pass the strict loader and validator.
			p := filepath.Join(t.TempDir(), "runlore.yaml")
			if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
				t.Fatalf("write rendered config: %v", err)
			}
			cfg, err := Load(p)
			if err != nil {
				t.Fatalf("strict Load rejected rendered config: %v\n%s", err, raw)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate rejected rendered config: %v\n%s", err, raw)
			}
			if tt.wantEng != "" && cfg.GitOps.Engine != tt.wantEng {
				t.Errorf("gitops.engine = %q, want %q", cfg.GitOps.Engine, tt.wantEng)
			}
			if tt.wantMax != 0 && cfg.GitOps.Mirror.Max != tt.wantMax {
				t.Errorf("gitops.mirror.max = %d, want %d", cfg.GitOps.Mirror.Max, tt.wantMax)
			}
		})
	}

	t.Run("cli --set empty opt-out", func(t *testing.T) {
		out, err := runChartHelm(t, "persistence: {enabled: true}\n",
			"template", "runlore", chartDir, "--set", "config.gitops.mirror.dir=")
		if err != nil {
			t.Fatalf("helm template: %v", err)
		}
		var docs []map[string]any
		dec := yaml.NewDecoder(strings.NewReader(out))
		for {
			var d map[string]any
			if err := dec.Decode(&d); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("decode manifest: %v", err)
			}
			if d != nil {
				docs = append(docs, d)
			}
		}
		raw, cfgMap := renderedRunloreConfig(t, docs)
		gotDir, gotSet := renderedMirrorDir(cfgMap)
		if !gotSet || gotDir != "" {
			t.Errorf("gitops.mirror.dir with --set opt-out = (%q, present=%v), want (\"\", present=true)\n%s",
				gotDir, gotSet, raw)
		}
	})
}

func TestChartConfigMapPodLogNamespaces(t *testing.T) {
	cases := []struct {
		name    string
		values  string
		wantNil bool
		want    []string
	}{
		{
			name:    "default tracks rbac.controllerLogNamespaces",
			values:  "",
			wantNil: false,
			want:    []string{"flux-system"},
		},
		{
			name:    "empty rbac.controllerLogNamespaces renders non-nil empty list",
			values:  "rbac:\n  controllerLogNamespaces: []\n",
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "custom rbac.controllerLogNamespaces propagates",
			values:  "rbac:\n  controllerLogNamespaces: [flux-system, argocd]\n",
			wantNil: false,
			want:    []string{"flux-system", "argocd"},
		},
		{
			name:    "explicit empty pod_log_namespaces renders non-nil empty list",
			values:  "config:\n  investigation:\n    pod_log_namespaces: []\n",
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "explicit null pod_log_namespaces renders nil",
			values:  "config:\n  investigation:\n    pod_log_namespaces: null\n",
			wantNil: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cms := ofKind(renderChart(t, tc.values), "ConfigMap")
			if len(cms) != 1 {
				t.Fatalf("want 1 ConfigMap, got %d", len(cms))
			}
			data, _ := cms[0]["data"].(map[string]any)
			rawCfg, _ := data["runlore.yaml"].(string)
			if rawCfg == "" {
				t.Fatal("rendered ConfigMap missing data.runlore.yaml")
			}
			cfg, err := loadLogs(t, rawCfg)
			if err != nil {
				t.Fatalf("config.Load(rendered runlore.yaml): %v\n%s", err, rawCfg)
			}
			got := cfg.Investigation.PodLogNamespaces
			if (got == nil) != tc.wantNil {
				t.Fatalf("PodLogNamespaces == nil is %v, want %v (got=%#v)\nrendered:\n%s", got == nil, tc.wantNil, got, rawCfg)
			}
			if !tc.wantNil && !slices.Equal(got, tc.want) {
				t.Fatalf("PodLogNamespaces = %#v, want %#v\nrendered:\n%s", got, tc.want, rawCfg)
			}
		})
	}
}

func TestChartConfigMapClusterPodLogNamespaces(t *testing.T) {
	t.Run("rc.2 multi-cluster values without per-cluster pod_log_namespaces", func(t *testing.T) {
		values := `
config:
  clusters:
    registry:
      - name: platform
        environment: production
        auth:
          type: in_cluster
      - name: prod-a
        environment: production
        server: https://api.prod-a.example.net
        ca_file: /etc/runlore-cluster-cas/prod-a.crt
        auth:
          type: eks
        cloud:
          provider: aws
          region: eu-central-1
          cluster_name: prod-a-eks
          role_arn: arn:aws:iam::111122223333:role/runlore-reader
`
		raw, _ := renderedRunloreConfig(t, renderChart(t, values))
		cfg, err := loadLogs(t, raw)
		if err != nil {
			t.Fatalf("Load(rendered rc.2 multi-cluster config): %v\n%s", err, raw)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(rendered rc.2 multi-cluster config): %v\n%s", err, raw)
		}
		if len(cfg.Clusters.Registry) != 2 {
			t.Fatalf("registry len = %d, want 2", len(cfg.Clusters.Registry))
		}
		for i, e := range cfg.Clusters.Registry {
			if e.PodLogNamespaces != nil {
				t.Errorf("registry[%d] (%s) PodLogNamespaces = %#v, want nil", i, e.Name, e.PodLogNamespaces)
			}
		}
	})

	t.Run("per-cluster pod_log_namespaces populated, empty, omitted, and null", func(t *testing.T) {
		values := `
config:
  clusters:
    registry:
      - name: prod-a
        environment: production
        server: https://api.prod-a.example.net
        ca_file: /etc/runlore-cluster-cas/prod-a.crt
        auth:
          type: eks
        cloud:
          provider: aws
          region: eu-central-1
          cluster_name: prod-a-eks
          role_arn: arn:aws:iam::111122223333:role/runlore-reader
        pod_log_namespaces: [payments, flux-system]
      - name: prod-b
        environment: production
        server: https://api.prod-b.example.net
        ca_file: /etc/runlore-cluster-cas/prod-b.crt
        auth:
          type: bearer_token_file
          token_file: /var/run/secrets/prod-b/token
        pod_log_namespaces: []
      - name: staging-a
        environment: staging
        auth:
          type: kubeconfig
          kubeconfig:
            path: /etc/runlore/kubeconfigs/staging.yaml
      - name: staging-b
        environment: staging
        auth:
          type: kubeconfig
          kubeconfig:
            path: /etc/runlore/kubeconfigs/staging-b.yaml
        pod_log_namespaces: null
`
		raw, _ := renderedRunloreConfig(t, renderChart(t, values))
		cfg, err := loadLogs(t, raw)
		if err != nil {
			t.Fatalf("Load(rendered per-cluster pod_log_namespaces config): %v\n%s", err, raw)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(rendered per-cluster pod_log_namespaces config): %v\n%s", err, raw)
		}
		if len(cfg.Clusters.Registry) != 4 {
			t.Fatalf("registry len = %d, want 4", len(cfg.Clusters.Registry))
		}

		if got := cfg.Clusters.Registry[0].PodLogNamespaces; !slices.Equal(got, []string{"payments", "flux-system"}) {
			t.Errorf("registry[0] PodLogNamespaces = %#v, want [payments flux-system]", got)
		}
		if got := cfg.Clusters.Registry[1].PodLogNamespaces; got == nil || len(got) != 0 {
			t.Errorf("registry[1] PodLogNamespaces = %#v (nil=%v), want non-nil empty []string{}", got, got == nil)
		}
		if got := cfg.Clusters.Registry[2].PodLogNamespaces; got != nil {
			t.Errorf("registry[2] PodLogNamespaces = %#v, want nil", got)
		}
		if got := cfg.Clusters.Registry[3].PodLogNamespaces; got != nil {
			t.Errorf("registry[3] PodLogNamespaces = %#v, want nil", got)
		}
	})
}

type renderedClusterRoleRule struct {
	APIGroups     []string `yaml:"apiGroups"`
	Resources     []string `yaml:"resources"`
	Verbs         []string `yaml:"verbs"`
	ResourceNames []string `yaml:"resourceNames,omitempty"`
}

// renderedClusterRoleRules extracts the rules slice from the single rendered
// ClusterRole document, preserving rule order and resourceNames.
func renderedClusterRoleRules(t *testing.T, docs []map[string]any) []renderedClusterRoleRule {
	t.Helper()
	crs := ofKind(docs, "ClusterRole")
	if len(crs) != 1 {
		t.Fatalf("want one ClusterRole, got %d", len(crs))
	}
	raw, err := yaml.Marshal(crs[0])
	if err != nil {
		t.Fatalf("marshal ClusterRole: %v", err)
	}
	var cr struct {
		Rules []renderedClusterRoleRule `yaml:"rules"`
	}
	if err := yaml.Unmarshal(raw, &cr); err != nil {
		t.Fatalf("unmarshal ClusterRole: %v", err)
	}
	if len(cr.Rules) == 0 {
		t.Fatal("rendered ClusterRole has no rules")
	}
	return cr.Rules
}

// assertRenderedRunloreConfigValid checks that the rendered ConfigMap's
// runlore.yaml passes both strict Load and Validate.
func assertRenderedRunloreConfigValid(t *testing.T, docs []map[string]any) {
	t.Helper()
	raw, _ := renderedRunloreConfig(t, docs)
	p := filepath.Join(t.TempDir(), "runlore.yaml")
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatalf("write rendered config: %v", err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("strict Load rejected rendered config: %v\n%s", err, raw)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate rejected rendered config: %v\n%s", err, raw)
	}
}

func TestChartExtraResourceSpecRules(t *testing.T) {
	const (
		staticRuleCount      = 10
		defaultSpecRuleCount = 10
		defaultTotalRules    = staticRuleCount + defaultSpecRuleCount
	)

	defaultDocs := renderChart(t, "")
	defaultRules := renderedClusterRoleRules(t, defaultDocs)
	if len(defaultRules) != defaultTotalRules {
		t.Fatalf("default ClusterRole rule count = %d, want %d (%d static + %d default resourceSpecRules)",
			len(defaultRules), defaultTotalRules, staticRuleCount, defaultSpecRuleCount)
	}
	if want := len(readStaticClusterRoleRules(t)) + len(readResourceSpecRules(t)); len(defaultRules) != want {
		t.Fatalf("default ClusterRole rule count = %d, want %d from static+values", len(defaultRules), want)
	}
	assertRenderedRunloreConfigValid(t, defaultDocs)

	wantExtra := []renderedClusterRoleRule{
		{
			APIGroups: []string{"cloud.example.com"},
			Resources: []string{"xsqlinstances", "sqlinstances"},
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
rbac:
  extraResourceSpecRules:
    - apiGroups: ["cloud.example.com"]
      resources: ["xsqlinstances", "sqlinstances"]
      verbs: ["get", "list", "watch"]
    - apiGroups: [""]
      resources: ["configmaps"]
      resourceNames: ["cluster-metadata"]
      verbs: ["get"]
`

	t.Run("appends extra rules after defaults preserving order", func(t *testing.T) {
		docs := renderChart(t, extraValues)
		got := renderedClusterRoleRules(t, docs)
		if wantLen := len(defaultRules) + len(wantExtra); len(got) != wantLen {
			t.Fatalf("ClusterRole rule count = %d, want %d", len(got), wantLen)
		}
		if !reflect.DeepEqual(got[:len(defaultRules)], defaultRules) {
			t.Errorf("default rule prefix changed:\ngot:  %+v\nwant: %+v", got[:len(defaultRules)], defaultRules)
		}
		if !reflect.DeepEqual(got[len(defaultRules):], wantExtra) {
			t.Errorf("trailing extra rules mismatch:\ngot:  %+v\nwant: %+v", got[len(defaultRules):], wantExtra)
		}
		assertRenderedRunloreConfigValid(t, docs)
	})

	t.Run("empty resourceSpecRules with non-empty extraResourceSpecRules", func(t *testing.T) {
		values := `
rbac:
  resourceSpecRules: []
  extraResourceSpecRules:
    - apiGroups: ["cloud.example.com"]
      resources: ["xsqlinstances", "sqlinstances"]
      verbs: ["get", "list", "watch"]
    - apiGroups: [""]
      resources: ["configmaps"]
      resourceNames: ["cluster-metadata"]
      verbs: ["get"]
`
		docs := renderChart(t, values)
		got := renderedClusterRoleRules(t, docs)
		if wantLen := staticRuleCount + len(wantExtra); len(got) != wantLen {
			t.Fatalf("ClusterRole rule count = %d, want %d (%d static + %d extra)",
				len(got), wantLen, staticRuleCount, len(wantExtra))
		}
		if !reflect.DeepEqual(got[:staticRuleCount], defaultRules[:staticRuleCount]) {
			t.Errorf("static rule prefix mismatch:\ngot:  %+v\nwant: %+v",
				got[:staticRuleCount], defaultRules[:staticRuleCount])
		}
		if !reflect.DeepEqual(got[staticRuleCount:], wantExtra) {
			t.Errorf("trailing extra rules mismatch:\ngot:  %+v\nwant: %+v", got[staticRuleCount:], wantExtra)
		}
		assertRenderedRunloreConfigValid(t, docs)
	})

	for _, tc := range []struct {
		name   string
		values string
	}{
		{
			name:   "explicit empty extraResourceSpecRules matches default",
			values: "rbac:\n  extraResourceSpecRules: []\n",
		},
		{
			name:   "explicit null extraResourceSpecRules matches default",
			values: "rbac:\n  extraResourceSpecRules: null\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := renderChart(t, tc.values)
			got := renderedClusterRoleRules(t, docs)
			if !reflect.DeepEqual(got, defaultRules) {
				t.Errorf("ClusterRole rules differ from default:\ngot:  %+v\nwant: %+v", got, defaultRules)
			}
			assertRenderedRunloreConfigValid(t, docs)
		})
	}

	t.Run("accepts real-world secret-adjacent CRDs and subresources", func(t *testing.T) {
		values := `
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
		docs := renderChart(t, values)
		got := renderedClusterRoleRules(t, docs)
		if wantLen := len(defaultRules) + 3; len(got) != wantLen {
			t.Fatalf("ClusterRole rule count = %d, want %d", len(got), wantLen)
		}
		assertRenderedRunloreConfigValid(t, docs)
	})

	t.Run("rc.2 values overriding resourceSpecRules without extraResourceSpecRules stays valid", func(t *testing.T) {
		values := `
rbac:
  resourceSpecRules:
    - apiGroups: ["apps"]
      resources: ["deployments"]
      verbs: ["get", "list"]
`
		docs := renderChart(t, values)
		got := renderedClusterRoleRules(t, docs)
		if wantLen := staticRuleCount + 1; len(got) != wantLen {
			t.Fatalf("ClusterRole rule count = %d, want %d", len(got), wantLen)
		}
		assertRenderedRunloreConfigValid(t, docs)
	})
}

func TestChartExtraResourceSpecRulesSchemaRejections(t *testing.T) {
	tests := []struct {
		name   string
		values string
	}{
		{
			name:   "extra verb create",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"create\"]\n",
		},
		{
			name:   "extra verb update",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"update\"]\n",
		},
		{
			name:   "extra verb patch",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"patch\"]\n",
		},
		{
			name:   "extra verb delete",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"delete\"]\n",
		},
		{
			name:   "extra verb wildcard",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"*\"]\n",
		},
		{
			name:   "extra mixed verb get and delete",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"get\", \"delete\"]\n",
		},
		{
			name:   "extra apiGroup wildcard",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"*\"]\n      resources: [\"widgets\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource wildcard",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"*\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource wildcard subresource all",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"*/*\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource wildcard prefix subresource",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"*/status\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource pods wildcard subresource",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"pods/*\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource padded wildcard",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\" * \"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"secrets\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets uppercase",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"SECRETS\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets subresource",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"secrets/status\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource secrets wildcard subresource",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"secrets/*\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource padded secrets",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\" secrets \"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource whitespace only",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"   \"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra mixed resource widgets and secrets",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"widgets\", \"secrets\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra resource empty string",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra empty verbs",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: []\n",
		},
		{
			name:   "extra empty resources",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: []\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra empty apiGroups",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: []\n      resources: [\"widgets\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "extra missing required verbs",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n",
		},
		{
			name:   "extra unknown field nonResourceURLs",
			values: "rbac:\n  extraResourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"get\"]\n      nonResourceURLs: [\"/metrics\"]\n",
		},
		{
			name:   "resourceSpecRules resource secrets",
			values: "rbac:\n  resourceSpecRules:\n    - apiGroups: [\"\"]\n      resources: [\"secrets\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "resourceSpecRules verb patch",
			values: "rbac:\n  resourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"patch\"]\n",
		},
		{
			name:   "resourceSpecRules resource wildcard",
			values: "rbac:\n  resourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"*\"]\n      verbs: [\"get\"]\n",
		},
		{
			name:   "resourceSpecRules verb wildcard",
			values: "rbac:\n  resourceSpecRules:\n    - apiGroups: [\"example.com\"]\n      resources: [\"widgets\"]\n      verbs: [\"*\"]\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := runChartHelm(t, tc.values, "template", "runlore", chartDir); err == nil {
				t.Errorf("helm template succeeded for %s, want schema validation error", tc.name)
			}
		})
	}
}
