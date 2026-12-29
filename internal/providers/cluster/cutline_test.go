// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"strings"
	"testing"
)

// A line that is cut keeps no part of a secret: the end of a token may be missing, or the
// kind that tells an object is a Secret.
func TestReadLogLinesCutsNoSecret(t *testing.T) {
	const token = "ghp_Zk3mQ8vT1xW5yB7nC9dF2gH4jL6pR0sUaE"
	object := `{"apiVersion":"v1","data":{"a":"QUJDREVGR0hJSktMTU5PUA==",`
	for name, tc := range map[string]struct{ line, gone, kept string }{
		"token": {strings.Repeat("ok ", (maxLogLineBytes-20)/3) + "token is " + token, token[:6], "ok ok"},
		"object": {strings.Repeat("ok ", (maxLogLineBytes-2*len(object))/3) + object + strings.Repeat(`"b":"QUJD",`, 200) + `},"kind":"Secret"}`,
			"QUJD", `"apiVersion":"v1"`},
	} {
		t.Run(name, func(t *testing.T) {
			got := readLogLines(strings.NewReader(tc.line+"\nnext\n"), "web/app")
			if len(got) != 2 || got[1].Message != "web/app: next" {
				t.Fatalf("got %d lines", len(got))
			}
			m := got[0].Message
			if strings.Contains(m, tc.gone) {
				t.Errorf("part of a secret is left: …%s", m[len(m)-200:])
			}
			if !strings.Contains(m, tc.kept) || !strings.HasSuffix(m, " … [line cut]") || got[0].Gap == "" {
				t.Errorf("got …%s (gap %q)", m[len(m)-200:], got[0].Gap)
			}
		})
	}
}
