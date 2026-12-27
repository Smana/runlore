// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"encoding/json"
	"testing"
)

func TestEmails(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "jane.doe@example.com", "[email]"},
		{"arn", "arn:aws:sts::123456789012:assumed-role/Admin/jane.doe@example.com", "arn:aws:sts::123456789012:assumed-role/Admin/[email]"},
		{"angle brackets", "Jane <jane.doe@example.com>", "Jane <[email]>"},
		{"mailto", "<mailto:jane.doe@example.com|Jane>", "<mailto:[email]|Jane>"},
		{"upper case", "JANE.DOE@EXAMPLE.COM", "[email]"},
		{"full stop", "Ask jane.doe@example.com.", "Ask [email]."},
		{"twice", "jane@example.com, john@example.org", "[email], [email]"},
		{"colon after", "jane@example.com: deleted the pod", "[email]: deleted the pod"},
		{"diff line", "+jane@example.com", "+[email]"},
		{"italic", "_jane@example.com_", "_[email]_"},
		{"accent and apostrophe", "rené.o'brien@example.com", "[email]"},
		{"plus tag", "jane+oncall@example.co.uk", "[email]"},
		{"digit domain", "jane@163.example", "[email]"},
		{"github noreply", "1234+jane@users.noreply.github.com", "[email]"},
		{"azure guest", "jane_example.org#EXT#@tenant.example.com", "[email]"},
		{"url query", "https://x.example/search?user=jane@example.com", "https://x.example/search?user=[email]"},
		{"address as url user", "https://jane%40example.com@git.example.org/r", "https://[email]@git.example.org/r"},
		{"url encoded", "?user=jane%40example.com&x=1", "?user=[email]&x=1"},
		{"json escape", `{"cause":"\u003cjane@example.com\u003e"}`, `{"cause":"\u003c[email]\u003e"}`},
		{"escaped newline", `a\njane@example.com`, `a\n[email]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Emails(c.in); got != c.want {
				t.Errorf("Emails(%q) = %q, want %q", c.in, got, c.want)
			}
			if got := Emails(c.want); got != c.want {
				t.Errorf("not idempotent: %q became %q", c.want, got)
			}
		})
	}
	if got := Emails(`"\u003cjane@example.com\u003e"`); !json.Valid([]byte(got)) {
		t.Errorf("masking broke JSON: %s", got)
	}
}

func TestEmailsKept(t *testing.T) {
	for _, in := range []string{
		"git@github.com:org/repo",
		"ssh://git@host.example.com/x",
		"ssh://deploy@host.example.com:22/x",
		"deploy@host.example.com:/srv/app",
		"deploy@host.example.com:org/repo.git",
		"x@p.iam.gserviceaccount.com",
		"serviceAccount:123456-compute@developer.gserviceaccount.com",
		"image@sha256:4e1f0c2b9d",
		"registry.example.com/app:v1.2.3@sha256:4e1f0c2b9d",
		"pkg@1.2.3",
		"pkg@1.2.3-rc.one",
		"golang.org/x/net@v0.1.0",
		"main@sha1:0123abc",
		"getty@tty1.service",
		"user@1000.slice",
		"systemd-fsck@dev-sda1.service",
		"logo@2x.png",
		"@runlore",
		"@jane:example.org",
		"user@host",
		"kubernetes-admin@kubernetes",
		"root@node-1.eu-west-1.compute.internal",
		"ec2-user@bastion.example.com",
		"noreply@github.com",
		"web@apps.svc.cluster.local",
		"npm i @types/node@20.1.0",
	} {
		if got := Emails(in); got != in {
			t.Errorf("Emails(%q) = %q, want it unchanged", in, got)
		}
	}
}

func TestEmailsAdded(t *testing.T) {
	cases := []struct{ name, before, after, want string }{
		{"added", "a jane@example.com\n", "a jane@example.com\nb john@example.org\n", "a jane@example.com\nb [email]\n"},
		{"added again", "a jane@example.com\n", "a jane@example.com\nb jane@example.com\n", "a jane@example.com\nb [email]\n"},
		{"rewritten line", "status: active # jane@example.com\n", "status: retired # jane@example.com\n", "status: retired # jane@example.com\n"},
		{"new file", "", "by jane@example.com", "by [email]"},
		{"moved", "x jane@example.com\ny\n", "y\nx jane@example.com\n", "y\nx jane@example.com\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := string(EmailsAdded([]byte(c.before), []byte(c.after))); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestEmailsBody(t *testing.T) {
	type entry struct {
		Path    string  `json:"path"`
		Message string  `json:"message"`
		SHA     *string `json:"sha"`
	}
	in := map[string]any{
		"body":    "by jane@example.com",
		"content": "jane@example.com",
		"kept":    Verbatim("jane@example.com"),
		"labels":  []string{"jane@example.com"},
		"tree":    []entry{{Path: "a@example.com", Message: "jane@example.com"}},
		"n":       9007199254740993,
	}
	b, err := json.Marshal(EmailsBody(in))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"body":"by [email]","content":"jane@example.com","kept":"jane@example.com","labels":["[email]"],"n":9007199254740993,"tree":[{"message":"[email]","path":"a@example.com","sha":null}]}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}
