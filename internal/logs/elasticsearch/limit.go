// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/signalscope"
)

// WithNamespaceLimit limits every search to the given namespaces plus the incident's
// own (see logs.Allowed), matched on field. A nil list sets no limit.
func (c *Client) WithNamespaceLimit(field string, namespaces []string) *Client {
	c.nsField, c.namespaces = field, namespaces
	return c
}

// WithScopeEnforcement enables or disables enforcing the active signalscope's
// log filters as server-side bool.filter term clauses on every search.
func (c *Client) WithScopeEnforcement(on bool) *Client {
	c.enforceScope = on
	return c
}

// limit wraps a search body's query in a filter clause that the model's
// query_string cannot reach.
func (c *Client) limit(ctx context.Context, body map[string]any) (map[string]any, error) {
	namespaces, limited, err := logs.Limit(ctx, c.nsField, c.namespaces)
	if err != nil {
		return nil, err
	}
	sc, hasScope := signalscope.From(ctx)
	scopeEnforced := c.enforceScope && hasScope && len(sc.Logs) > 0
	if !limited && !scopeEnforced {
		return body, nil
	}

	var fields []string
	var nsField string
	if limited {
		nsField = c.nsField
		fields = append(fields, c.nsField)
	}
	var scopeKeys []string
	if scopeEnforced {
		scopeKeys = slices.Sorted(maps.Keys(sc.Logs))
		fields = append(fields, scopeKeys...)
	}

	resolved, err := c.exactFields(ctx, fields, nsField)
	if err != nil {
		return nil, err
	}

	filters := make([]any, 0, len(scopeKeys)+1)
	if limited {
		filters = append(filters, map[string]any{"terms": map[string]any{resolved[c.nsField]: namespaces}})
	}
	if scopeEnforced {
		for _, k := range scopeKeys {
			filters = append(filters, map[string]any{"term": map[string]any{resolved[k]: sc.Logs[k]}})
		}
	}

	boolClause := map[string]any{"filter": filters}
	if q, ok := body["query"]; ok && q != nil {
		boolClause["must"] = []any{q}
	}
	out := maps.Clone(body)
	out["query"] = map[string]any{"bool": boolClause}
	return out, nil
}

// exactFields returns the form of each requested field that compares whole
// values, querying _field_caps in a single batched round-trip. On analysed
// text, a filter for "apps" would also match "team-apps". It asks on every
// search, because a new index may bring a new mapping.
func (c *Client) exactFields(ctx context.Context, fields []string, nsField string) (map[string]string, error) {
	if len(fields) == 0 {
		return map[string]string{}, nil
	}
	unique := slices.Clone(fields)
	slices.Sort(unique)
	unique = slices.Compact(unique)

	reqFields := make([]string, 0, len(unique)*2)
	for _, f := range unique {
		reqFields = append(reqFields, f, f+".keyword")
	}
	body, err := c.fieldCaps(ctx, strings.Join(reqFields, ","))
	if err != nil {
		return nil, fmt.Errorf("check field mappings: %w", err)
	}
	var fc struct {
		Fields map[string]map[string]any `json:"fields"`
	}
	if err := json.Unmarshal(body, &fc); err != nil {
		return nil, fmt.Errorf("parse field_caps: %w", err)
	}
	exact := func(name string) bool {
		for typ := range fc.Fields[name] {
			if typ != "keyword" && typ != "constant_keyword" && typ != "wildcard" {
				return false
			}
		}
		return true
	}
	resolved := make(map[string]string, len(unique))
	for _, f := range unique {
		keyword := f + ".keyword"
		switch {
		case exact(f): // also when unmapped: the filter then matches nothing
			resolved[f] = f
		case len(fc.Fields[keyword]) > 0 && exact(keyword):
			resolved[f] = keyword
		default:
			if nsField != "" && f == nsField {
				return nil, fmt.Errorf("log search refused: field %q is not a keyword field, so the namespace limit cannot be enforced on it", f)
			}
			return nil, fmt.Errorf("log search refused: field %q is not a keyword field, so exact filtering cannot be enforced on it", f)
		}
	}
	return resolved, nil
}
