// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

// ClusterScope holds the cluster-bound tools and discovery capabilities for one
// Kubernetes cluster. In single-cluster mode a single scope is keyed under "".
type ClusterScope struct {
	Name        string
	Environment string
	Tools       []Tool               // cluster-bound tools in registration order
	Culprit     CulpritChecker       // nil without a cluster reader
	KindScope   providers.KindScoper // nil without cluster discovery
	// Signals carries the cluster's observability filter scope propagated through
	// the investigation context and rendered into the trusted seed prompt line.
	Signals signalscope.Scope
}

// ClusterScopes maps a resolved cluster name ("" in single-cluster mode) to its
// ClusterScope.
type ClusterScopes map[string]ClusterScope

// For returns the ClusterScope registered for name, or false if none exists.
func (s ClusterScopes) For(name string) (ClusterScope, bool) {
	if s == nil {
		return ClusterScope{}, false
	}
	sc, ok := s[name]
	return sc, ok
}

// SingleScope wraps one ClusterScope under the empty cluster key "" for
// single-cluster mode.
func SingleScope(sc ClusterScope) ClusterScopes {
	return ClusterScopes{"": sc}
}

// mergeTools returns shared followed by scoped without mutating either input slice.
func mergeTools(shared, scoped []Tool) []Tool {
	if len(scoped) == 0 {
		return shared
	}
	if len(shared) == 0 {
		return scoped
	}
	out := make([]Tool, 0, len(shared)+len(scoped))
	out = append(out, shared...)
	out = append(out, scoped...)
	return out
}
