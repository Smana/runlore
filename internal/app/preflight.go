// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/providers"
)

var _ action.Preflighter = CompositeExecutor{}

// Preflight asks the backend that would run a, when it can tell.
func (c CompositeExecutor) Preflight(ctx context.Context, a providers.Action) error {
	backend := c.Cluster
	if a.Op == "revert_pr" {
		if c.Revert == nil {
			return errors.New("revert_pr is not configured")
		}
		backend = c.Revert
	}
	if p, ok := backend.(action.Preflighter); ok {
		return p.Preflight(ctx, a)
	}
	return nil
}
