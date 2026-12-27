// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// UpsertRepeatComment records r in the merge request's single repeat note. Only notes by the
// token's own user are read back, so another author's copy of the marker is neither edited
// nor trusted. It posts the note when there is none (see providers.NextRepeatComment).
func (c *Client) UpsertRepeatComment(ctx context.Context, number int, r providers.Repeat) error {
	self, err := c.userID(ctx)
	if err != nil {
		return fmt.Errorf("read own user: %w", err)
	}
	own, err := c.notesBy(ctx, number, self)
	if err != nil {
		return fmt.Errorf("list notes: %w", err)
	}
	// Masked before it enters the marker, or one resource would be counted twice.
	id, body := providers.NextRepeatComment(own, redact.EmailsIn(r))
	if id == 0 {
		return c.CommentOnPR(ctx, number, body)
	}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/projects/%s/merge_requests/%d/notes/%d", c.projectSeg(), number, id),
		map[string]any{"body": body}, nil)
}

// userID is the id of the token's user, read once.
func (c *Client) userID(ctx context.Context) (int64, error) {
	if id := c.selfID.Load(); id != 0 {
		return id, nil
	}
	var u struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &u); err != nil {
		return 0, err
	}
	if u.ID == 0 {
		return 0, errors.New("GET /user returned no id")
	}
	c.selfID.Store(u.ID)
	return u.ID, nil
}

// notesBy fetches the notes the given user wrote on a merge request, following X-Next-Page
// as listPaged does. A list cut at maxListPages is an error: it would post a second note
// on every repeat.
func (c *Client) notesBy(ctx context.Context, number int, author int64) ([]providers.RepeatComment, error) {
	var out []providers.RepeatComment
	for page := 1; page <= maxListPages; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/notes?per_page=%d&page=%d", c.projectSeg(), number, perPage, page)
		data, hdr, err := c.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		var raw []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
			Author    struct {
				ID int64 `json:"id"`
			} `json:"author"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, err
		}
		for _, n := range raw {
			if n.Author.ID == author {
				out = append(out, providers.RepeatComment{ID: n.ID, Body: n.Body, CreatedAt: n.CreatedAt})
			}
		}
		if strings.TrimSpace(hdr.Get("X-Next-Page")) == "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("more than %d pages of notes", maxListPages)
}
