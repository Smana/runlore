// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/Smana/runlore/internal/catalog"
)

// entryInScope reports whether e applies to an incident in the given
// environment and cluster.
func entryInScope(e catalog.Entry, environment, cluster string) bool {
	return e.InScope(environment, cluster)
}

// scopeNote returns a one-line scope mismatch warning for kb_search output when
// e does not apply to the incident's environment and cluster, or "" when e is
// in scope.
func scopeNote(e catalog.Entry, environment, cluster string) string {
	if entryInScope(e, environment, cluster) {
		return ""
	}
	hasEnv := len(e.Environments) > 0
	hasCluster := len(e.Clusters) > 0
	switch {
	case hasEnv && hasCluster:
		return fmt.Sprintf("scope: environments=%s, clusters=%s; this incident: environment=%s, cluster=%s (does not match)",
			strings.Join(e.Environments, ","), strings.Join(e.Clusters, ","),
			cmp.Or(environment, "unknown"), cmp.Or(cluster, "unknown"))
	case hasEnv:
		return fmt.Sprintf("scope: environments=%s; this incident: %s (does not match)",
			strings.Join(e.Environments, ","), cmp.Or(environment, "unknown"))
	default:
		return fmt.Sprintf("scope: clusters=%s; this incident: %s (does not match)",
			strings.Join(e.Clusters, ","), cmp.Or(cluster, "unknown"))
	}
}
