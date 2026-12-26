// SPDX-License-Identifier: Apache-2.0

package okf

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/providers"
)

const affectedKey = "affected_resources"

// reAffectedRef is a `namespace/name` ref: an RFC 1123 label, then an RFC 1123
// subdomain.
var reAffectedRef = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?/[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// AddAffectedResource lists ref under the entry's `affected_resources`
// frontmatter. The body keeps its bytes, and the frontmatter keeps its comments,
// key order and unknown keys (its indentation and blank lines may be normalised).
//
// ref is written under its normalised name. When the entry already names that
// identity, as resource, alert_resource or an affected resource, raw is returned
// untouched with changed false. An error also returns raw untouched.
func AddAffectedResource(raw []byte, ref string) (out []byte, changed bool, err error) {
	if !reAffectedRef.MatchString(ref) {
		return raw, false, fmt.Errorf("affected resource %q is not namespace/name (RFC 1123)", ref)
	}
	// The closing delimiter is found as catalog.SplitFrontmatter finds it.
	end := -1
	if bytes.HasPrefix(raw, []byte("---\n")) {
		end = bytes.Index(raw[3:], []byte("\n---"))
	}
	if end < 0 {
		return raw, false, errors.New("entry has no frontmatter")
	}
	end += 3 + 1 // the start of the closing "---" line

	var doc yaml.Node
	if err := yaml.Unmarshal(raw[4:max(4, end)], &doc); err != nil {
		return raw, false, fmt.Errorf("parse frontmatter: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return raw, false, errors.New("frontmatter is not a mapping")
	}
	var known struct {
		Resource      string   `yaml:"resource"`
		AlertResource string   `yaml:"alert_resource"`
		Affected      []string `yaml:"affected_resources"`
	}
	if err := doc.Decode(&known); err != nil {
		return raw, false, fmt.Errorf("decode frontmatter: %w", err)
	}

	ns, name, _ := strings.Cut(ref, "/")
	name = providers.NormalizeResourceName(name)
	for _, k := range append(known.Affected, known.Resource, known.AlertResource) {
		kns, kname, _ := strings.Cut(k, "/")
		if kns == ns && providers.NormalizeResourceName(kname) == name {
			return raw, false, nil
		}
	}

	if err := appendItem(doc.Content[0], affectedKey, ns+"/"+name); err != nil {
		return raw, false, err
	}
	var b bytes.Buffer
	b.WriteString("---\n")
	enc := yaml.NewEncoder(&b)
	if err := enc.Encode(&doc); err != nil {
		return raw, false, fmt.Errorf("encode frontmatter: %w", err)
	}
	if err := enc.Close(); err != nil {
		return raw, false, fmt.Errorf("encode frontmatter: %w", err)
	}
	b.Write(raw[end:])
	return b.Bytes(), true, nil
}

// appendItem appends value to the sequence under key in mapping m, adding the
// key (after alert_resource or resource, where Render puts it) when absent.
func appendItem(m *yaml.Node, key, value string) error {
	item := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	at := len(m.Content)
	for i := 0; i+1 < len(m.Content); i += 2 {
		switch m.Content[i].Value {
		case "resource", "alert_resource":
			at = i + 2
		case key:
			seq := m.Content[i+1]
			if seq.Kind == yaml.ScalarNode && seq.Tag == "!!null" {
				seq.Kind, seq.Tag, seq.Value, seq.Style = yaml.SequenceNode, "!!seq", "", 0
			}
			if seq.Kind != yaml.SequenceNode {
				return fmt.Errorf("frontmatter %s is not a list", key)
			}
			seq.Content = append(seq.Content, item)
			return nil
		}
	}
	pair := []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{item}},
	}
	m.Content = append(m.Content[:at], append(pair, m.Content[at:]...)...)
	return nil
}
