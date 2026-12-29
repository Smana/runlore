// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Smana/runlore/internal/providers"
)

var _ providers.RevertForge = (*Client)(nil)

func repoSeg(repo string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(repo), "/")
	if trimmed == "" || !strings.Contains(trimmed, "/") {
		return "", fmt.Errorf("invalid gitlab project path %q (want group/project)", repo)
	}
	return url.PathEscape(trimmed), nil
}

// WebHost is the host of the configured GitLab instance.
func (c *Client) WebHost() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	return providers.FoldASCII(u.Hostname())
}

// DefaultBranch resolves the project's default branch name and its current HEAD SHA.
func (c *Client) DefaultBranch(ctx context.Context, repo string) (branch, headSHA string, err error) {
	seg, err := repoSeg(repo)
	if err != nil {
		return "", "", err
	}
	var proj struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s", seg), nil, &proj); err != nil {
		return "", "", err
	}
	if proj.DefaultBranch == "" {
		return "", "", fmt.Errorf("gitlab project %s returned empty default_branch", repo)
	}
	head, found, err := c.BranchHead(ctx, repo, proj.DefaultBranch)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", fmt.Errorf("gitlab project %s has no branch %s", repo, proj.DefaultBranch)
	}
	return proj.DefaultBranch, head, nil
}

// BranchHead returns the commit branch points at, or found=false when there is none.
func (c *Client) BranchHead(ctx context.Context, repo, branch string) (sha string, found bool, err error) {
	seg, err := repoSeg(repo)
	if err != nil {
		return "", false, err
	}
	var br struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/repository/branches/%s", seg, url.PathEscape(branch)), nil, &br); err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return br.Commit.ID, true, nil
}

// CommitDetail fetches a single commit's parents and message.
func (c *Client) CommitDetail(ctx context.Context, repo, sha string) (providers.CommitDetail, error) {
	seg, err := repoSeg(repo)
	if err != nil {
		return providers.CommitDetail{}, err
	}
	var meta struct {
		ID        string   `json:"id"`
		ParentIDs []string `json:"parent_ids"`
		Message   string   `json:"message"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/repository/commits/%s", seg, url.PathEscape(sha)), nil, &meta); err != nil {
		return providers.CommitDetail{}, err
	}
	return providers.CommitDetail{SHA: meta.ID, Parents: meta.ParentIDs, Message: meta.Message}, nil
}

// IsAncestor reports whether ancestor is part of descendant's history.
func (c *Client) IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	seg, err := repoSeg(repo)
	if err != nil {
		return false, err
	}
	var base struct {
		ID string `json:"id"`
	}
	q := url.Values{"refs[]": {ancestor, descendant}}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/repository/merge_base?%s", seg, q.Encode()), nil, &base); err != nil {
		return false, err
	}
	return strings.EqualFold(base.ID, ancestor), nil
}

const (
	treePageSize = 100
	maxTreePages = 200
)

// ListDir returns every entry of one directory, following the pagination to its end.
func (c *Client) ListDir(ctx context.Context, repo string, dir providers.TreeDir) ([]providers.TreeEntry, error) {
	seg, err := repoSeg(repo)
	if err != nil {
		return nil, err
	}
	q := url.Values{"ref": {dir.Commit}, "per_page": {strconv.Itoa(treePageSize)}}
	if dir.Path != "" {
		q.Set("path", dir.Path)
	}
	var out []providers.TreeEntry
	page := "1"
	for range maxTreePages {
		q.Set("page", page)
		data, hdr, err := c.request(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/repository/tree?%s", seg, q.Encode()), nil)
		if err != nil {
			return nil, err
		}
		var raw []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Type string `json:"type"`
			Mode string `json:"mode"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, err
		}
		for _, e := range raw {
			out = append(out, providers.TreeEntry{Name: e.Name, Mode: e.Mode, Type: e.Type, SHA: e.ID})
		}
		_, sent := hdr[http.CanonicalHeaderKey("X-Next-Page")]
		switch next := strings.TrimSpace(hdr.Get("X-Next-Page")); {
		case next != "":
			page = next
		case !sent && len(raw) == treePageSize:
			// A proxy dropped the cursor: a full page may not be the last one.
			n, _ := strconv.Atoi(page)
			page = strconv.Itoa(n + 1)
		default:
			return out, nil
		}
	}
	return nil, fmt.Errorf("gitlab directory %q of %s is too large to list in full", dir.Path, repo)
}

// FindOpenPRsByHead lists the open merge requests from this project's headBranch.
func (c *Client) FindOpenPRsByHead(ctx context.Context, repo, headBranch string) ([]providers.OpenPR, error) {
	seg, err := repoSeg(repo)
	if err != nil {
		return nil, err
	}
	var mrs []struct {
		WebURL          string `json:"web_url"`
		TargetBranch    string `json:"target_branch"`
		SourceProjectID int    `json:"source_project_id"`
		TargetProjectID int    `json:"target_project_id"`
	}
	p := fmt.Sprintf("/projects/%s/merge_requests?state=opened&source_branch=%s&per_page=100", seg, url.QueryEscape(headBranch))
	if err := c.do(ctx, http.MethodGet, p, nil, &mrs); err != nil {
		return nil, err
	}
	var out []providers.OpenPR
	for _, mr := range mrs {
		// A fork may open a merge request from a branch of the same name.
		if mr.SourceProjectID == mr.TargetProjectID {
			out = append(out, providers.OpenPR{URL: mr.WebURL, BaseBranch: mr.TargetBranch})
		}
	}
	return out, nil
}

const (
	modeExecutable = "100755"
	modeSymlink    = "120000"
)

// CheckRevertFile refuses what the Commits API cannot write: it makes no symbolic link, and
// turns none into a file.
func (c *Client) CheckRevertFile(f providers.RevertFileAction) error {
	if !f.Delete && f.Mode != f.BaseMode && (f.Mode == modeSymlink || f.BaseMode == modeSymlink) {
		return fmt.Errorf("the GitLab API cannot restore the symbolic link at %s", f.Path)
	}
	return nil
}

// CreateRevertBranch creates the revert branch and its single commit via the Commits API,
// starting from req.BaseSHA. Without "force", an existing branch makes GitLab refuse.
func (c *Client) CreateRevertBranch(ctx context.Context, req providers.RevertPRRequest) error {
	seg, err := repoSeg(req.Repo)
	if err != nil {
		return err
	}
	actions := make([]map[string]any, 0, len(req.Files))
	for _, f := range req.Files {
		if f.Delete {
			actions = append(actions, map[string]any{"action": "delete", "file_path": f.Path})
			continue
		}
		content, _, err := c.request(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/repository/blobs/%s/raw", seg, url.PathEscape(f.SHA)), nil)
		if err != nil {
			return err
		}
		act := map[string]any{
			"action":    "update",
			"file_path": f.Path,
			"content":   base64.StdEncoding.EncodeToString(content),
			"encoding":  "base64",
		}
		if f.BaseMode == "" {
			act["action"] = "create"
			act["execute_filemode"] = f.Mode == modeExecutable
		}
		actions = append(actions, act)
		if f.BaseMode != "" && f.Mode != f.BaseMode {
			actions = append(actions, map[string]any{
				"action":           "chmod",
				"file_path":        f.Path,
				"execute_filemode": f.Mode == modeExecutable,
			})
		}
	}
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/projects/%s/repository/commits", seg), map[string]any{
		"branch":         req.HeadBranch,
		"start_sha":      req.BaseSHA,
		"commit_message": req.CommitMessage,
		"actions":        actions,
	}, nil)
}

// CreateRevertDraftPR opens a Draft merge request from the revert branch.
func (c *Client) CreateRevertDraftPR(ctx context.Context, req providers.RevertPRRequest) (string, int, error) {
	seg, err := repoSeg(req.Repo)
	if err != nil {
		return "", 0, err
	}
	title := req.Title
	if !strings.HasPrefix(title, "Draft: ") {
		title = "Draft: " + title
	}
	var mr struct {
		WebURL string `json:"web_url"`
		IID    int    `json:"iid"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/projects/%s/merge_requests", seg), map[string]any{
		"title":                title,
		"source_branch":        req.HeadBranch,
		"target_branch":        req.BaseBranch,
		"description":          req.Body,
		"remove_source_branch": true,
	}, &mr); err != nil {
		return "", 0, err
	}
	return mr.WebURL, mr.IID, nil
}
