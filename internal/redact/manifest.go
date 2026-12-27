// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxManifestBytes bounds the parsing of a file that names a Secret.
const maxManifestBytes = 1 << 20

// maxEmbedDepth bounds the manifests read inside string values (a patch, an
// annotation).
const maxEmbedDepth = 3

// ErrUnreadableSecret means that a file looks like it holds a Secret and cannot be
// parsed, so none of it may be shown.
var ErrUnreadableSecret = errors.New("looks like a Secret and cannot be parsed")

// namesSecretRE matches a file that names a Secret kind, templated kinds included.
var namesSecretRE = regexp.MustCompile(`kind["']?\s*:(?:\s*[&!]\S+)*\s*(?:["']?|[^\n]*\b)Secret(?:List)?\b`)

// Placeholders survive YAML encoding unquoted, and are swapped for the masks after it.
const (
	holdMask    = "RUNLOREMASKED"
	holdChanged = "RUNLORECHANGED"
)

// Manifest masks the values of every Kubernetes Secret in one file, before and after a
// change. held is false when neither side holds a Secret, and the inputs come back as they
// are. An error means that the file looks like it holds a Secret and cannot be parsed: the
// caller must withhold its content. learned are the values that were masked, encoded and
// decoded, for the caller to remove from the text around the diff, except those that are
// also a Secret's name; they are returned with an error too, as far as they could be read.
func Manifest(before, after []byte) (maskedBefore, maskedAfter []byte, learned []string, held bool, err error) {
	names := namesSecretRE.Match(before) || namesSecretRE.Match(after)
	// Cheap way out: the word has to be there, plain or escaped.
	if !names && !mayName(before) && !mayName(after) {
		return before, after, nil, false, nil
	}
	if len(before) > maxManifestBytes || len(after) > maxManifestBytes {
		if names {
			return nil, nil, textLearned(before, after), true, ErrUnreadableSecret
		}
		return before, after, nil, false, nil
	}
	old, oldErr := parseManifest(before)
	cur, curErr := parseManifest(after)
	oldSecrets, curSecrets := old.secrets(), cur.secrets()
	if oldErr != nil || curErr != nil {
		if !names && len(oldSecrets) == 0 && len(curSecrets) == 0 {
			return before, after, nil, false, nil
		}
		return nil, nil, textLearned(before, after), true, ErrUnreadableSecret
	}

	m := &masker{other: curSecrets, own: oldSecrets}
	maskedBefore = old.mask(m)
	oldHeld := m.held
	n := &masker{other: oldSecrets, own: curSecrets, previous: m.values, learned: m.learned}
	maskedAfter = cur.mask(n)
	if !oldHeld && !n.held {
		return before, after, nil, false, nil
	}
	return maskedBefore, maskedAfter, withoutNames(n.learned, oldSecrets, curSecrets), true, nil
}

// withoutNames leaves out the values that are also in the name of a Secret of the
// file, which is shown.
func withoutNames(values []string, sides ...[]secretID) []string {
	names := map[string]bool{}
	for _, ids := range sides {
		for _, id := range ids {
			addNames(names, id.namespace)
			addNames(names, id.name)
		}
	}
	return slices.DeleteFunc(slices.Clone(values), func(v string) bool { return names[strings.ToLower(v)] })
}

// mayName reports whether b could name a Secret once parsed.
func mayName(b []byte) bool {
	return bytes.Contains(b, []byte("Secret")) ||
		(bytes.Contains(b, []byte("kind")) && (bytes.Contains(b, []byte(`\u`)) || bytes.Contains(b, []byte(`\x`))))
}

// textLearned reads what it can of the values of a file that cannot be parsed.
func textLearned(sides ...[]byte) []string {
	var out []string
	for _, b := range sides {
		_, fromJSON := jsonSecretData(string(b))
		_, fromText := k8sSecretData(string(b))
		out = append(append(out, fromJSON...), fromText...)
	}
	return out
}

// chunk is the text of one YAML document, its `---` line included.
type chunk struct {
	text string
	docs []*yaml.Node
}

type manifest []chunk

var docSplitRE = regexp.MustCompile(`(?m)^(?:---|\.\.\.)(?:[ \t\r].*)?$`)

// parseManifest cuts b at its document markers, so that a document without a
// Secret can be given back byte for byte, and parses each part.
func parseManifest(b []byte) (manifest, error) {
	text := string(b)
	starts := []int{0}
	for _, loc := range docSplitRE.FindAllStringIndex(text, -1) {
		if loc[0] > 0 {
			starts = append(starts, loc[0])
		}
	}
	var (
		out manifest
		bad error
	)
	for i, at := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		docs, err := parseDocs([]byte(text[at:end]))
		if err != nil {
			bad = err // go on: the other documents still say whether there is a Secret
		}
		out = append(out, chunk{text: text[at:end], docs: docs})
	}
	return out, bad
}

func parseDocs(b []byte) ([]*yaml.Node, error) {
	var out []*yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		n := &yaml.Node{}
		err := dec.Decode(n)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			// JSON that the YAML parser refuses: tabs, or an escaped slash.
			if json.Valid(b) {
				return jsonDocs(b)
			}
			return out, fmt.Errorf("parse: %w", err)
		}
		out = append(out, n)
	}
}

func jsonDocs(b []byte) ([]*yaml.Node, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	n := &yaml.Node{}
	if err := n.Encode(v); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	return []*yaml.Node{{Kind: yaml.DocumentNode, Content: []*yaml.Node{n}}}, nil
}

// secretID names one Secret of a file and its data keys.
type secretID struct {
	namespace, name string
	keys            []string
}

// secrets lists the Secret objects of the manifest.
func (mf manifest) secrets() []secretID {
	var out []secretID
	for _, c := range mf {
		for _, d := range c.docs {
			walk(d, map[*yaml.Node]bool{}, func(n *yaml.Node, root bool) {
				if isSecret(n, root) {
					out = append(out, identify(n))
				}
			})
		}
	}
	return out
}

func identify(n *yaml.Node) secretID {
	id := secretID{}
	if meta := get(n, "metadata"); meta != nil {
		id.namespace, id.name = scalar(get(meta, "namespace")), scalar(get(meta, "name"))
	}
	for _, field := range []string{"data", "stringData"} {
		if d := get(n, field); d != nil && d.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(d.Content); i += 2 {
				id.keys = append(id.keys, d.Content[i].Value)
			}
		}
	}
	return id
}

// mask renders the manifest with m applied: the text of a document that needed no
// mask is kept as it is.
func (mf manifest) mask(m *masker) []byte {
	var out strings.Builder
	rendered := make([]string, len(mf))
	for i, c := range mf {
		changed := false
		for _, d := range c.docs {
			before := m.masked
			walk(d, map[*yaml.Node]bool{}, m.visit)
			changed = changed || m.masked != before
		}
		if changed {
			rendered[i] = encodeDocs(c)
		}
	}
	for i, c := range mf {
		switch {
		case rendered[i] != "":
			out.WriteString(rendered[i])
		case m.held && empty(c.docs):
			// Comments alone, in a file with a Secret: often a value commented out.
			if strings.HasPrefix(c.text, "---") {
				out.WriteString("---\n")
			}
		default:
			out.WriteString(c.text)
		}
	}
	return []byte(out.String())
}

// empty reports that a chunk holds no value: comments and markers only.
func empty(docs []*yaml.Node) bool {
	for _, d := range docs {
		if len(d.Content) > 0 && d.Content[0].Tag != "!!null" {
			return false
		}
	}
	return true
}

// encodeDocs writes the documents of a chunk that holds a Secret. Comments go: a
// Secret's comments are where an old or a plain value is kept.
func encodeDocs(c chunk) string {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	for _, d := range c.docs {
		plain(d, map[*yaml.Node]bool{})
		if err := enc.Encode(d); err != nil {
			return "[document withheld: it holds a Secret]\n"
		}
	}
	if err := enc.Close(); err != nil {
		return "[document withheld: it holds a Secret]\n"
	}
	out := strings.ReplaceAll(strings.ReplaceAll(b.String(), holdMask, mask), holdChanged, maskChanged)
	if strings.HasPrefix(c.text, "---") {
		out = "---\n" + out
	}
	return out
}

// plain drops comments and flow style, so that JSON diffs key by key.
func plain(n *yaml.Node, seen map[*yaml.Node]bool) {
	if n == nil || seen[n] {
		return
	}
	seen[n] = true
	n.HeadComment, n.LineComment, n.FootComment = "", "", ""
	if n.Kind == yaml.MappingNode || n.Kind == yaml.SequenceNode {
		n.Style &^= yaml.FlowStyle
	}
	for _, c := range n.Content {
		plain(c, seen)
	}
}

// walk visits every mapping of the tree once. root is true for a document's own
// mapping and for the items of a List.
func walk(n *yaml.Node, seen map[*yaml.Node]bool, visit func(n *yaml.Node, root bool)) {
	var rec func(n *yaml.Node, root bool)
	rec = func(n *yaml.Node, root bool) {
		n = deref(n)
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		if n.Kind == yaml.MappingNode {
			visit(n, root)
		}
		kind := ""
		if n.Kind == yaml.MappingNode {
			kind = scalar(get(n, "kind"))
		}
		for i, c := range n.Content {
			switch n.Kind {
			case yaml.DocumentNode:
				rec(c, true)
			case yaml.SequenceNode:
				rec(c, root)
			default:
				isItems := i > 0 && n.Content[i-1].Value == "items" && strings.HasSuffix(kind, "List")
				if isItems && kind == "SecretList" {
					asSecrets(c)
				}
				rec(c, isItems)
			}
		}
		// A manifest written as a string: a patch, an embedded resource.
		if n.Kind == yaml.ScalarNode && namesSecretRE.MatchString(n.Value) {
			visit(n, root)
		}
	}
	rec(n, false)
}

// asSecrets gives the items of a SecretList the kind they leave implicit.
func asSecrets(items *yaml.Node) {
	items = deref(items)
	if items == nil {
		return
	}
	for _, it := range items.Content {
		if it = deref(it); it != nil && it.Kind == yaml.MappingNode && get(it, "kind") == nil {
			it.Content = append(it.Content, str("kind"), str("Secret"))
		}
	}
}

// isSecret reports whether n is a Secret object rather than a reference to one
// ({kind: Secret, name: x}), which holds no value.
func isSecret(n *yaml.Node, root bool) bool {
	if n.Kind != yaml.MappingNode || !hasKind(n, "Secret") {
		return false
	}
	return root || get(n, "data") != nil || get(n, "stringData") != nil ||
		get(n, "metadata") != nil || get(n, "type") != nil
}

// hasKind looks at every kind key: with a duplicate, the reader may take either.
func hasKind(n *yaml.Node, want string) bool {
	for _, v := range values(n, "kind", map[*yaml.Node]bool{}) {
		if strings.TrimSpace(scalar(v)) == want {
			return true
		}
	}
	return false
}

// values are the values of key in a mapping, those brought by merge keys included.
func values(n *yaml.Node, key string, seen map[*yaml.Node]bool) []*yaml.Node {
	n = deref(n)
	if n == nil || seen[n] {
		return nil
	}
	seen[n] = true
	var out []*yaml.Node
	if n.Kind == yaml.SequenceNode {
		for _, c := range n.Content {
			out = append(out, values(c, key, seen)...)
		}
		return out
	}
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		switch n.Content[i].Value {
		case key:
			out = append(out, n.Content[i+1])
		case "<<":
			out = append(out, values(n.Content[i+1], key, seen)...)
		}
	}
	return out
}

func get(n *yaml.Node, key string) *yaml.Node {
	if v := values(n, key, map[*yaml.Node]bool{}); len(v) > 0 {
		return deref(v[0])
	}
	return nil
}

func deref(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode && i < 8; i++ {
		n = n.Alias
	}
	return n
}

func scalar(n *yaml.Node) string {
	if n = deref(n); n != nil && n.Kind == yaml.ScalarNode {
		return n.Value
	}
	return ""
}

func str(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

// secretValue is a value met in a Secret, kept to say whether it changed.
type secretValue struct {
	id        secretID
	key, text string
}

// masker masks one side of a file.
type masker struct {
	own, other []secretID
	previous   []secretValue // the other side's, nil on the old side
	values     []secretValue
	learned    []string
	held       bool
	masked     int
	depth      int
}

func (m *masker) visit(n *yaml.Node, root bool) {
	switch {
	case n.Kind == yaml.ScalarNode:
		m.embedded(n)
	case isSecret(n, root):
		m.secret(n)
	case root && m.wasSecret(n):
		m.secret(n)
	}
}

// wasSecret reports whether n is what a Secret of the other side turned into, or
// the reverse: the same values under another kind.
func (m *masker) wasSecret(n *yaml.Node) bool {
	if get(n, "data") == nil && get(n, "stringData") == nil {
		return false
	}
	self := identify(n)
	for _, s := range m.other {
		if slices.ContainsFunc(m.own, func(o secretID) bool { return o.name == s.name && o.namespace == s.namespace }) {
			continue // that Secret is still a Secret here
		}
		if get(n, "kind") == nil || (self.name != "" && self.name == s.name) ||
			slices.ContainsFunc(self.keys, func(k string) bool { return slices.Contains(s.keys, k) }) {
			return true
		}
	}
	return false
}

// secretFields hold no value; every other field of a Secret is masked, so that a
// misspelt or misindented data block is too.
var secretFields = map[string]bool{"apiVersion": true, "kind": true, "immutable": true, "type": true}

var metadataFields = map[string]bool{
	"name": true, "generateName": true, "namespace": true, "labels": true, "annotations": true,
	"ownerReferences": true, "finalizers": true, "uid": true, "resourceVersion": true,
	"creationTimestamp": true, "generation": true, "managedFields": true, "selfLink": true,
	"deletionTimestamp": true, "deletionGracePeriodSeconds": true,
}

func (m *masker) secret(n *yaml.Node) {
	m.held = true
	m.masked++
	id := identify(n)
	m.mapping(id, n, map[*yaml.Node]bool{})
}

// mapping masks the fields of a Secret, or of a mapping merged into it.
func (m *masker) mapping(id secretID, n *yaml.Node, seen map[*yaml.Node]bool) {
	n = deref(n)
	if n == nil || seen[n] {
		return
	}
	seen[n] = true
	if n.Kind == yaml.SequenceNode {
		for _, c := range n.Content {
			m.mapping(id, c, seen)
		}
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, val := n.Content[i].Value, n.Content[i+1]
		switch {
		case key == "<<":
			m.mapping(id, val, seen)
		case secretFields[key] && deref(val).Kind == yaml.ScalarNode:
		case key == "metadata" && deref(val).Kind == yaml.MappingNode:
			m.metadata(id, deref(val))
		case key == "data" || key == "binaryData":
			m.data(id, key, val, true, map[*yaml.Node]bool{})
		default:
			m.data(id, key, val, false, map[*yaml.Node]bool{})
		}
	}
}

func (m *masker) metadata(id secretID, meta *yaml.Node) {
	for i := 0; i+1 < len(meta.Content); i += 2 {
		key, val := meta.Content[i].Value, meta.Content[i+1]
		switch {
		case key == "annotations" && deref(val).Kind == yaml.MappingNode:
			a := deref(val)
			for j := 0; j+1 < len(a.Content); j += 2 {
				if name := a.Content[j].Value; m.copiesSecret(name, scalar(a.Content[j+1])) {
					m.learnCopy(scalar(a.Content[j+1]))
					m.replace(id, "@"+name, a.Content[j+1], false)
				}
			}
		case !metadataFields[key]:
			m.data(id, key, val, false, map[*yaml.Node]bool{})
		}
	}
}

// copiesSecret reports whether an annotation holds a copy of its Secret.
func (m *masker) copiesSecret(name, value string) bool {
	if strings.Contains(name, "applied") || strings.Contains(value, "data:") ||
		strings.Contains(value, `"data"`) || strings.Contains(value, "stringData") {
		return true
	}
	return slices.ContainsFunc(m.learned, func(v string) bool {
		return len(v) >= minLearnedSecretLen && strings.Contains(value, v)
	})
}

// learnCopy learns the values of a copy, which may be older than the Secret's own.
func (m *masker) learnCopy(value string) {
	_, fromJSON := jsonSecretData(value)
	_, fromText := k8sSecretData(value)
	m.learned = append(append(m.learned, fromJSON...), fromText...)
}

// data masks a field that holds values: each entry of a mapping, keys kept, or
// the whole of anything else.
func (m *masker) data(id secretID, field string, n *yaml.Node, encoded bool, seen map[*yaml.Node]bool) {
	n = deref(n)
	if n == nil || seen[n] {
		return
	}
	seen[n] = true
	if n.Kind != yaml.MappingNode {
		m.replace(id, field, n, encoded)
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "<<" {
			merged := deref(n.Content[i+1])
			if merged != nil && merged.Kind == yaml.SequenceNode {
				for _, c := range merged.Content {
					m.data(id, field, c, encoded, seen)
				}
				continue
			}
			m.data(id, field, merged, encoded, seen)
			continue
		}
		m.replace(id, n.Content[i].Value, n.Content[i+1], encoded)
	}
}

// replace puts a placeholder in n, in place so that its aliases follow, and
// learns what was there. An empty value stays: it hides nothing.
func (m *masker) replace(id secretID, key string, n *yaml.Node, encoded bool) {
	n = deref(n)
	if n == nil || n.Value == holdMask || n.Value == holdChanged {
		return
	}
	text := n.Value
	if n.Kind != yaml.ScalarNode {
		var leaves []string
		collect(n, map[*yaml.Node]bool{}, &leaves)
		for _, v := range leaves {
			m.learn(v, encoded)
		}
		text = strings.Join(leaves, "\x00")
	} else {
		if text == "" || n.Tag == "!!null" {
			return
		}
		m.learn(text, encoded)
		if dec, ok := decode(text); encoded && ok {
			text = dec // the same value moved to stringData has not changed
		}
	}
	m.values = append(m.values, secretValue{id: id, key: key, text: text})
	hold := holdMask
	if old, ok := m.old(id, key); ok && old != text {
		hold = holdChanged
	}
	*n = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: hold, Anchor: n.Anchor}
}

// old is the value this key had on the other side.
func (m *masker) old(id secretID, key string) (string, bool) {
	same := func(a, b secretID) bool { return a.name == b.name && a.namespace == b.namespace }
	// A renamed Secret is still the same one when it is alone on both sides.
	renamed := len(m.own) == 1 && len(m.other) == 1
	for _, v := range m.previous {
		if v.key == key && (same(v.id, id) || renamed) {
			return v.text, true
		}
	}
	return "", false
}

func collect(n *yaml.Node, seen map[*yaml.Node]bool, out *[]string) {
	n = deref(n)
	if n == nil || seen[n] {
		return
	}
	seen[n] = true
	if n.Kind == yaml.ScalarNode {
		*out = append(*out, n.Value)
	}
	for i, c := range n.Content {
		if n.Kind != yaml.MappingNode || i%2 == 1 {
			collect(c, seen, out)
		}
	}
}

var base64Encodings = []*base64.Encoding{
	base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
}

func decode(v string) (string, bool) {
	v = strings.Join(strings.Fields(v), "")
	for _, enc := range base64Encodings {
		if b, err := enc.DecodeString(v); err == nil {
			return string(b), true
		}
	}
	return "", false
}

// learn records the forms under which a value may appear elsewhere.
func (m *masker) learn(v string, encoded bool) {
	forms := []string{v}
	if encoded {
		if dec, ok := decode(v); ok {
			forms = append(forms, dec)
		}
	} else {
		forms = append(forms, base64.StdEncoding.EncodeToString([]byte(v)))
	}
	for _, f := range forms {
		f = strings.TrimSpace(f)
		if !strings.Contains(f, "\n") {
			m.learned = append(m.learned, f)
			continue
		}
		// A multi-line value is found line by line in a diff. Only lines that read
		// as a token: a fragment such as "retries: 3" would blank ordinary text.
		for _, line := range strings.Split(f, "\n") {
			if line = strings.TrimSpace(line); len(line) >= 16 && !strings.ContainsAny(line, " \t") {
				m.learned = append(m.learned, line)
			}
		}
	}
}

// embedded masks a Secret written inside a string.
func (m *masker) embedded(n *yaml.Node) {
	if m.depth >= maxEmbedDepth {
		n.Value = holdMask
		m.held = true
		m.masked++
		return
	}
	mf, err := parseManifest([]byte(n.Value))
	if err != nil {
		if strings.Contains(n.Value, "data") {
			m.learned = append(m.learned, textLearned([]byte(n.Value))...)
			n.Value, n.Style = holdMask, 0
			m.held = true
			m.masked++
		}
		return
	}
	before := m.masked
	m.depth++
	text := string(mf.mask(m))
	m.depth--
	if m.masked != before {
		n.Value = text
	}
}
