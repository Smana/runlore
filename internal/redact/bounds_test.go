// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fill repeats unit up to n bytes, between head and tail.
func fill(n int, head, unit, tail string) string {
	return head + strings.Repeat(unit, max(0, n-len(head)-len(tail))/len(unit)) + tail
}

// count joins the lines f returns until n bytes are written.
func count(n int, head string, f func(i int) string) string {
	var b strings.Builder
	b.WriteString(head)
	for i := 0; b.Len() < n; i++ {
		b.WriteString(f(i))
	}
	return b.String()
}

// largeInputs are dense inputs for every pass of Secrets, each n bytes long.
var largeInputs = []struct {
	name string
	text func(n int) string
}{
	{"plain log lines", func(n int) string {
		return count(n, "", func(i int) string {
			return fmt.Sprintf("2026-01-02T03:04:05Z level=info msg=\"request %d served\"\n", i)
		})
	}},
	{"one long word", func(n int) string { return fill(n, "", "a", "") }},
	{"one long base64 line", func(n int) string { return fill(n, "", "QUJD0x9z", "") }},
	{"base64 lines", func(n int) string { return fill(n, "", strings.Repeat("QUJD0x9z", 8)+"\n", "") }},
	{"key headers without an end", func(n int) string { return fill(n, "", "-----BEGIN RSA PRIVATE KEY-----\n", "") }},
	{"key ends without a header", func(n int) string { return fill(n, "", "-----END RSA PRIVATE KEY-----\n", "") }},
	{"key headers and lines", func(n int) string {
		return fill(n, "", "-----BEGIN RSA PRIVATE KEY-----\n"+strings.Repeat("QUJD0x9z", 8)+"\n", "")
	}},
	{"token prefixes", func(n int) string { return fill(n, "", "eyJaaaaaaaa.eyJghp_glpat-sk-xoxb-AKIAya29.AIza", "") }},
	{"tokens", func(n int) string { return fill(n, "", "ghp_"+strings.Repeat("a", 36)+" ", "") }},
	{"URL credentials", func(n int) string { return fill(n, "", "a://b:c", "@") }},
	{"schemes", func(n int) string { return fill(n, "", "a+b.c-", "") }},
	{"sensitive keys, no value", func(n int) string { return fill(n, "", "password", "") }},
	{"sensitive pairs", func(n int) string { return fill(n, "", "token=abc ", "") }},
	{"sensitive keys and spaces", func(n int) string { return fill(n, "", "token            ", "") }},
	{"open quotes", func(n int) string { return fill(n, "", `token="a\" `, "") }},
	{"open single quotes", func(n int) string { return fill(n, "", `token="a token='b `, "") }},
	{"escaped pairs", func(n int) string { return fill(n, "", `\"token\":\"a`, "") }},
	{"escaped pairs, deep", func(n int) string { return fill(n, `{token`, `\`, `":\"a`) }},
	{"flags", func(n int) string { return fill(n, "", "--token a ", "") }},
	{"flag parts", func(n int) string { return fill(n, " --", "a-", "") }},
	{"authorization", func(n int) string { return fill(n, "", "authorization apikey ", "") }},
	{"JSON data after a Secret", func(n int) string { return fill(n, `{"kind":"Secret"}{`, `"data":{},`, "") }},
	{"JSON data, nested", func(n int) string { return fill(n, `{"kind":"Secret"}`, `{"data":`, "") }},
	{"JSON data, escaped", func(n int) string { return fill(n, `{\"kind\":\"Secret\"}{`, `\"data\":{},`, "") }},
	{"JSON Secrets", func(n int) string { return fill(n, "", `{"kind":"Secret","data":{"a":"QUJDREVGR0g="}}`, "") }},
	{"JSON Secret, numbers", func(n int) string { return fill(n, `{"kind":"Secret","data":{`, `"a":1,`, `}}`) }},
	{"JSON Secret, distinct values", func(n int) string {
		return count(n, `{"kind":"Secret","data":{`, func(i int) string { return fmt.Sprintf(`"k":"v%06d",`, i) })
	}},
	{"JSON Secret, long escapes", func(n int) string {
		esc := strings.Repeat(`\`, n/3)
		return `{"kind":"Secret",` + esc + `"data":{` + esc + `:` + strings.Repeat("1,:", n/9)
	}},
	{"JSON Secret, closing braces", func(n int) string { return fill(n, `{"kind":"Secret","data":{`, "}", "") }},
	{"YAML Secrets", func(n int) string { return fill(n, "", "kind: Secret\ndata:\n  a: QUJDREVGR0g=\n---\n", "") }},
	{"YAML Secrets, no separator", func(n int) string { return fill(n, "", "kind: Secret\ndata:\n  a: QUJD\n", "") }},
	{"YAML Secrets, nested", func(n int) string {
		return count(n, "", func(i int) string { return strings.Repeat(" ", i) + "kind: Secret\n" })
	}},
	{"YAML Secrets, nested over blank lines", func(n int) string {
		return count(n/2, "", func(i int) string { return strings.Repeat(" ", i) + "kind: Secret\n" }) + strings.Repeat("\n", n/2)
	}},
	{"YAML Secrets, nested over deep lines", func(n int) string {
		deep := 0
		nested := count(n/2, "", func(i int) string { deep = i; return strings.Repeat(" ", i) + "kind: Secret\n" })
		return fill(n, nested, strings.Repeat(" ", deep+1)+"a\n", "")
	}},
	{"YAML Secret among other kinds", func(n int) string { return fill(n, "kind: Secret\n", "kind: ConfigMap\ndata:\n  a: b\n", "") }},
	{"YAML Secret, data blocks", func(n int) string { return fill(n, "kind: Secret\n", "data:\n", "") }},
	{"YAML Secret, distinct values", func(n int) string {
		return count(n, "kind: Secret\nstringData:\n", func(i int) string { return fmt.Sprintf("  k: v%06d\n", i) })
	}},
	{"YAML Secret, distinct values in the text", func(n int) string {
		return count(n/2, "kind: Secret\nstringData:\n", func(i int) string { return fmt.Sprintf("  k: aaaaaaa%06d\n", i) }) +
			"---\n" + strings.Repeat("a", n/2)
	}},
	{"YAML Secret, values of growing length", func(n int) string {
		return count(n/2, "kind: Secret\nstringData:\n", func(i int) string { return "  k: " + strings.Repeat("a", 6+i) + "\n" }) +
			"---\n" + strings.Repeat("a", n/2)
	}},
	{"YAML Secret, flow mapping", func(n int) string {
		return count(n, "kind: Secret\ndata: {", func(i int) string { return fmt.Sprintf("k: v%06d, ", i) })
	}},
	{"diff of Secrets", func(n int) string { return fill(n, "@@ -1 +1 @@\n", "+kind: Secret\n+data:\n+  a: QUJDREVGR0g=\n", "") }},
	{"base64 of a Secret's values", func(n int) string {
		return count(n, "kind: Secret\ndata:\n", func(i int) string {
			return "  k: " + base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "value-%06d", i)) + "\n"
		})
	}},
}

// The time Secrets takes grows with the length of the text, whatever it holds: four times
// the text may not take six times as long. A noisy machine gets five tries.
func TestSecretsTimeIsLinear(t *testing.T) {
	small, large := 64<<10, 256<<10
	if raceEnabled {
		small, large = small/16, large/16 // the race detector makes regexps ten times slower
	}
	const tooLong = time.Minute
	timed := func(s string) time.Duration {
		done := make(chan time.Duration, 1)
		go func() {
			start := time.Now()
			Secrets(s)
			done <- time.Since(start)
		}()
		select {
		case d := <-done:
			return d
		case <-time.After(tooLong):
			return tooLong
		}
	}
	for _, in := range largeInputs {
		t.Run(in.name, func(t *testing.T) {
			var a, b time.Duration
			for range 5 {
				a, b = timed(in.text(small)), timed(in.text(large))
				if b < 6*a || b == tooLong {
					break
				}
			}
			if b >= 6*a || b == tooLong {
				t.Errorf("%d KiB take %v, %d KiB take %v", small>>10, a, large>>10, b)
			}
		})
	}
}

// A mask is longer than a short value, so the text may grow, but only so much.
func TestSecretsOutputIsBounded(t *testing.T) {
	const size = 8 << 10
	for _, in := range largeInputs {
		if n := len(Secrets(in.text(size))); n > 12*size {
			t.Errorf("%s: %d bytes in, %d out", in.name, size, n)
		}
	}
}

// windows are the parts of v that would give it away.
func windows(v string) []string {
	const n = 6
	var out []string
	for i := 0; i+n <= len(v); i++ {
		out = append(out, v[i:i+n])
	}
	return out
}

// Wherever the text is cut, no part of a secret is left on either side.
func TestSecretsWithinSplitsNoSecret(t *testing.T) {
	key := rsaKey(t)
	const token, pass, word = "ghp_Zk3mQ8vT1xW5yB7nC9dF2gH4jL6pR0sUaE", "Vx7Kq2Wm9Tz4", "Jd5Hs8Lp3Rb6"
	secrets := map[string]struct {
		text  string
		parts []string
	}{
		"token":            {"found " + token + " here\n", []string{token}},
		"pair":             {"password: " + pass + word + "\n", []string{pass + word}},
		"URL with a comma": {"dsn is postgres://app:" + pass + "," + word + "@db.svc:5432/x\n", []string{pass, word}},
		"quoted pair":      {`password="` + pass + ", " + word + "\"\n", []string{pass, word}},
		"single quotes":    {`password='` + pass + ", " + word + "'\n", []string{pass, word}},
		"next line":        {"password:\n\n  " + pass + "\nuser: me\n", []string{pass}},
		"bearer next line": {"Authorization: Bearer\n" + token[4:] + "\n", []string{token[4:]}},
		"URL":              {"dsn is postgres://app:" + pass + "@db.svc:5432/x\n", []string{pass}},
		"JSON":             {`{"level":"info","password":"` + pass + ", " + word + `","n":1}` + "\n", []string{pass, word}},
		"escaped JSON":     {`{"m":"{\"password\":\"` + pass + ", " + word + `\",\"n\":1}"}` + "\n", []string{pass, word}},
		"private key":      {strings.Join(key, "\n") + "\n", key[1 : len(key)-1]},
		"Secret":           {"apiVersion: v1\ndata:\n  a: " + token[4:] + "\nkind: Secret\n", []string{token[4:]}},
	}
	const limit = 1 << 10
	step := 5
	if raceEnabled {
		step = 47
	}
	for name, sec := range secrets {
		fillers := map[string]string{"lines": "level=info msg=ok\n"}
		if strings.Count(sec.text, "\n") == 1 {
			fillers["words"], fillers["fields"] = "ok yes ", `"a":"b c","d":1,`
		}
		for kind, filler := range fillers {
			t.Run(name+"/"+kind, func(t *testing.T) {
				text := strings.TrimSuffix(sec.text, "\n")
				if kind == "lines" {
					text = sec.text
				}
				long := strings.Repeat(filler, 3*limit/len(filler))
				for shift := 0; shift < limit/2; shift += step {
					// The secret straddles the end of what is kept, then its start.
					before := strings.Repeat(" ", shift%len(filler)) + strings.Repeat(filler, shift/len(filler))
					for _, in := range []string{before + text + long, long + text + before} {
						head, tail, cut := SecretsWithin(in, limit)
						if name != "Secret" && cut == 0 {
							t.Fatal("nothing was cut")
						}
						for _, p := range sec.parts {
							for _, w := range windows(p) {
								if strings.Contains(head, w) || strings.Contains(tail, w) {
									t.Fatalf("shift %d: %q of the secret is left:\n…%s\n===\n%s…", shift, w,
										head[max(0, len(head)-200):], tail[:min(200, len(tail))])
								}
							}
						}
					}
				}
			})
		}
	}
}

func TestSecretsWithin(t *testing.T) {
	lines := func(n int) string {
		return count(n, "", func(i int) string { return fmt.Sprintf("line %06d\n", i) })
	}
	t.Run("a text that fits is redacted whole", func(t *testing.T) {
		in := lines(900) + "password: hunter2horse\n"
		head, tail, cut := SecretsWithin(in, 1000)
		if head != Secrets(in) || tail != "" || cut != 0 {
			t.Errorf("got %q, %q, %d", head, tail, cut)
		}
	})
	t.Run("a longer one keeps whole lines of its start and its end", func(t *testing.T) {
		in := lines(100_000)
		head, tail, cut := SecretsWithin(in, 1000)
		if !strings.HasPrefix(in, head) || !strings.HasSuffix(in, tail) || !strings.HasSuffix(head, "\n") || !strings.HasPrefix(tail, "line ") {
			t.Errorf("got %q and %q", head, tail)
		}
		if len(head)+cut+len(tail) != len(in) {
			t.Errorf("%d + %d + %d bytes, want %d", len(head), cut, len(tail), len(in))
		}
		if len(head) < 400 || len(tail) < 400 || len(head)+len(tail) > 1000 {
			t.Errorf("kept %d and %d bytes of 1000", len(head), len(tail))
		}
	})
	t.Run("one long line of JSON keeps whole fields", func(t *testing.T) {
		in := "[" + count(100_000, "", func(i int) string { return fmt.Sprintf(`{"id":%d,"name":"a, b"},`, i) }) + "{}]"
		head, tail, cut := SecretsWithin(in, 1000)
		if !strings.HasSuffix(head, `"a, b"},`) || !strings.HasPrefix(tail, `{"id":`) || cut == 0 {
			t.Errorf("got …%q and %q…", head[max(0, len(head)-40):], tail[:min(40, len(tail))])
		}
	})
	t.Run("one long word is left out", func(t *testing.T) {
		head, tail, cut := SecretsWithin(strings.Repeat("aB3dE5g8", 1000), 1000)
		if head != "" || tail != "" || cut != 8000 {
			t.Errorf("got %q, %q, %d", head, tail, cut)
		}
	})
	t.Run("a text with a Secret is read whole", func(t *testing.T) {
		in := "apiVersion: v1\ndata:\n" + count(20_000, "", func(i int) string { return fmt.Sprintf("  k%d: dmFsdWUt%06d\n", i, i) }) + "kind: Secret\n"
		head, tail, cut := SecretsWithin(in, 1000)
		if strings.Contains(head+tail, "dmFsdWUt") || cut != 0 {
			t.Errorf("cut %d, got %.200q", cut, head)
		}
	})
	t.Run("a text with a Secret too large to read is withheld", func(t *testing.T) {
		in := lines(2<<20) + `{\"kind\":\"Secret\"}`
		head, tail, cut := SecretsWithin(in, 1000)
		if strings.Contains(head+tail, "line") || cut != len(in) || !strings.Contains(head, "withheld") {
			t.Errorf("cut %d, got %.200q", cut, head+tail)
		}
	})
}

// A line cut by its reader has lost what comes after: the end of a token, the kind of an
// object.
func TestCutLine(t *testing.T) {
	const token = "ghp_Zk3mQ8vT1xW5yB7nC9dF2gH4jL6pR0sUaE"
	for name, tc := range map[string]struct{ in, want string }{
		"half a token":     {"found " + token[:12], "found "},
		"words":            {"level=info msg=ok done", "level=info msg=ok "},
		"a long blob":      {"x " + strings.Repeat("a", 4096), "x " + strings.Repeat("a", 4096)},
		"no space":         {"abc", "abc"},
		"an object":        {`{"apiVersion":"v1","data":{"a":"QUJDREVGR0g=","b":"SElKS`, `{"apiVersion":"v1","data":{"a":"[REDACTED]","b":"`},
		"an escaped one":   {`{\"apiVersion\":\"v1\",\"data\":{\"a\":\"QUJDREVGR0g=\",`, `{\"apiVersion\":\"v1\",\"data\":{\"a\":\"[REDACTED]\",`},
		"another kind":     {`{"kind":"ConfigMap","apiVersion":"v1","data":{"a":"b c",`, `{"kind":"ConfigMap","apiVersion":"v1","data":{"a":"b c",`},
		"an ordinary data": {`{"level":"info","data":{"a":"b c",`, `{"level":"info","data":{"a":"b c",`},
	} {
		if got := CutLine(tc.in); got != tc.want {
			t.Errorf("%s: got %.80q, want %.80q", name, got, tc.want)
		}
	}
}
