// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/Smana/runlore/internal/logs"
)

// WithNamespaceLimit limits every search to the given namespaces plus the incident's
// own (see logs.Allowed), matched on field. A nil list sets no limit.
func (c *Client) WithNamespaceLimit(field string, namespaces []string) *Client {
	c.nsField, c.namespaces = field, namespaces
	return c
}

// limit wraps a search body's query in a filter clause that the model's
// query_string cannot reach.
func (c *Client) limit(ctx context.Context, body map[string]any) (map[string]any, error) {
	namespaces, limited, err := logs.Limit(ctx, c.nsField, c.namespaces)
	if err != nil || !limited {
		return body, err
	}
	field, err := c.exactField(ctx)
	if err != nil {
		return nil, err
	}
	out := maps.Clone(body)
	out["query"] = map[string]any{"bool": map[string]any{
		"must":   []any{body["query"]},
		"filter": []any{map[string]any{"terms": map[string]any{field: namespaces}}},
	}}
	return out, nil
}

// exactField returns the form of the namespace field that compares whole values. On
// analysed text, a filter for "apps" would also match the namespace "team-apps".
// It asks on every search, because a new index may bring a new mapping.
func (c *Client) exactField(ctx context.Context) (string, error) {
	keyword := c.nsField + ".keyword"
	body, err := c.fieldCaps(ctx, c.nsField+","+keyword)
	if err != nil {
		return "", fmt.Errorf("check the namespace field's mapping: %w", err)
	}
	var fc struct {
		Fields map[string]map[string]any `json:"fields"`
	}
	if err := json.Unmarshal(body, &fc); err != nil {
		return "", fmt.Errorf("parse field_caps: %w", err)
	}
	exact := func(name string) bool {
		for typ := range fc.Fields[name] {
			if typ != "keyword" && typ != "constant_keyword" && typ != "wildcard" {
				return false
			}
		}
		return true
	}
	switch {
	case exact(c.nsField): // also when unmapped: the filter then matches nothing
		return c.nsField, nil
	case len(fc.Fields[keyword]) > 0 && exact(keyword):
		return keyword, nil
	}
	return "", fmt.Errorf("log search refused: field %q is not a keyword field, so the namespace limit cannot be enforced on it", c.nsField)
}
