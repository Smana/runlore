// SPDX-License-Identifier: Apache-2.0

// Package redact masks secret-shaped values in free text before it crosses a
// trust boundary — specifically before tool output (pod/controller logs, git
// diffs, status/event messages) is fed to the LLM provider, from where the
// model's quoted evidence would otherwise flow on into a (possibly public) KB
// pull request and chat. It is deliberately HIGH-PRECISION: it targets clearly
// secret-shaped tokens and sensitive key=value pairs, masking the *value* while
// preserving surrounding structure (the key name, the diff line) so the
// investigation can still reason ("the password field changed") without the
// secret leaving the boundary. It is not a guarantee — redaction is a mitigation,
// not a substitute for not logging secrets.
package redact

import (
	"encoding/base64"
	"regexp"
	"strings"
)

const mask = "[REDACTED]"

type rule struct {
	re   *regexp.Regexp
	repl string // may reference ${1}, ${2}
}

// privateKeyRE matches a whole PEM private key block (RSA/EC/OPENSSH/PGP/…);
// maskKeyParts takes what is left of one.
var privateKeyRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)

// rules run in order; each is independent and idempotent over already-masked text.
var rules = []rule{
	// JWT (header.payload.signature, base64url).
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), mask},
	// GitHub tokens (ghp_/gho_/ghu_/ghs_/ghr_).
	{regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`), mask},
	// GitHub fine-grained personal access token.
	{regexp.MustCompile(`\bgithub_pat_[0-9A-Za-z_]{22,}\b`), mask},
	// GitLab tokens: personal/project/group access tokens (glpat-), CI/CD job
	// tokens (glcbt-), runner authentication tokens (glrt-), pipeline trigger
	// tokens (glptt-), and feed tokens (glft-) all share this prefixed-random-
	// suffix shape. The forge client sends this value as the PRIVATE-TOKEN
	// header on every request — this rule is the backstop that keeps it from
	// reaching a log even if it ever ends up quoted in tool output or an error.
	// The suffix class includes '.' because GitLab's newer ROUTABLE tokens embed
	// dot-separated segments (`glpat-<payload>.<version>.<crc>`); without it the
	// mask would stop at the first dot and leak the rest of the token verbatim.
	// The trailing \b still anchors the match, so a sentence-ending period after
	// a non-routable token is not swallowed (the engine backtracks off it).
	{regexp.MustCompile(`\bgl(?:pat|cbt|rt|ptt|ft)-[A-Za-z0-9_.-]{20,}\b`), mask},
	// OpenAI / Anthropic-style keys (anchored so a benign "sk-" inside a word
	// like "task-management" is not matched).
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`), mask},
	// Stripe live keys (secret / restricted).
	{regexp.MustCompile(`\b(?:sk|rk)_live_[0-9A-Za-z]{16,}\b`), mask},
	// Google OAuth access token.
	{regexp.MustCompile(`\bya29\.[0-9A-Za-z_-]{20,}`), mask},
	// Slack tokens.
	{regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`), mask},
	// AWS access key id.
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), mask},
	// AWS secret access key, but ONLY when an AWS context cue is adjacent. The
	// ':' / '=' separated forms (aws_secret_access_key=..., "SecretAccessKey":
	// "...") are already covered by the generic key=value rule below; this adds
	// the whitespace-separated case while deliberately NOT introducing a bare
	// [A-Za-z0-9/+]{40} rule, which would false-positive on git SHAs and
	// base64 log blobs.
	{regexp.MustCompile(`(?i)(aws[_-]?secret[_-]?access[_-]?key\s+)[A-Za-z0-9/+]{40}\b`), `${1}[REDACTED]`},
	// Google API key.
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), mask},
	// Credentials in a URL: scheme://user:PASSWORD@host → mask the password.
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:@/]*:)[^\s@/]+(@)`), `${1}[REDACTED]${2}`},
	// HTTP auth header tokens — keep the scheme, mask the credential.
	{regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{12,}`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(basic\s+)[A-Za-z0-9+/=]{8,}`), `${1}[REDACTED]`},
	// ApiKey is Elasticsearch/OpenSearch's own auth scheme (Authorization: ApiKey
	// <base64 id:key>) — the documented workaround for an ES API key, which
	// (unlike a bearer token) has no recognizable prefix of its own to match on.
	//
	// Two rules, deliberately, because "apikey" is also an ordinary English-ish
	// word that shows up in prose all over log lines, runbooks and findings. A
	// single `(?i)(apikey\s+)[A-Za-z0-9+/=]{8,}` rule masked ANY 8+ character
	// word following it — "apikey rotation policy" became "apikey [REDACTED]
	// policy" and "see the ApiKey documentation page" became "ApiKey [REDACTED]
	// page". Planting spurious [REDACTED] markers in a finding is not a safe
	// failure: it makes the investigation output look like it leaked a secret and
	// destroys otherwise-correct text.
	//
	//  1. With the Authorization-header context, ANY credential shape is masked —
	//     "Authorization: ApiKey <x>" is never prose.
	//  2. Bare "ApiKey <x>" (a header dump with the key stripped, a curl snippet)
	//     only when the token is unmistakably a base64 credential: 20+ characters
	//     from the base64 alphabet. A real ES API key is ~50-60; the longest words
	//     that trip rule 1's old form ("documentation", 13) fall well short.
	{regexp.MustCompile(`(?i)(authorization"?\s*[:=]?\s*"?apikey\s+)[A-Za-z0-9._~+/=-]{8,}`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(\bapikey\s+)[A-Za-z0-9+/]{20,}={0,2}`), `${1}[REDACTED]`},
}

// sensitiveKeywords is the vocabulary of key names whose VALUE is treated as a
// credential. It is shared by the generic key=value rule above and by
// SensitiveNameValues below, so the two cannot drift into disagreeing about what
// counts as sensitive.
const sensitiveKeywords = `password|passwd|secret|api[_-]?key|access[_-]?key|secret[_-]?key|` +
	`private[_-]?key|client[_-]?secret|token|credentials?|dsn|connection[_-]?string`

// keyValueRE is a sensitive key = value / key: value (the value is masked, the key
// kept). An env-var-style prefix (DB_SECRET, OPENAI_API_KEY) is allowed before the
// keyword. A quoted value is taken whole, spaces included; its first character may
// not be a space or a delimiter, so that the closing quote of `"bad token: ", …`
// is not read as an opening one.
var keyValueRE = regexp.MustCompile(`(?i)([\w.\-]*(?:` + sensitiveKeywords + `)"?\s*[:=]\s*)` +
	`(\[REDACTED(?:, changed)?\]|"(?:[^"\\\n\s,}\]]|\\.)(?:[^"\\\n]|\\.)*"|'[^'\n\s,}\]][^'\n]*'|"?[^\s"',}]+)`)

// escapedKeyRE is the same pair inside a JSON string: {\"password\":\"…\"}. The first
// group ends with the opening quote, the second is its run of backslashes.
var escapedKeyRE = regexp.MustCompile(`(?i)[\w.\-]*(?:` + sensitiveKeywords + `)\\+"\s*:\s*(\\+)"`)

// flagRE is a secret passed as its own argument, `--password pw`. The flag must END
// with the keyword, so --password-file and --token-ttl are left alone.
var flagRE = regexp.MustCompile(`(?i)((?:^|[\s"'\x60\[])--?(?:[a-z0-9]+[-_])*` +
	`(?:password|passwd|token|client[-_]secret|secret[-_]key|api[-_]?key|access[-_]key)` +
	`(?:["'],[ \t]*|[ \t]+))("[^"\n]+"|'[^'\n]+'|[^\s"',\]\[\-$<][^\s"',\]]*)`)

// flagProse are the words that follow a flag's name in a sentence.
var flagProse = map[string]bool{
	"a": true, "an": true, "and": true, "argument": true, "flag": true, "for": true, "in": true,
	"instead": true, "is": true, "must": true, "of": true, "option": true, "or": true,
	"parameter": true, "should": true, "to": true, "value": true, "was": true, "will": true,
}

// isMask reports whether v, quoted or not, is already a placeholder.
func isMask(v string) bool {
	v = strings.Trim(v, `"'`)
	return v == mask || v == maskChanged
}

// maskKeyValue masks the value half of a keyValueRE or flagRE match, keeping its quotes.
func maskKeyValue(re *regexp.Regexp, s string, keep func(string) bool) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		g := re.FindStringSubmatch(m)
		key, val := g[1], g[2]
		bare := strings.Trim(val, `"'`)
		if strings.HasPrefix(bare, "[REDACTED") || (keep != nil && keep(bare)) {
			return m
		}
		q := ""
		if val != "" && (val[0] == '"' || val[0] == '\'') {
			q = val[:1]
		}
		if len(val) > 1 && q != "" && strings.HasSuffix(val, q) {
			return key + q + mask + q
		}
		return key + q + mask
	})
}

// maskEscapedPairs masks the values of sensitive keys inside an escaped JSON string.
// The value ends at the quote carrying as many backslashes as the one that opened it.
func maskEscapedPairs(s string) string {
	var b strings.Builder
	for {
		loc := escapedKeyRE.FindStringSubmatchIndex(s)
		if loc == nil {
			break
		}
		start := loc[1]
		end := closingQuote(s, start, loc[3]-loc[2])
		val := s[start:end.at]
		b.WriteString(s[:start])
		if val == "" || strings.HasPrefix(val, "[REDACTED") {
			b.WriteString(val)
		} else {
			b.WriteString(mask)
		}
		s = s[end.at:]
	}
	b.WriteString(s)
	return b.String()
}

type quoteEnd struct {
	at     int // where the value stops, before the closing quote's backslashes
	closed bool
}

// closingQuote finds the quote that closes a string opened by `backslashes`
// backslashes and a quote. With none, only a quote preceded by an even run closes.
// An unclosed string stops at the end of its line.
func closingQuote(s string, from, backslashes int) quoteEnd {
	run := 0
	for i := from; i < len(s); i++ {
		switch s[i] {
		case '\\':
			run++
			continue
		case '"':
			if (backslashes == 0 && run%2 == 0) || (backslashes > 0 && run == backslashes) {
				return quoteEnd{at: i - backslashes, closed: true}
			}
		case '\n':
			return quoteEnd{at: i}
		}
		run = 0
	}
	return quoteEnd{at: len(s)}
}

// sensitiveNameRE matches a NAME — not a key — that identifies a credential, for
// the {name, value} shape SensitiveNameValues handles.
//
// It requires the keyword to be a whole SEGMENT of the name (delimited by a
// non-alphanumeric character or an end of string) rather than any substring:
// POSTGRES_PASSWORD and REDIS_AUTH match, while GIT_AUTHOR_NAME ("auth" + "or")
// and TOKENIZER_MODE ("token" + "izer") do not. Masking those would plant a
// spurious [REDACTED] in otherwise-correct evidence, which is not a safe failure.
//
// The vocabulary is the shared one plus three names that only ever appear as an
// identifier and would be too broad as a free-text key: `auth` (REDIS_AUTH), `pwd`
// and `passphrase`.
var sensitiveNameRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:` + sensitiveKeywords + `|auth|pwd|passphrase)(?:$|[^a-z0-9])`)

// SensitiveNameValues masks, IN PLACE, the `value` of every {name: …, value: …}
// pair in a decoded object tree (map[string]any / []any, as unmarshalled from
// YAML or JSON) whose `name` is credential-shaped.
//
// It exists because the string ruleset structurally cannot see this shape.
// Secrets is KEY-NAME oriented: it masks `password: hunter2` because "password"
// is the key. Kubernetes' EnvVar inverts that — the sensitive word is the VALUE
// of `name`, and the credential sits under the literal key `value`, which is in
// no keyword vocabulary:
//
//   - name: POSTGRES_PASSWORD
//     value: pr0d-Pa55w0rd-x9      # untouched by Secrets
//
// The walk is over the whole tree rather than a fixed list of paths, because the
// shape appears at spec.containers[] on a Pod, spec.template.spec.containers[] on
// a Deployment, one level deeper again on a CronJob, and anywhere at all in an
// operator CRD that embeds a PodSpec. It is deliberately NOT limited to `env`:
// {name, value} with a credential name means the same thing wherever it appears.
//
// `valueFrom` (a secretKeyRef) is left alone: it names a Secret key rather than
// carrying it, and the model needs to see WHICH secret a workload consumes.
//
// Idempotent: a value that is already the mask is left as it is.
func SensitiveNameValues(v any) {
	switch t := v.(type) {
	case map[string]any:
		if name, ok := t["name"].(string); ok && sensitiveNameRE.MatchString(name) {
			// Any type of value, not just a string: a CRD may carry {name, value}
			// with a non-string value, and masking must not depend on the shape of
			// what is being masked.
			if cur, has := t["value"]; has && cur != nil && cur != mask {
				t["value"] = mask
			}
		}
		for _, child := range t {
			SensitiveNameValues(child)
		}
	case []any:
		for _, child := range t {
			SensitiveNameValues(child)
		}
	}
}

// Secrets masks secret-shaped substrings in s, returning the redacted text.
// It is safe to call on already-redacted text (idempotent).
func Secrets(s string) string {
	if s == "" {
		return s
	}
	s = maskKeyParts(privateKeyRE.ReplaceAllString(s, keyMask))
	for _, r := range rules {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	s = maskKeyValue(keyValueRE, s, nil)
	s = maskKeyValue(flagRE, s, func(v string) bool { return flagProse[strings.ToLower(v)] })
	s = maskEscapedPairs(s)
	s, fromJSON := jsonSecretData(s)
	s, learned := k8sSecretData(s)
	return scrubLearned(s, append(learned, fromJSON...))
}

// diffPrefixRE matches an optional git-diff line marker ("+ ", "- ", or a single
// leading space used for context lines). It is captured so the marker can be
// preserved while the YAML body is inspected/rewritten.
var diffPrefixRE = regexp.MustCompile(`^([+\- ]?)(.*)$`)

// diffLineRE finds a line only a diff holds: an added line, a hunk header, or a
// removed line that cannot be a list item or a document marker.
var diffLineRE = regexp.MustCompile(`(?m)^(?:\+|@@ |-(?:[^ \n\-]|  ))`)

// kindLineRE matches a `kind:` line at any depth, the first key of a list item
// included, capturing what precedes the key and the value.
var kindLineRE = regexp.MustCompile(`^(\s*(?:-\s+)?)kind:\s*(\S.*)$`)

// kindSecretValueRE matches the value of a `kind:` line that names a Secret.
var kindSecretValueRE = regexp.MustCompile(`^["']?Secret(?:List)?["']?\s*(?:#.*)?$`)

// dataKeyRE matches a `data:` or `stringData:` mapping key, capturing what
// precedes it, which of the two it is (data: values are base64, stringData:
// values are plaintext) and an inline value. Anchored after diff-marker
// stripping.
var dataKeyRE = regexp.MustCompile(`^(\s*(?:-\s+)?)(data|stringData|binaryData):(?:\s+(.*?))?\s*$`)

// textBoundaryRE matches the lines that end an object whatever its indentation.
var textBoundaryRE = regexp.MustCompile(`^[+\- ]?(?:---(?:\s.*)?$|@@ |diff --git )`)

// dataEntryRE matches a `  key: value` mapping entry inside a data block,
// capturing indentation, the "key:" portion, and the value. An entry also OWNS
// every following line indented deeper than its key — see k8sSecretData.
var dataEntryRE = regexp.MustCompile(`^(\s*)([^\s:][^:]*:\s*)(\S.*)$`)

// blockScalarHeaderRE matches a YAML block-scalar header used as an entry's
// value: `|` or `>` plus the optional indentation/chomping indicators (`|-`,
// `|+`, `>2-`) and an optional trailing comment. The header is STRUCTURE, not
// value — it says "a multi-line value was here" and nothing about its content —
// so it is preserved while the lines it owns are masked.
var blockScalarHeaderRE = regexp.MustCompile(`^[|>][0-9+-]{0,2}(\s+#.*)?$`)

// k8sSecretData performs a line-oriented pass that masks the VALUES under a
// `data:`/`stringData:` block of a `kind: Secret` object, preserving keys and
// all surrounding structure. The object may be a document or a list item, and
// its kind may come before or after its data (see secretColumns). Non-Secret documents (e.g. kind: ConfigMap) are
// left untouched. It tolerates git-diff line markers ("+ ", "- ", leading
// space) because a Secret most often surfaces inside a `what_changed` diff.
//
// A value may be MULTI-LINE: `key: |` (or `>`, or a plain scalar continued on
// the next line) puts the secret on the following, more-indented lines. Every
// line indented deeper than an entry's key therefore belongs to that entry and
// is masked in place, indentation preserved. Blank lines belong to the value too
// (YAML block scalars keep them), so they do not end the block — otherwise
// everything after the first blank line would come through verbatim. The
// ownership test is the indent, never the `|` marker: the generic key=value rule
// runs BEFORE this pass and rewrites `password: |` to `password: [REDACTED]`,
// erasing the marker while leaving the body — which is exactly the partial mask
// this handling exists to close.
//
// Every masked SINGLE-LINE value is also LEARNED (second return): the raw token
// and, for a base64 `data:` value, its decoded plaintext. The caller scrubs those
// literals from the whole payload — the same secret quoted decoded in a log line
// or encoded in an event must not outlive the manifest that names it. Multi-line
// bodies are deliberately NOT learned: their lines are fragments of one value,
// and scrubbing a fragment payload-wide would mask ordinary text (a
// `retries: 3` line out of an embedded config file) everywhere else it appears.
// Masking in place stops the leak; scrubbing fragments would only blind the model.
//
// A data block ends at: a dedent to a column <= the data key's indent, a new
// top-level key, or the end of its object. The pass
// is idempotent: once a value is the mask string it stays the mask string.
func k8sSecretData(s string) (string, []string) {
	if !strings.Contains(s, "kind:") {
		return s, nil
	}
	// Preserve a trailing-newline / no-trailing-newline shape exactly.
	lines := strings.Split(s, "\n")
	prefixes, bodies := make([]string, len(lines)), make([]string, len(lines))
	// Outside a diff there is no marker to strip: "- x" is a list item, and a
	// leading space is indentation.
	isDiff := diffLineRE.MatchString(s)
	for i, raw := range lines {
		m := diffPrefixRE.FindStringSubmatch(raw)
		if !isDiff {
			m = []string{raw, "", raw}
		}
		if m == nil { // a line holding a bare carriage return
			m = []string{raw, "", raw}
		}
		prefixes[i], bodies[i] = m[1], m[2]
	}
	columns := secretColumns(lines, bodies)

	inDataBlock := false // currently inside a Secret's data:/stringData: block
	dataIndent := 0      // indent (in columns) of the data: key
	entryIndent := -1    // indent of the open entry key; it owns deeper lines (-1: none)
	stringData := false  // the current block is stringData: (plaintext values)
	var learned []string // secret literals to scrub payload-wide

	for i, body := range bodies {
		prefix := prefixes[i]
		if columns[i] < 0 {
			inDataBlock, entryIndent = false, -1
			continue
		}

		if inDataBlock {
			indent := leadingSpaces(body)
			blank := strings.TrimSpace(body) == ""

			// Continuation of the open entry's value: deeper than its key, or
			// blank (a blank line is part of a block scalar, so it must not end
			// the value — see the doc comment).
			if entryIndent >= 0 && (blank || indent > entryIndent) {
				if txt := strings.TrimSpace(body); txt != "" && !isMask(txt) {
					lines[i] = prefix + body[:indent] + mask
				}
				continue
			}
			entryIndent = -1

			// No entry open: a blank line ends the block (blank lines between
			// indented data keys are not a shape real manifests produce).
			if blank {
				inDataBlock = false
				continue
			}
			if indent <= dataIndent {
				inDataBlock = false
				// fall through: this line may itself open another data block or
				// be a sibling key — re-evaluate below.
			} else {
				if entry := dataEntryRE.FindStringSubmatch(body); entry != nil {
					// The entry now owns every following deeper-indented line.
					entryIndent = leadingSpaces(entry[1])
					val := strings.TrimRight(entry[3], " \r")
					switch {
					case blockScalarHeaderRE.MatchString(val):
						// Keep the header; the lines it owns are masked above.
					case isMask(val):
						// Already masked (this pass, or a rule that ran before it).
					default:
						learned = append(learned, learnSecretValues(val, stringData)...)
						lines[i] = prefix + entry[1] + entry[2] + mask
					}
				}
				continue
			}
		}

		// Detect the start of a data:/stringData: block within the Secret.
		dk := dataKeyRE.FindStringSubmatch(body)
		if dk == nil || len(dk[1]) < columns[i] {
			continue
		}
		stringData = dk[2] == "stringData"
		switch val := dk[3]; {
		case val == "" || strings.HasPrefix(val, "#"):
			inDataBlock, entryIndent, dataIndent = true, -1, len(dk[1])
		case blockScalarHeaderRE.MatchString(val):
			inDataBlock, entryIndent, dataIndent = true, len(dk[1]), len(dk[1])
		case val != "{}" && val != "null" && !isMask(val):
			// A flow mapping or a scalar on the key's own line.
			for _, f := range flowValueRE.FindAllStringSubmatch(val, -1) {
				learned = append(learned, learnSecretValues(f[1], stringData)...)
			}
			lines[i] = prefix + dk[1] + dk[2] + ": " + mask
		}
	}
	return strings.Join(lines, "\n"), learned
}

// flowValueRE picks the values out of a one-line flow mapping.
var flowValueRE = regexp.MustCompile(`:\s+([^,{}\s]+)`)

// secretColumns says, for each line, the column of the `kind: Secret` object the
// line belongs to, or -1. An object is the run of lines around its kind: line that
// are not dedented below it, in both directions: data: often comes first.
func secretColumns(lines, bodies []string) []int {
	columns := make([]int, len(bodies))
	// Read each line once: Secrets nested in one another walk the same lines again.
	shapes := make([]lineShape, len(bodies))
	for i := range bodies {
		columns[i] = -1
		shapes[i] = shapeOf(lines[i], bodies[i])
	}
	for k, secret := range shapes {
		if !secret.secret {
			continue
		}
		col := secret.kind
		mark := func(i int) {
			if columns[i] < 0 || col < columns[i] {
				columns[i] = col
			}
		}
		mark(k)
		for _, step := range []int{-1, 1} {
			if step < 0 && secret.item == col {
				continue
			}
			for i := k + step; i >= 0 && i < len(shapes); i += step {
				at := &shapes[i]
				if at.boundary {
					break
				}
				if !at.blank {
					if at.item == col {
						if step < 0 {
							mark(i)
						}
						break
					}
					if at.indent < col {
						break
					}
					// The next Secret marks its own side, which keeps this linear
					// on a text full of them.
					if at.kind == col && at.secret {
						mark(i)
						break
					}
					// Another object's kind, unless it is the other half of a changed line.
					if at.kind == col && !shapes[i-step].secret {
						break
					}
				}
				mark(i)
			}
		}
	}
	return columns
}

// lineShape is what secretColumns needs to know of a line.
type lineShape struct {
	indent, item, kind      int // columns: of the text, of a list item's keys, of a kind: key (-1: none)
	secret, blank, boundary bool
}

func shapeOf(line, body string) lineShape {
	sh := lineShape{
		indent: leadingSpaces(body), item: itemColumn(body), kind: -1,
		blank: strings.TrimSpace(body) == "", boundary: textBoundaryRE.MatchString(line),
	}
	if m := kindLineRE.FindStringSubmatch(strings.TrimRight(body, "\r")); m != nil {
		sh.kind, sh.secret = len(m[1]), kindSecretValueRE.MatchString(m[2])
	}
	return sh
}

// itemColumn is the column of the keys of the list item that body opens, -1 when it
// opens none.
func itemColumn(body string) int {
	n := leadingSpaces(body)
	rest := body[n:]
	if !strings.HasPrefix(rest, "- ") {
		return -1
	}
	return n + len(rest) - len(strings.TrimLeft(rest[1:], " "))
}

// minLearnedSecretLen is the floor for payload-wide scrubbing of a learned
// secret literal. Below it, the risk flips: masking every occurrence of a short
// common value ("prod", "true") would blind the model to benign evidence, while
// real secrets this short are rare. The block value itself is masked regardless.
const minLearnedSecretLen = 6

// learnSecretValues extracts the literals to scrub payload-wide from one
// data-block value: the raw token (surrounding quotes stripped) and, for a
// base64 `data:` value, its decoded plaintext. stringData values are plaintext
// by definition — no decode step.
func learnSecretValues(val string, stringData bool) []string {
	tok := strings.Trim(val, `"'`)
	if !stringData {
		// data: values are single base64 tokens; drop anything after whitespace
		// (a trailing YAML comment) so the decode sees only the blob.
		if f := strings.Fields(tok); len(f) > 0 {
			tok = strings.Trim(f[0], `"'`)
		}
	}
	var out []string
	if len(tok) >= minLearnedSecretLen && !isMask(tok) {
		out = append(out, tok)
	}
	if !stringData {
		dec, err := base64.StdEncoding.DecodeString(tok)
		if err != nil {
			dec, err = base64.RawStdEncoding.DecodeString(tok)
		}
		if err == nil && len(dec) >= minLearnedSecretLen {
			out = append(out, string(dec))
		}
	}
	return out
}

// scrubLearned masks every occurrence of the learned secret literals in s. A
// literal containing another is masked whole rather than left as a recognizable
// fragment around an inner mask.
func scrubLearned(s string, learned []string) string {
	if len(learned) == 0 {
		return s
	}
	return newLiterals(learned).mask(s)
}

// leadingSpaces counts leading space/tab characters (column-ish indent). Tabs
// are invalid YAML indentation, so counting them as one each is sufficient for
// the dedent comparison.
func leadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' || r == '\t' {
			n++
			continue
		}
		break
	}
	return n
}
