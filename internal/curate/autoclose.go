// SPDX-License-Identifier: Apache-2.0

package curate

import (
	"context"
	"fmt"

	"github.com/Smana/runlore/internal/providers"
)

// autoClosedLabel marks a PR RunLore closed itself (see providers.LabelAutoClosed).
const autoClosedLabel = providers.LabelAutoClosed

// closeAsRunLore comments, labels, then closes. It stops at the first failure, so a PR is
// never closed without its explanation or without the mark that says who closed it.
func closeAsRunLore(ctx context.Context, f Forge, number int, comment string) error {
	if err := f.Comment(ctx, number, comment); err != nil {
		return fmt.Errorf("comment: %w", err)
	}
	if err := f.ReplaceLabel(ctx, number, "", autoClosedLabel); err != nil {
		return fmt.Errorf("label %s: %w", autoClosedLabel, err)
	}
	if err := f.Close(ctx, number); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}
