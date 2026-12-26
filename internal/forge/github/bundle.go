// SPDX-License-Identifier: Apache-2.0

package github

// This file is the contents API: reading and writing one file on a branch.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Smana/runlore/internal/httpx"
)

// errNotBase64 is getFile's refusal of a blob the contents API did not send: it is too large.
var errNotBase64 = errors.New("content is not base64")

// escapePath escapes each segment of a repository path, so a "#", "?" or "%" in a name stays in the
// name: unescaped, "a.md#x.md" reads "a.md", and the fragment or query drops the ref as well.
func escapePath(path string) string {
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// getFile reads a file's content + blob SHA at ref via the contents API.
// A 404 is not an error: found=false says "the branch doesn't have this file".
func (c *Client) getFile(ctx context.Context, path, ref string) (data []byte, sha string, found bool, err error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, "", false, fmt.Errorf("token: %w", err)
	}
	target := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s", c.baseURL, c.owner, c.repo, escapePath(path), url.QueryEscape(ref))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer func() { httpx.Drain(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", false, nil
	}
	if resp.StatusCode/100 != 2 {
		return nil, "", false, &statusError{code: resp.StatusCode, msg: fmt.Sprintf("github GET %s: status %d", path, resp.StatusCode)}
	}
	var out struct {
		SHA      string `json:"sha"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, "", false, err
	}
	// Refuse anything that is not base64. For a blob over 1 MB the contents API
	// answers 200 with an EMPTY content field and encoding "none" — which
	// base64-decodes without error, so a caller that trusts (raw, found) is handed
	// zero bytes from a "successful" read. On the read-modify-write append path
	// that becomes replacing a whole entry with the newest note, since
	// okf.AppendBlock returns the block ALONE when what it appends to is empty.
	// Failing here degrades to the caller's comment fallback; reading nothing
	// silently does not.
	if out.Encoding != "base64" {
		return nil, "", false, fmt.Errorf("github GET %s: content encoding %q, want base64 (blob too large for the contents API?): %w", path, out.Encoding, errNotBase64)
	}
	// The contents API base64-wraps with newlines; the std decoder wants them gone.
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return nil, "", false, err
	}
	return raw, out.SHA, true, nil
}

// putFile creates/updates a file on branch. sha is the current blob SHA when
// updating ("" when creating).
func (c *Client) putFile(ctx context.Context, path, branch, sha, message string, content []byte) error {
	body := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  branch,
	}
	if sha != "" {
		body["sha"] = sha
	}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/%s/contents/%s", c.owner, c.repo, escapePath(path)), body, nil)
}
