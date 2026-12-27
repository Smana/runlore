// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// UpsertRepeatComment records r in the PR's single repeat comment. Only comments by a bot
// are read back, so a human's copy of the marker is neither edited nor trusted. It
// posts the comment when there is none (see providers.NextRepeatComment).
func (c *Client) UpsertRepeatComment(ctx context.Context, number int, r providers.Repeat) error {
	own, err := c.botComments(ctx, number)
	if err != nil {
		return fmt.Errorf("list comments: %w", err)
	}
	// Masked before it enters the marker, or one resource would be counted twice.
	id, body := providers.NextRepeatComment(own, redact.EmailsIn(r))
	if id == 0 {
		return c.Comment(ctx, number, body)
	}
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/issues/comments/%d", c.owner, c.repo, id),
		map[string]any{"body": body}, nil)
}

// botComments fetches ALL pages of the comments a bot wrote on an issue or PR.
func (c *Client) botComments(ctx context.Context, number int) ([]providers.RepeatComment, error) {
	var out []providers.RepeatComment
	for page := 1; ; page++ {
		var raw []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
			User      struct {
				Type string `json:"type"`
			} `json:"user"`
		}
		path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100&page=%d", c.owner, c.repo, number, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
			return nil, err
		}
		for _, m := range raw {
			if m.User.Type == "Bot" {
				out = append(out, providers.RepeatComment{ID: m.ID, Body: m.Body, CreatedAt: m.CreatedAt})
			}
		}
		if len(raw) < 100 { // last page (a full page is exactly 100)
			return out, nil
		}
	}
}
