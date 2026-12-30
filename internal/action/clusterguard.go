// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"fmt"

	"github.com/Smana/runlore/internal/providers"
)

type clusterGuard struct {
	inner          Executor
	actionsCluster string
}

var (
	_ Executor    = (*clusterGuard)(nil)
	_ Preflighter = (*clusterGuard)(nil)
)

// NewClusterGuard wraps inner so cluster-mutating actions only run against
// actionsCluster. Git-only operations (revert_pr) are allowed for any cluster.
// When actionsCluster is empty, every cluster-mutating action (including one
// with an empty Cluster) is refused.
func NewClusterGuard(inner Executor, actionsCluster string) Executor {
	return &clusterGuard{
		inner:          inner,
		actionsCluster: actionsCluster,
	}
}

func (g *clusterGuard) check(a providers.Action) error {
	if a.Op == "revert_pr" {
		return nil
	}
	if g.actionsCluster == "" || a.Cluster != g.actionsCluster {
		return fmt.Errorf("actions are not enabled for cluster %q", a.Cluster)
	}
	return nil
}

// Execute checks the target cluster before delegating to the wrapped executor.
func (g *clusterGuard) Execute(ctx context.Context, a providers.Action) error {
	if err := g.check(a); err != nil {
		return err
	}
	return g.inner.Execute(ctx, a)
}

// Preflight checks the target cluster and delegates to inner when it implements Preflighter.
func (g *clusterGuard) Preflight(ctx context.Context, a providers.Action) error {
	if err := g.check(a); err != nil {
		return err
	}
	if p, ok := g.inner.(Preflighter); ok {
		return p.Preflight(ctx, a)
	}
	return nil
}
