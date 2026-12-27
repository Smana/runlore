// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestSecretsLayouts(t *testing.T) {
	const v = "Zk4mQ9vTx2Lp"
	blob := base64.StdEncoding.EncodeToString([]byte(v))
	cases := map[string]string{
		"data before kind":      "apiVersion: v1\ndata:\n  k: " + blob + "\nkind: Secret\n",
		"data before kind diff": "+data:\n+  k: " + blob + "\n+kind: Secret\n",
		"List":                  "kind: List\nitems:\n- apiVersion: v1\n  data:\n    k: " + blob + "\n  kind: Secret\n",
		"List kind first":       "items:\n- kind: Secret\n  stringData:\n    k: " + v + "\n",
		"JSON":                  `{"kind": "Secret", "data": {"k": "` + blob + `"}}`,
		"JSON data first":       "{\n  \"data\": {\n    \"k\": \"" + blob + "\"\n  },\n  \"kind\": \"Secret\"\n}",
		"JSON stringData":       `{"kind":"Secret","stringData":{"k":"` + v + `"}}`,
		"JSON number":           `{"kind":"Secret","stringData":{"k": 731946285012}}`,
		"JSON truncated":        `{"kind":"Secret","data":{"k":"` + blob,
		"JSON List":             `{"kind":"List","items":[{"data":{"k":"` + blob + `"},"kind":"Secret"}]}`,
		"JSON SecretList":       `{"kind":"SecretList","items":[{"data":{"k":"` + blob + `"}}]}`,
		"escaped JSON Secret":   `msg="applied {\"kind\":\"Secret\",\"data\":{\"k\":\"` + blob + `\"}}"`,
		"kind with a comment":   "kind: Secret # x\ndata:\n  k: " + blob + "\n",
		"inline flow data":      "kind: Secret\ndata: {k: " + blob + "}\n",
		"CRLF":                  "kind: Secret\r\ndata:\r\n  k: " + blob + "\r\n",
		"URL without user":      "REDIS_URL=redis://:" + v + "@cache:6379/0",
		"quoted two words":      `password: "` + v + ` second-half"`,
		"single quoted":         `password: '` + v + ` second-half'`,
		"flag":                  "mysql --password " + v + " -h db",
		"flag quoted":           "mysql --password '" + v + " second-half' -h db",
		"flag in a list":        `args: ["--password", "` + v + `"]`,
		"flag with a prefix":    "redis-cli --redis-password " + v,
		"escaped JSON":          `body={\"password\":\"` + v + `\"}`,
		"escaped JSON spaces":   `body={\"password\": \"` + v + ` second-half\", \"user\": \"a\"}`,
		"twice escaped JSON":    `body={\\\"token\\\":\\\"` + v + `\\\"}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			out := Secrets(in)
			for _, leaked := range []string{v, blob, "second-half", "731946285012"} {
				if strings.Contains(out, leaked) {
					t.Errorf("%q survived:\n%s", leaked, out)
				}
			}
			if again := Secrets(out); again != out {
				t.Errorf("not idempotent:\n%s\n->\n%s", out, again)
			}
		})
	}
}

func TestSecretsLeavesText(t *testing.T) {
	for _, s := range []string{
		"the password was rotated",
		"the --password flag is deprecated",
		"mysql --password-file /etc/x",
		"run with --token-ttl 24h and --secret-name web-tls",
		"login --password $DB_PASSWORD",
		"kind: SecretStore\ndata:\n  region: eu-west-3\n",
		"kind: ExternalSecret\nspec:\n  data:\n    key: prod/ledger\n",
		"data:\n  log_level: info\nkind: ConfigMap\n",
		"items:\n- kind: ConfigMap\n  data:\n    a: hello-world\n- kind: Secret\n  metadata:\n    name: x\n",
		"sourceRef:\n  kind: Secret\n  name: web-values\nspec:\n  interval: 5m\n",
		`{"kind":"ConfigMap","data":{"a":"b"},"ref":{"name":"x"}}` + "\n" + `{"kind":"Secret","name":"y"}`,
		`{"level":"error","msg":"invalid token: ","user":"bob"}`,
		"redis://host:6379",
		"http://host:80/a@b",
		"goroutine 1 [running]:\nmain.main()\n\t/src/main.go:12 +0x1d",
		"reverted 0a1b2c3d4e5f60718293a4b5c6d7e8f901234567",
		`secrets "web-tls" is forbidden`,
	} {
		if got := Secrets(s); got != s {
			t.Errorf("ordinary text was changed:\n  in:  %q\n  out: %q", s, got)
		}
	}
}

func TestSecretsKeepsChangedMarker(t *testing.T) {
	in := " kind: Secret\n stringData:\n-  password: [REDACTED]\n+  password: [REDACTED, changed]\n"
	if got := Secrets(in); got != in {
		t.Errorf("a masked diff was altered:\n%q", got)
	}
}

func TestManifestLeavesOtherFilesAlone(t *testing.T) {
	for _, s := range []string{
		"kind: ExternalSecret\nmetadata:\n  name: x # c\nspec:\n  data: []\n",
		"# the Secret is made elsewhere\nkind:   ConfigMap\ndata: {a: b}\n",
		"not: [valid\nSecretive\n",
		"kind: HelmRelease\nspec:\n  valuesFrom: [{kind: Secret, name: v}]\n",
	} {
		before, after, learned, held, err := Manifest([]byte(s), []byte(s))
		if err != nil || held || len(learned) != 0 || string(before) != s || string(after) != s {
			t.Errorf("%q: held=%v err=%v learned=%v out=%q", s, held, err, learned, after)
		}
	}
}

func TestManifestKeepsOtherDocumentsByteForByte(t *testing.T) {
	neighbour := "# keep me\nkind:    ConfigMap\ndata: {a: b}   \n"
	_, after, _, held, err := Manifest(nil, []byte(neighbour+"---\nkind: Secret\nstringData:\n  k: Zk4mQ9vTx2Lp\n"))
	if err != nil || !held || !strings.HasPrefix(string(after), neighbour) || bytes.Contains(after, []byte("Zk4mQ9")) {
		t.Errorf("held=%v err=%v out=%q", held, err, after)
	}
}

func TestManifestWithholds(t *testing.T) {
	big := "kind: Secret\nstringData:\n  k: " + strings.Repeat("a", maxManifestBytes) + "\n"
	for name, s := range map[string]string{
		"too big":        big,
		"template":       "kind: Secret\ndata:\n  k: {{ .Values.k }}-suffix\n",
		"templated kind": "kind: {{ default \"Secret\" .Values.kind }}\ndata:\n  {{- range . }}\n",
		"tab indent":     "kind: Secret\nstringData:\n\tk: v\n",
		"unknown alias":  "kind: Secret\nstringData:\n  k: *nope\n",
		"two JSON":       `{"kind":"Secret","data":{"k":"eA=="}} {"kind":"Secret"}`,
	} {
		_, _, _, held, err := Manifest(nil, []byte(s))
		if !held || !errors.Is(err, ErrUnreadableSecret) {
			t.Errorf("%s: held=%v err=%v", name, held, err)
		}
	}
}

// An alias bomb and an alias cycle must not hang or blow up.
func TestManifestBounded(t *testing.T) {
	bomb := "a: &a [x, x, x, x, x, x, x, x, x]\n"
	prev := "a"
	for _, n := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		bomb += n + ": &" + n + " [" + strings.Repeat("*"+prev+",", 9) + "*" + prev + "]\n"
		prev = n
	}
	for _, s := range []string{
		bomb + "kind: Secret\ndata: *k\n",
		"kind: Secret\ndata: &d\n  self: *d\n",
		"kind: Secret\n<<: &m\n  <<: *m\n",
	} {
		_, after, _, _, _ := Manifest(nil, []byte(s))
		if len(after) > 64<<10 {
			t.Errorf("output grew to %d bytes", len(after))
		}
	}
}

func TestLearnedNeverPrints(t *testing.T) {
	l := &Learned{}
	l.Add("Zk4mQ9vTx2Lp")
	carrier := struct{ Masked *Learned }{l}
	j, err := json.Marshal(carrier)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{fmt.Sprint(l), fmt.Sprintf("%v %+v %#v %s", carrier, carrier, carrier, l), string(j), l.LogValue().String()} {
		if strings.Contains(s, "Zk4mQ9") {
			t.Errorf("a value was printed: %s", s)
		}
	}
}

func TestLearnedScrub(t *testing.T) {
	l := &Learned{}
	l.Add("web", "secret", "ledger42", "Zk4mQ9vTx2Lp")
	in := "web secret ledger42 ledger420 xZk4mQ9vTx2Lpx pw=ledger42@db"
	want := "web secret [REDACTED] ledger420 x[REDACTED]x pw=[REDACTED]@db"
	if got := l.Scrub(in); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLearnedKeepsPublicNames(t *testing.T) {
	l, other := &Learned{}, &Learned{}
	other.Add("grafana", "hunter222", "grafana-operator")
	other.Public("apps/Grafana-operator/values.yaml")
	l.Merge(other)
	if got := l.Scrub("grafana grafana-operator hunter222"); got != "grafana grafana-operator [REDACTED]" {
		t.Errorf("got %q", got)
	}
}

// The items of a SecretList leave their kind out.
func TestManifestSecretList(t *testing.T) {
	in := []byte("kind: SecretList\nitems:\n- metadata:\n    name: a\n  stringData:\n    pin: \"4711\"\n")
	_, after, _, held, err := Manifest(nil, in)
	if err != nil || !held || bytes.Contains(after, []byte("4711")) || !bytes.Contains(after, []byte("pin:")) {
		t.Errorf("held=%v err=%v out:\n%s", held, err, after)
	}
}
