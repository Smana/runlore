// SPDX-License-Identifier: Apache-2.0

package redact

// Email addresses name people. They are hidden in what goes to Git and nowhere else (the model
// and the chat need to know whom to ask), so Secrets does not apply these rules.

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

const emailMask = "[email]"

var (
	// #EXT# is how Azure spells a guest; %40 is "@" in a URL.
	emailRe = regexp.MustCompile(`([\p{L}\p{N}_%+.\-]+(?:['’][\p{L}\p{N}_%+.\-]+)*(?:#EXT#)?)(?:@|%40)([\p{L}\p{N}\-]+(?:\.[\p{L}\p{N}\-]+)+)`)
	// A mask written into a JSON string must not eat half of an escape.
	escapeRe  = regexp.MustCompile(`^(?:u[0-9a-fA-F]{4}|[bfnrt])`)
	tldRe     = regexp.MustCompile(`^(?:\p{L}{2,}|xn--[a-z0-9-]+)$`)
	versionRe = regexp.MustCompile(`^(?:v?\d+\.\d+|\d+x\.)`) // pkg@1.2.3-rc.one, logo@2x.png
	remoteRe  = regexp.MustCompile(`^:(?:[/~]|[\w.\-]+/)`)   // scp syntax: user@host:path
)

// Accounts that are a machine's, whatever host follows.
var machineUsers = []string{"git", "root", "ubuntu", "ec2-user", "noreply", "no-reply"}

// Domains no person has mail at: service accounts, private networks, clusters.
var machineDomains = []string{".gserviceaccount.com", ".local", ".internal", ".svc", ".lan", ".localdomain", ".arpa"}

var systemdUnits = []string{"service", "socket", "timer", "mount", "automount", "target", "slice", "scope", "device", "path", "swap"}

// Emails replaces the email addresses of people with "[email]". Addresses that name a
// machine are kept: git@host, service accounts, digests, versions, systemd units.
func Emails(s string) string {
	return maskEmails(s, func(string) bool { return false })
}

// maskEmails is Emails, leaving in place the addresses keep claims.
func maskEmails(s string, keep func(address string) bool) string {
	if !strings.Contains(s, "@") && !strings.Contains(s, "%40") {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range emailRe.FindAllStringSubmatchIndex(s, -1) {
		from, to := m[2], m[5]
		if from > 0 && s[from-1] == '\\' {
			from += len(escapeRe.FindString(s[from:m[3]]))
		}
		// Punctuation in front is the text's: a diff's "+", Markdown's "_".
		from += m[3] - from - len(strings.TrimLeft(s[from:m[3]], ".+-_%"))
		domain := strings.TrimRight(s[m[4]:to], "-")
		to = m[4] + len(domain)
		if from >= m[3] {
			continue
		}
		if !personal(s[:from], s[from:m[3]], domain, s[to:]) {
			// A login that is itself an address, before a host: https://jane%40host@server.
			if user := s[from:m[3]]; strings.Contains(user, "%40") {
				b.WriteString(s[last:from])
				b.WriteString(maskEmails(user, keep))
				last = m[3]
			}
			continue
		}
		if keep(s[from:to]) {
			continue
		}
		b.WriteString(s[last:from])
		b.WriteString(emailMask)
		last = to
	}
	b.WriteString(s[last:])
	return b.String()
}

// personal reports whether local@domain, found between before and after, is a person's address.
func personal(before, local, domain, after string) bool {
	domain = strings.ToLower(domain)
	tld := domain[strings.LastIndexByte(domain, '.')+1:]
	switch {
	case !tldRe.MatchString(tld), versionRe.MatchString(domain), slices.Contains(systemdUnits, tld):
		return false
	case slices.Contains(machineUsers, strings.ToLower(local)):
		return false
	case slices.ContainsFunc(machineDomains, func(d string) bool { return strings.HasSuffix(domain, d) }):
		return false
	case strings.HasSuffix(before, "://"), remoteRe.MatchString(after): // a URL's userinfo, scp
		return false
	}
	return true
}

// EmailsAdded hides the addresses in the text after adds to before, a file RunLore edits.
// A line that was there is left as it is, and so is an address a rewritten line already had.
func EmailsAdded(before, after []byte) []byte {
	unchanged := map[string]int{}
	for _, l := range bytes.Split(before, []byte("\n")) {
		unchanged[string(l)]++
	}
	lines := strings.Split(string(after), "\n")
	added := make([]bool, len(lines))
	for i, l := range lines {
		if unchanged[l] > 0 {
			unchanged[l]--
		} else {
			added[i] = true
		}
	}
	had := map[string]int{} // addresses of the lines that are gone
	for l, n := range unchanged {
		for _, a := range emailRe.FindAllString(l, -1) {
			had[strings.TrimLeft(a, ".+-_%")] += n
		}
	}
	keep := func(address string) bool {
		if had[address] == 0 {
			return false
		}
		had[address]--
		return true
	}
	for i := range lines {
		if added[i] {
			lines[i] = maskEmails(lines[i], keep)
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// EmailsEdit makes an edit of a file publish no address of its own. Run over its own result
// it reports no change, so a retried edit still sees that it landed.
func EmailsEdit(edit func([]byte) ([]byte, bool, error)) func([]byte) ([]byte, bool, error) {
	return func(raw []byte) ([]byte, bool, error) {
		out, changed, err := edit(raw)
		if err != nil || !changed {
			return out, changed, err
		}
		out = EmailsAdded(raw, out)
		return out, !bytes.Equal(out, raw), nil
	}
}

// EmailsIn returns a copy of v with Emails applied to every string it holds, except fields
// named Path, which name files that already exist. v itself is not changed.
func EmailsIn[T any](v T) T {
	out := reflect.New(reflect.TypeFor[T]()).Elem()
	out.Set(hidden(reflect.ValueOf(&v).Elem()))
	return out.Interface().(T)
}

func hidden(v reflect.Value) reflect.Value {
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	switch v.Kind() {
	case reflect.String:
		out.SetString(Emails(v.String()))
	case reflect.Pointer:
		if !v.IsNil() {
			p := reflect.New(v.Type().Elem())
			p.Elem().Set(hidden(v.Elem()))
			out.Set(p)
		}
	case reflect.Slice:
		if !v.IsNil() {
			s := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			for i := range v.Len() {
				s.Index(i).Set(hidden(v.Index(i)))
			}
			out.Set(s)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() && f.Name != "Path" {
				out.Field(i).Set(hidden(v.Field(i)))
			}
		}
	}
	return out
}

// Verbatim is a string of a forge request that EmailsBody leaves alone: text that is already
// in the repository, sent back with only an addition masked.
type Verbatim string

// wireKeys are the request fields that hold file bytes or name a ref or a file, not prose.
var wireKeys = []string{
	"content", "sha", "ref", "head", "base", "branch", "start_branch", "source_branch",
	"target_branch", "path", "file_path", "previous_path", "last_commit_id",
}

// EmailsBody applies Emails to every string of a forge request body, before it is encoded.
// A field is masked unless it is listed in wireKeys, so a new text field needs no change here.
// File content is the caller's to mask (EmailsIn, EmailsAdded): only it knows what was there.
func EmailsBody(body any) any {
	switch v := body.(type) {
	case nil, bool, int, int64, float64, json.Number, Verbatim:
		return v
	case string:
		return Emails(v)
	case []string:
		return EmailsIn(v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = EmailsBody(e)
		}
		return out
	case []map[string]any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = EmailsBody(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			if slices.Contains(wireKeys, k) {
				out[k] = e
			} else {
				out[k] = EmailsBody(e)
			}
		}
		return out
	}
	// A struct or another slice: walk its JSON form, so that nothing goes out unread.
	b, err := json.Marshal(body)
	if err != nil {
		return body // the caller's own Marshal reports it
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var generic any
	if d.Decode(&generic) != nil {
		return body
	}
	return EmailsBody(generic)
}
