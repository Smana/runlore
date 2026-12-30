// SPDX-License-Identifier: Apache-2.0

package loki

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/signalscope"
)

// WithNamespaceLimit limits every request to the given namespaces plus the incident's
// own (see logs.Allowed), matched on the label field. A nil list sets no limit.
func (c *Client) WithNamespaceLimit(field string, namespaces []string) *Client {
	c.nsField, c.namespaces = field, namespaces
	return c
}

// WithScopeEnforcement enables or disables automatic injection of the active
// cluster's signalscope.Scope.Logs label matchers into every LogQL stream
// selector. Returns the client for chaining.
func (c *Client) WithScopeEnforcement(on bool) *Client {
	c.enforceScope = on
	return c
}

var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// limit returns query with the namespace limit and/or cluster scope matchers
// added to every stream selector. Loki has no request parameter for this, so
// the query itself is rewritten.
func (c *Client) limit(ctx context.Context, query string) (string, error) {
	namespaces, limited, err := logs.Limit(ctx, c.nsField, c.namespaces)
	if err != nil {
		return "", err
	}
	sc, hasScope := signalscope.From(ctx)
	scopeEnforced := c.enforceScope && hasScope && len(sc.Logs) > 0
	if !limited && !scopeEnforced {
		return query, nil
	}

	var matchers []string
	if limited {
		if !labelName.MatchString(c.nsField) {
			return "", fmt.Errorf("log search refused: %q is not a Loki label, so the namespace field cannot be matched", c.nsField)
		}
		matcher := c.nsField + "=" + strconv.Quote(namespaces[0])
		if len(namespaces) > 1 {
			quoted := make([]string, len(namespaces))
			for i, ns := range namespaces {
				quoted[i] = regexp.QuoteMeta(ns)
			}
			matcher = c.nsField + "=~" + strconv.Quote(strings.Join(quoted, "|"))
		}
		matchers = append(matchers, matcher)
	}
	if scopeEnforced {
		for _, k := range slices.Sorted(maps.Keys(sc.Logs)) {
			if !labelName.MatchString(k) {
				return "", fmt.Errorf("log search refused: %q is not a Loki label, so the cluster scope cannot be matched", k)
			}
			matchers = append(matchers, k+"="+strconv.Quote(sc.Logs[k]))
		}
	}

	out, err := addMatcher(query, strings.Join(matchers, ", "))
	if err != nil {
		if limited {
			return "", fmt.Errorf("log search refused: a namespace limit is set and this query cannot be read with certainty: %w", err)
		}
		return "", fmt.Errorf("log search refused: a cluster scope is enforced and this query cannot be read with certainty: %w", err)
	}
	return out, nil
}

// selectorToken is one token Loki accepts inside {…}; strings are handled apart.
var selectorToken = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*|=~|!=|!~|=|,)`)

// rangeBody is what may stand between [ and ]: Loki reads it as raw text.
var rangeBody = regexp.MustCompile(`^\[[0-9a-zµ.]+\]`)

// What the selector parser expects next.
const (
	wantName     = iota // after {
	wantNextName        // after a comma: } is not allowed
	wantOp
	wantValue
	wantComma // or }
)

// addMatcher adds matcher to every stream selector of a LogQL query. It knows only
// strings, # comments, ranges and selectors, and refuses anything that Loki's lexer
// could read differently: an unseen brace would be an unlimited selector.
func addMatcher(q, matcher string) (string, error) {
	if !utf8.ValidString(q) {
		return "", errors.New("invalid UTF-8")
	}
	var out strings.Builder
	copied, selectors := 0, 0
	inside, state := false, wantName
	for i := 0; i < len(q); {
		ch := q[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			i++
		case ch == '#':
			if n := strings.IndexByte(q[i:], '\n'); n >= 0 {
				i += n + 1
			} else {
				i = len(q)
			}
		case ch == '"' || ch == '`':
			end := stringEnd(q, i)
			if end < 0 {
				return "", errors.New("unterminated string")
			}
			if inside {
				if state != wantValue {
					return "", errors.New("unexpected string in a selector")
				}
				state = wantComma
			}
			i = end
		case ch < ' ' || ch == 0x7f:
			return "", errors.New("control character")
		case inside && ch == '}':
			add := matcher
			switch state {
			case wantName:
			case wantComma:
				add = ", " + matcher
			default:
				return "", errors.New("incomplete selector")
			}
			out.WriteString(q[copied:i])
			out.WriteString(add)
			copied, inside = i, false
			selectors++
			i++
		case inside:
			tok := selectorToken.FindString(q[i:])
			isName := tok != "" && labelName.MatchString(tok)
			switch {
			case isName && (state == wantName || state == wantNextName):
				state = wantOp
			case tok != "" && !isName && tok != "," && state == wantOp:
				state = wantValue
			case tok == "," && state == wantComma:
				state = wantNextName
			default:
				return "", errors.New("unexpected token in a selector")
			}
			i += len(tok)
		case ch == '{':
			inside, state = true, wantName
			i++
		case ch == '[':
			m := rangeBody.FindString(q[i:])
			if m == "" {
				return "", errors.New("unreadable range")
			}
			i += len(m)
		// / starts a comment, and ' a character literal, both of which may hide a quote.
		case ch == '}' || ch == ']' || ch == '/' || ch == '\'' || ch == '\\' || ch >= utf8.RuneSelf:
			return "", fmt.Errorf("unexpected %q outside a string", ch)
		default:
			i++
		}
	}
	if inside {
		return "", errors.New("unclosed selector")
	}
	if selectors == 0 {
		return "", errors.New("no stream selector")
	}
	out.WriteString(q[copied:])
	return out.String(), nil
}

// stringEnd returns the index after the string that starts at q[i], or -1.
func stringEnd(q string, i int) int {
	quote := q[i]
	for j := i + 1; j < len(q); j++ {
		switch {
		case q[j] == quote:
			return j + 1
		case quote == '"' && q[j] == '\\':
			j++
		case quote == '"' && q[j] == '\n':
			return -1
		}
	}
	return -1
}
