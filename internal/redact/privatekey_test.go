// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"
)

// pemLines returns a new private key, one line per element, markers included.
func pemLines(t *testing.T, label string, der []byte) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: label, Bytes: der}))), "\n")
}

func rsaKey(t *testing.T) []string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pemLines(t, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(k))
}

func ecKey(t *testing.T) []string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pemLines(t, "PRIVATE KEY", der)
}

// opensshKey has the 70-character lines of ssh-keygen.
func opensshKey(t *testing.T) []string {
	t.Helper()
	raw := make([]byte, 900)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := base64.StdEncoding.EncodeToString(append([]byte("openssh-key-v1\x00"), raw...))
	out := []string{"-----BEGIN OPENSSH PRIVATE KEY-----"}
	for len(body) > 70 {
		out, body = append(out, body[:70]), body[70:]
	}
	return append(out, body, "-----END OPENSSH PRIVATE KEY-----")
}

// kept returns the lines of a key's body that out still shows, by their first 16 characters.
func kept(out string, key []string) []string {
	var left []string
	for _, l := range key {
		if strings.HasPrefix(l, "-----") || len(l) < 16 {
			continue
		}
		if strings.Contains(out, l[:16]) || strings.Contains(out, l[len(l)-16:]) {
			left = append(left, l)
		}
	}
	return left
}

// A private key is masked whatever part of it the text holds, and however its lines are
// written.
func TestSecretsMasksPartOfAPrivateKey(t *testing.T) {
	keys := map[string][]string{"RSA": rsaKey(t), "EC": ecKey(t), "OpenSSH": opensshKey(t)}
	writes := map[string]func([]string) string{
		"plain":      func(l []string) string { return strings.Join(l, "\n") },
		"CRLF":       func(l []string) string { return strings.Join(l, "\r\n") },
		"log prefix": func(l []string) string { return "web-1/app: " + strings.Join(l, "\nweb-1/app: ") },
		"timestamps": func(l []string) string {
			return "2026-01-02T03:04:05Z [web…/app] " + strings.Join(l, "\n2026-01-02T03:04:06Z [web…/app] ")
		},
		"added":       func(l []string) string { return "@@ -0,0 +1,9 @@\n+" + strings.Join(l, "\n+") },
		"removed":     func(l []string) string { return "@@ -1,9 +0,0 @@\n-" + strings.Join(l, "\n-") },
		"YAML diff":   func(l []string) string { return "+  server.pem: |\n+    " + strings.Join(l, "\n+    ") },
		"JSON string": func(l []string) string { return `{"cfg":"` + strings.Join(l, `\n`) + `","n":1}` },
		"nested JSON": func(l []string) string { return `{"m":"{\"cfg\":\"` + strings.Join(l, `\\n`) + `\"}"}` },
		"one line":    func(l []string) string { return "KEY is " + strings.Join(l, " ") },
		"newest first": func(l []string) string {
			r := bytes.Buffer{}
			for i := len(l) - 1; i >= 0; i-- {
				r.WriteString("web: " + l[i] + "\n")
			}
			return r.String()
		},
	}
	parts := map[string]func([]string) []string{
		"whole":     func(l []string) []string { return l },
		"no end":    func(l []string) []string { return l[:len(l)-1] },
		"no start":  func(l []string) []string { return l[1:] },
		"body only": func(l []string) []string { return l[1 : len(l)-1] },
		"last part": func(l []string) []string { return l[len(l)-3:] },
		"start":     func(l []string) []string { return l[:2] },
	}
	for k, key := range keys {
		for w, write := range writes {
			for p, part := range parts {
				t.Run(strings.Join([]string{k, w, p}, "/"), func(t *testing.T) {
					text := write(part(key))
					for _, in := range []string{text, "before\n" + text + "\nafter it all: done\n"} {
						out := Secrets(in)
						if left := kept(out, key); len(left) > 0 {
							t.Fatalf("%d lines of the key are left:\n%s", len(left), out)
						}
						if strings.Contains(in, "done") && !strings.Contains(out, "after it all: done") {
							t.Errorf("the text around the key is gone:\n%s", out)
						}
						if again := Secrets(out); again != out {
							t.Errorf("not stable:\n%s\n%s", out, again)
						}
					}
				})
			}
		}
	}
}

// The lines of a key are found from its marker, whatever their length.
func TestSecretsMasksNarrowKeyLines(t *testing.T) {
	key := rsaKey(t)
	body := strings.Join(key[1:len(key)-1], "")
	var narrow []string
	for i := 0; i < len(body); i += 24 {
		narrow = append(narrow, body[i:min(len(body), i+24)])
	}
	text := strings.Join(narrow, "\n")
	for name, in := range map[string]string{
		"no end":   key[0] + "\n" + text + "\ndone\n",
		"no start": "done\n" + text + "\n" + key[len(key)-1] + "\n",
	} {
		if out := Secrets(in); len(kept(out, narrow)) > 0 || !strings.Contains(out, "done") {
			t.Errorf("%s: got\n%s", name, out)
		}
	}
}

// A whole key becomes one mask, and what follows a part of one is left alone.
func TestSecretsMasksOnlyTheKey(t *testing.T) {
	key := rsaKey(t)
	pgp := "-----BEGIN PGP PRIVATE KEY BLOCK-----\nVersion: GnuPG v2\n\n" + strings.Join(key[1:len(key)-1], "\n") + "\n=aB3d\n-----END PGP PRIVATE KEY BLOCK-----"
	for name, whole := range map[string]string{"RSA": strings.Join(key, "\n"), "PGP": pgp} {
		if out := Secrets("a\n" + whole + "\nb\n"); out != "a\n[REDACTED PRIVATE KEY]\nb\n" {
			t.Errorf("%s: got\n%s", name, out)
		}
	}
	digest := strings.Repeat("3f9a1c7e", 8) + "  release.tar.gz\n"
	if out := Secrets(strings.Join(key[1:], "\n") + "\n" + digest); !strings.HasSuffix(out, "\n"+digest) {
		t.Errorf("the digest after a key is gone:\n%s", out)
	}
}

// Text that looks like base64 and is no key stays readable.
func TestSecretsKeepsTextThatLooksLikeAKey(t *testing.T) {
	cert := make([]byte, 700)
	if _, err := rand.Read(cert); err != nil {
		t.Fatal(err)
	}
	hex64 := func(i int) string { return strings.Repeat(fmt.Sprintf("%08x", 0xdeadbeef-i), 8) }
	b64 := strings.TrimRight(base64.StdEncoding.EncodeToString(cert[:48]), "=")
	for name, text := range map[string]string{
		"certificate":           strings.Join(pemLines(t, "CERTIFICATE", cert), "\n"),
		"start of certificate":  strings.Join(pemLines(t, "CERTIFICATE", cert)[:6], "\n"),
		"end of certificate":    strings.Join(pemLines(t, "CERTIFICATE", cert)[6:], "\n"),
		"public key":            strings.Join(pemLines(t, "PUBLIC KEY", cert[:290]), "\n"),
		"image digests":         "image: ghcr.io/acme/web@sha256:" + hex64(0) + "\nimage: ghcr.io/acme/api@sha256:" + hex64(1) + "\n",
		"bare digests":          hex64(0) + "\n" + hex64(1) + "\n" + hex64(2) + "\n",
		"git SHAs":              "4c1a3f1f2e0b9d8c7a6b5c4d3e2f1a0b9c8d7e6f\n1c84a33f2e0b9d8c7a6b5c4d3e2f1a0b9c8d7e6f\n",
		"container IDs":         "containerd://" + hex64(0) + "\ncontainerd://" + hex64(1) + "\n",
		"long resource names":   "observability-victoria-metrics-k8s-stack-kube-state-metrics-7d9f8b6c5d-x2x9k\nobservability-victoria-metrics-k8s-stack-grafana-operator-6b7f9c8d5f-q8z7w\n",
		"URLs":                  "GET https://cdn.example.com/assets/" + b64 + "\nGET https://cdn.example.com/assets/" + b64 + "\n",
		"in-cluster URLs":       "GET http://bucket/AbC123/dEf456/" + b64[:40] + "\nGET http://bucket/AbC123/dEf456/" + b64[:40] + "\n",
		"signed URL parameters": "GET /o?sig=" + b64 + "&x=1\nGET /o?sig=" + b64 + "&x=2\n",
		"integrity hashes":      "sha384-" + b64 + "\nsha384-" + b64 + "\n",
		"paths":                 "/usr/share/zoneinfo/America/Argentina/ComodRivadaviaAndMoreOfThisPath\n/opt/bitnami/kafka/libs/internals/generated/SomeVeryLongGeneratedName\n",
		"Java stack trace":      "\tat com.example.checkout.internal.payment.PaymentGatewayClient.authorize(PaymentGatewayClient.java:214)\n\tat com.example.checkout.internal.payment.PaymentService.pay(PaymentService.java:88)\n",
		"Go stack trace":        "github.com/acme/checkout/internal/payment.(*Client).Authorize(0xc0001a2000, {0x1a2b3c, 0xc0002b4000})\n\t/go/src/github.com/acme/checkout/internal/payment/client.go:214 +0x1b4\n",
		"one base64 line":       "cursor " + b64 + "\nnext page\n",
		"ordinary words":        "a key was found\nPRIVATE KEY not loaded\nERROR\ndone\n",
	} {
		t.Run(name, func(t *testing.T) {
			if out := Secrets(text); out != text {
				t.Errorf("got\n%s\nwant\n%s", out, text)
			}
		})
	}
}

// Lines that a tool is about to choose from are masked without changing their number.
func TestPrivateKeyLines(t *testing.T) {
	key := rsaKey(t)
	in := append(append([]string{"start"}, key...), "a message\nof two lines", "done")
	want := append([]string(nil), in...)
	out := PrivateKeyLines(in)
	if len(out) != len(in) {
		t.Fatalf("%d lines in, %d out", len(in), len(out))
	}
	if left := kept(strings.Join(out, "\n"), key); len(left) > 0 {
		t.Errorf("%d lines of the key are left", len(left))
	}
	for i, l := range in {
		if l != want[i] {
			t.Fatal("the input was changed")
		}
	}
	for _, i := range []int{0, len(in) - 2, len(in) - 1} {
		if out[i] != in[i] {
			t.Errorf("line %d: got %q, want %q", i, out[i], in[i])
		}
	}
}
