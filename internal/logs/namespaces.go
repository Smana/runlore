// SPDX-License-Identifier: Apache-2.0

package logs

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// The namespace limit (investigation.log_namespaces) is enforced by the backend
// clients, not by the tools, so a new tool cannot forget it.

type incidentKey struct{}

// WithIncidentNamespace adds the incident's own namespace to those a limited client may read.
func WithIncidentNamespace(ctx context.Context, ns string) context.Context {
	return context.WithValue(ctx, incidentKey{}, ns)
}

var namespaceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ValidNamespace reports whether s can be a Kubernetes namespace name.
func ValidNamespace(s string) bool { return namespaceName.MatchString(s) }

// Allowed returns the namespaces a request may read, and whether there is a limit at all.
// A nil configured list means no limit; an empty one leaves the incident's namespace only.
// Names that cannot be a namespace are dropped, whether configured or taken from an alert.
func Allowed(ctx context.Context, configured []string) (namespaces []string, limited bool) {
	if configured == nil {
		return nil, false
	}
	incident, _ := ctx.Value(incidentKey{}).(string)
	for _, ns := range append([]string{incident}, configured...) {
		if ValidNamespace(ns) {
			namespaces = append(namespaces, ns)
		}
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), true
}

// Limit is Allowed for a client about to send a request: it fails when the limit
// cannot be expressed, so the request is never sent unlimited.
func Limit(ctx context.Context, field string, configured []string) (namespaces []string, limited bool, err error) {
	namespaces, limited = Allowed(ctx, configured)
	switch {
	case !limited:
		return nil, false, nil
	case strings.TrimSpace(field) == "":
		return nil, true, errors.New("log search refused: a namespace limit is set and the namespace field is unknown (logs.fields.namespace_field)")
	case len(namespaces) == 0:
		return nil, true, errors.New("log search refused: this incident has no namespace and investigation.log_namespaces is empty")
	}
	return namespaces, true, nil
}
