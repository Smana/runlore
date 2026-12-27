// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/sourcerepo"
	"github.com/Smana/runlore/internal/whatchanged"
)

// twoCommits builds a real repository: before, then after. A file absent from
// after is deleted, one absent from before is added.
func twoCommits(t *testing.T, before, after map[string]string, subject string) (dir, from, to string) {
	t.Helper()
	dir = t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	commit := func(msg string, files map[string]string, sec int64) string {
		for name, content := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := wt.Add(name); err != nil {
				t.Fatal(err)
			}
		}
		h, err := wt.Commit(msg, &git.CommitOptions{
			AllowEmptyCommits: true,
			Author:            &object.Signature{Name: "t", Email: "t@x", When: time.Unix(sec, 0)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return h.String()
	}
	from = commit("first", before, 1000)
	for name := range before {
		if _, kept := after[name]; !kept {
			if _, err := wt.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	to = commit(subject, after, 2000)
	return dir, from, to
}

// localGitOps answers what_changed from a repository on disk, through the real differ.
type localGitOps struct {
	fakeGitOps
	dir, from, to string
}

func (g localGitOps) Changes(context.Context, providers.TimeWindow, providers.Selector) ([]providers.Change, error) {
	return []providers.Change{{Workload: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}}, nil
}

func (g localGitOps) Diff(ctx context.Context, _ providers.Change) (providers.Diff, error) {
	return (&whatchanged.Differ{}).Local(ctx, g.dir, g.from, g.to, "")
}

func whatChanged(t *testing.T, before, after map[string]string) string {
	t.Helper()
	dir, from, to := twoCommits(t, before, after, "second")
	out, err := WhatChangedTool{GitOps: localGitOps{dir: dir, from: from, to: to}}.
		Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

const (
	oldValue = "old-Zk4mQ9vTx2"
	newValue = "new-Hq7pL3wRn8"
)

func mustHide(t *testing.T, out string, values ...string) {
	t.Helper()
	for _, v := range values {
		for _, form := range []string{v, b64(v)} {
			if strings.Contains(out, form) {
				t.Errorf("value %q reached the output:\n%s", form, out)
			}
		}
	}
}

func mustShow(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("output lacks %q:\n%s", p, out)
		}
	}
}

func labels(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("    l")
		b.WriteByte(byte('a' + i))
		b.WriteString(": x\n")
	}
	return b.String()
}

func TestDiffHidesSecret(t *testing.T) {
	head := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ledger-db\n"
	data := func(v string) string { return "data:\n  dbkey: " + b64(v) + "\n" }
	cases := []struct {
		name                string
		file                func(v string) string
		added, deleted      bool
		renamedFrom, rename string
	}{
		{name: "data before kind", file: func(v string) string {
			return "apiVersion: v1\n" + data(v) + "kind: Secret\nmetadata:\n  name: ledger-db\n"
		}},
		{name: "hunk far below kind", file: func(v string) string {
			return "apiVersion: v1\nkind: Secret\nmetadata:\n  labels:\n" + labels(10) + "  name: ledger-db\n" + data(v)
		}},
		{name: "List", file: func(v string) string {
			return "apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  data:\n    dbkey: " + b64(v) +
				"\n  kind: Secret\n  metadata:\n    name: ledger-db\n"
		}},
		{name: "SecretList", file: func(v string) string {
			return "apiVersion: v1\nkind: SecretList\nitems:\n- data:\n    dbkey: " + b64(v) +
				"\n  metadata:\n    name: ledger-db\n"
		}},
		{name: "JSON", file: func(v string) string {
			return "{\n  \"apiVersion\": \"v1\",\n  \"data\": {\n    \"dbkey\": \"" + b64(v) +
				"\"\n  },\n  \"kind\": \"Secret\",\n  \"metadata\": {\"name\": \"ledger-db\"}\n}\n"
		}},
		{name: "JSON with tabs on one line", file: func(v string) string {
			return "{\"kind\":\"Secret\",\n\t\"metadata\":{\"name\":\"ledger-db\"},\n\t\"data\":{\"dbkey\":\"" + b64(v) + "\"}}\n"
		}},
		{name: "kind with a comment", file: func(v string) string {
			return "kind: Secret # the database\nmetadata:\n  name: ledger-db\n" + data(v)
		}},
		{name: "stringData block scalar", file: func(v string) string {
			return head + "stringData:\n  dbkey: |\n    " + v + "\n"
		}},
		{name: "stringData number", file: func(v string) string {
			n := "731946285"
			if v == newValue {
				n = "918273645"
			}
			return head + "stringData:\n  dbkey: " + n + "\n"
		}},
		{name: "CRLF", file: func(v string) string {
			return strings.ReplaceAll("kind: Secret\nmetadata:\n  name: ledger-db\n"+data(v), "\n", "\r\n")
		}},
		{name: "second document", file: func(v string) string {
			return "kind: ConfigMap\nmetadata:\n  name: other\ndata:\n  a: b\n---\n" + data(v) +
				"kind: Secret\nmetadata:\n  name: ledger-db\n"
		}},
		{name: "kind through a merge key", file: func(v string) string {
			return "base: &b {kind: Secret}\n<<: *b\nmetadata:\n  name: ledger-db\n" + data(v)
		}},
		{name: "value through an anchor", file: func(v string) string {
			return "kind: Secret\nmetadata:\n  name: ledger-db\n  annotations:\n    copy: &v " + v +
				"\nstringData:\n  dbkey: *v\n"
		}},
		{name: "data merged in", file: func(v string) string {
			return "x: &d\n  dbkey: " + v + "\nkind: Secret\nmetadata:\n  name: ledger-db\nstringData:\n  <<: *d\n"
		}},
		{name: "commented-out old value", file: func(v string) string {
			return head + "stringData:\n  # was " + oldValue + "\n  dbkey: " + v + " # " + v + "\n"
		}},
		{name: "misindented data", file: func(v string) string {
			return "kind: Secret\nmetadata:\n  name: ledger-db\n  dbkey: " + v + "\ndata:\n"
		}},
		{name: "patch written as a string", file: func(v string) string {
			return "kind: Kustomization\nmetadata:\n  name: ledger-db\nspec:\n  patches:\n  - patch: |-\n" +
				"      kind: Secret\n      metadata:\n        name: ledger-db\n      stringData:\n        dbkey: " + v + "\n"
		}},
		{name: "added", file: func(v string) string { return head + data(v) }, added: true},
		{name: "deleted", file: func(v string) string { return head + data(v) }, deleted: true},
		{name: "renamed", file: func(v string) string { return head + data(v) }, rename: "moved.yaml"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := map[string]string{"secret.yaml": tc.file(oldValue)}
			after := map[string]string{"secret.yaml": tc.file(newValue)}
			if tc.added {
				before = map[string]string{}
			}
			if tc.deleted {
				after = map[string]string{}
			}
			if tc.rename != "" {
				after = map[string]string{tc.rename: tc.file(newValue)}
			}
			out := whatChanged(t, before, after)
			mustHide(t, out, oldValue, newValue, "731946285", "918273645")
			mustShow(t, out, "dbkey", "ledger-db")
		})
	}
}

func TestDiffSaysWhichKeyChanged(t *testing.T) {
	file := func(v string) string {
		return "kind: Secret\nmetadata:\n  name: db\nstringData:\n  stable: same-Jd8sK2mPq\n  moving: " + v + "\n"
	}
	out := whatChanged(t, map[string]string{"s.yaml": file(oldValue)}, map[string]string{"s.yaml": file(newValue)})
	mustHide(t, out, oldValue, newValue, "same-Jd8sK2mPq")
	mustShow(t, out, "-  moving: [REDACTED]\n", "+  moving: [REDACTED, changed]\n", "   stable: [REDACTED]\n")
}

func TestDiffKeepsNeighbours(t *testing.T) {
	file := func(tag, v string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  template:\n" +
			"    spec:\n      containers:\n        - image: web:" + tag + " # pinned\n          name: web\n---\n" +
			"kind: Secret\nmetadata:\n  name: db\ndata:\n  dbkey: " + b64(v) + "\n"
	}
	out := whatChanged(t, map[string]string{"app.yaml": file("1.2.3", oldValue)},
		map[string]string{"app.yaml": file("1.2.4", newValue)})
	mustHide(t, out, oldValue, newValue)
	mustShow(t, out, "-        - image: web:1.2.3 # pinned\n", "+        - image: web:1.2.4 # pinned\n",
		"+  dbkey: [REDACTED, changed]\n")
}

func TestDiffKeepsReferences(t *testing.T) {
	file := func(tag string) string {
		return "kind: HelmRelease\nmetadata:\n  name: web\nspec:\n  valuesFrom:\n  - kind: Secret\n" +
			"    name: web-values\n  tag: " + tag + " # keep\n"
	}
	out := whatChanged(t, map[string]string{"hr.yaml": file("1.2.3")}, map[string]string{"hr.yaml": file("1.2.4")})
	mustShow(t, out, "name: web-values", "+  tag: 1.2.4 # keep")
	if strings.Contains(out, "REDACTED") {
		t.Errorf("a reference to a Secret was masked:\n%s", out)
	}
}

func TestDiffAcrossKinds(t *testing.T) {
	secret := "kind: Secret\nmetadata:\n  name: db\nstringData:\n  dbkey: " + oldValue + "\n"
	configMap := "kind: ConfigMap\nmetadata:\n  name: db\ndata:\n  dbkey: " + newValue + "\n"
	for name, sides := range map[string][2]string{
		"to ConfigMap":   {secret, configMap},
		"from ConfigMap": {configMap, secret},
		"kind removed":   {secret, strings.Replace(configMap, "kind: ConfigMap\n", "", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			out := whatChanged(t, map[string]string{"s.yaml": sides[0]}, map[string]string{"s.yaml": sides[1]})
			mustHide(t, out, oldValue, newValue)
			mustShow(t, out, "dbkey")
		})
	}
}

func TestDiffWithholdsUnparsable(t *testing.T) {
	template := func(v string) string {
		return "{{- if .Values.enabled }}\nkind: Secret\nmetadata:\n  name: db\ndata:\n  dbkey: " + b64(v) + "\n{{- end }}\n"
	}
	good := "kind: Secret\nmetadata:\n  name: db\nstringData:\n  dbkey: " + oldValue + "\n"
	for name, sides := range map[string][2]string{
		"Helm template":        {template(oldValue), template(newValue)},
		"broken on one side":   {good, "kind: Secret\nstringData:\n\tdbkey: [" + newValue + "\n"},
		"broken kind on after": {good, "kin d: [\nstringData:\n  dbkey: " + newValue + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			out := whatChanged(t, map[string]string{"tpl/s.yaml": sides[0]}, map[string]string{"tpl/s.yaml": sides[1]})
			mustHide(t, out, oldValue, newValue)
			mustShow(t, out, "content withheld", "tpl/s.yaml")
		})
	}
}

func TestDiffSecretCopyInAnnotation(t *testing.T) {
	file := func(v string) string {
		return "kind: Secret\nmetadata:\n  name: db\n  annotations:\n" +
			"    kubectl.kubernetes.io/last-applied-configuration: |\n" +
			"      {\"kind\":\"Secret\",\"data\":{\"dbkey\":\"" + b64("previous-Wm5nB1cXz") + "\"}}\n" +
			"    note: rotated from " + v + "\nstringData:\n  dbkey: " + v + "\n"
	}
	out := whatChanged(t, map[string]string{"s.yaml": file(oldValue)}, map[string]string{"s.yaml": file(newValue)})
	mustHide(t, out, oldValue, newValue, "previous-Wm5nB1cXz")
	mustShow(t, out, "last-applied-configuration")
}

func TestDiffScrubsLearned(t *testing.T) {
	secret := func(v string) string {
		return "kind: Secret\nmetadata:\n  name: db\ndata:\n  dbkey: " + b64(v) + "\n"
	}
	// "a.yaml" sorts before the Secret, so it is rendered before it is read.
	configMap := func(v string) string {
		return "kind: ConfigMap\nmetadata:\n  name: app\ndata:\n  plain: " + v + "\n  blob: " + b64(v) + "\n"
	}
	out := whatChanged(t,
		map[string]string{"a.yaml": configMap(oldValue), "s.yaml": secret(oldValue)},
		map[string]string{"a.yaml": configMap(newValue), "s.yaml": secret(newValue)})
	mustHide(t, out, oldValue, newValue)
	mustShow(t, out, "a.yaml", "plain:")
}

func TestDiffShortValueKeepsText(t *testing.T) {
	file := func(tag string) map[string]string {
		return map[string]string{
			"s.yaml": "kind: Secret\nmetadata:\n  name: db\nstringData:\n  user: web\n  mode: secret\n  host: ledger\n",
			"c.yaml": "kind: ConfigMap\nmetadata:\n  name: web-secret\ndata:\n  url: web.ledgers.svc\n  tag: " + tag + "\n",
		}
	}
	out := whatChanged(t, file("1"), file("2"))
	mustShow(t, out, "name: web-secret", "web.ledgers.svc")
}

// A Secret often holds the name of its application. The name stays readable elsewhere:
// it is in the paths and the workloads anyway.
func TestDiffKeepsPublicNames(t *testing.T) {
	file := func(tag, v string) map[string]string {
		return map[string]string{
			"apps/grafana/deploy.yaml": "kind: Deployment\nmetadata:\n  name: grafana\nspec:\n  image: grafana:" + tag + "\n  dsn_user: ledger\n",
			"apps/grafana/s.yaml":      "kind: Secret\nmetadata:\n  name: ledger-login\ndata:\n  username: " + b64("grafana") + "\n  owner: " + b64("ledger") + "\n  dbkey: " + b64(v) + "\n",
		}
	}
	out := whatChanged(t, file("1", oldValue), file("2", newValue))
	mustHide(t, out, oldValue, newValue)
	mustShow(t, out, "name: grafana", "image: grafana:2", "dsn_user: ledger", "username: [REDACTED]")
	if strings.Contains(out, b64("grafana")) {
		t.Errorf("the encoded value is shown:\n%s", out)
	}
}

// twoChanges answers with two changes of two repositories.
type twoChanges struct {
	fakeGitOps
	first, second localGitOps
}

func (g twoChanges) Changes(context.Context, providers.TimeWindow, providers.Selector) ([]providers.Change, error) {
	return []providers.Change{
		{Workload: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "one"}},
		{Workload: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "two"}},
	}, nil
}

func (g twoChanges) Diff(ctx context.Context, c providers.Change) (providers.Diff, error) {
	if c.Workload.Name == "one" {
		return g.first.Diff(ctx, c)
	}
	return g.second.Diff(ctx, c)
}

// A value learned from the second change is removed from the first, already written.
func TestDiffScrubsAcrossChanges(t *testing.T) {
	repo := func(name, before, after string) localGitOps {
		dir, from, to := twoCommits(t, map[string]string{name: before}, map[string]string{name: after}, "second")
		return localGitOps{dir: dir, from: from, to: to}
	}
	out, err := WhatChangedTool{GitOps: twoChanges{
		first:  repo("c.yaml", "plain: "+oldValue+"\n", "plain: "+newValue+"\n"),
		second: repo("s.yaml", "kind: Secret\ndata:\n  k: "+b64(oldValue)+"\n", "kind: Secret\ndata:\n  k: "+b64(newValue)+"\n"),
	}}.Call(context.Background(), `{"namespace":"apps"}`)
	if err != nil {
		t.Fatal(err)
	}
	mustHide(t, out, oldValue, newValue)
	mustShow(t, out, "plain:")
}

// A short value is not removed from ordinary text, so its copy must be masked in place.
func TestDiffShortValueInAnnotation(t *testing.T) {
	file := func(v string) map[string]string {
		return map[string]string{"s.yaml": "kind: Secret\nmetadata:\n  name: db\n  annotations:\n" +
			"    kubectl.kubernetes.io/last-applied-configuration: |\n      {\"kind\":\"Secret\",\"stringData\":{\"pin\":\"" + v + "\"}}\n" +
			"stringData:\n  pin: \"" + v + "\"\n"}
	}
	mustHide(t, whatChanged(t, file("4711"), file("9042")), "4711", "9042")
}

// The hash of the real file would let a guessed value be checked against it.
func TestDiffHidesTheFileHash(t *testing.T) {
	file := func(v string) string { return "kind: Secret\nstringData:\n  pin: \"" + v + "\"\n" }
	out := whatChanged(t, map[string]string{"s.yaml": file("4711")}, map[string]string{"s.yaml": file("9042")})
	mustShow(t, out, "index ")
	for _, v := range []string{"4711", "9042"} {
		if h := plumbing.ComputeHash(plumbing.BlobObject, []byte(file(v))).String(); strings.Contains(out, h[:7]) {
			t.Errorf("the hash of the file with %s is shown:\n%s", v, out)
		}
	}
}

type localSource struct{ dir string }

func (s localSource) Source(ctx context.Context, _, from, to string, maxCommits int) (whatchanged.SourceChanges, error) {
	return (&whatchanged.Differ{}).Source(ctx, s.dir, from, to, maxCommits)
}

func TestSourceDiffHidesSecret(t *testing.T) {
	file := func(v string) string {
		return "apiVersion: v1\ndata:\n  dbkey: " + b64(v) + "\nkind: Secret\nmetadata:\n  name: ledger-db\n"
	}
	dir, from, to := twoCommits(t,
		map[string]string{"deploy/secret.yaml": file(oldValue), "app.go": "const k = `" + oldValue + "`\n"},
		map[string]string{"deploy/secret.yaml": file(newValue), "app.go": "const k = `" + newValue + "`\n"},
		"rotate "+oldValue+" to "+newValue)
	allow, err := sourcerepo.New([]string{"github.com/acme/*"})
	if err != nil {
		t.Fatal(err)
	}
	args := `{"repo":"github.com/acme/web","from":"` + from + `","to":"` + to + `"}`
	out, err := SourceDiffTool{Source: localSource{dir}, Allow: allow}.Call(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	mustHide(t, out, oldValue, newValue)
	mustShow(t, out, "dbkey", "ledger-db", "[REDACTED, changed]", "rotate")
}
