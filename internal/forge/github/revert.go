// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Smana/runlore/internal/providers"
)

var _ providers.RevertForge = (*Client)(nil)

func splitGitHubRepo(repo string) (owner, name string, err error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(repo), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid github repo %q (want owner/repo)", repo)
	}
	return parts[0], parts[1], nil
}

func encodeGitHubContentPath(p string) string {
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// WebHost is the host that serves the repositories behind the configured API URL.
func (c *Client) WebHost() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	host := providers.FoldASCII(u.Hostname())
	// github.com and GitHub Enterprise Cloud serve their API on an "api." subdomain;
	// Enterprise Server serves it under /api/v3 on the web host itself.
	if host == "api.github.com" || strings.HasSuffix(host, ".ghe.com") {
		host = strings.TrimPrefix(host, "api.")
	}
	return host
}

// DefaultBranch resolves the repository's default branch name and its current HEAD SHA.
func (c *Client) DefaultBranch(ctx context.Context, repo string) (branch, headSHA string, err error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return "", "", err
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, name), nil, &meta); err != nil {
		return "", "", err
	}
	if meta.DefaultBranch == "" {
		return "", "", fmt.Errorf("github repo %s returned empty default_branch", repo)
	}
	head, found, err := c.BranchHead(ctx, repo, meta.DefaultBranch)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", fmt.Errorf("github repo %s has no branch %s", repo, meta.DefaultBranch)
	}
	return meta.DefaultBranch, head, nil
}

// BranchHead returns the commit branch points at, or found=false when there is none.
func (c *Client) BranchHead(ctx context.Context, repo, branch string) (sha string, found bool, err error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return "", false, err
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, name, encodeGitHubContentPath(branch)), nil, &ref); err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return ref.Object.SHA, true, nil
}

// CommitDetail fetches a single commit's parents and message.
func (c *Client) CommitDetail(ctx context.Context, repo, sha string) (providers.CommitDetail, error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return providers.CommitDetail{}, err
	}
	var raw struct {
		SHA     string `json:"sha"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/commits/%s", owner, name, url.PathEscape(sha)), nil, &raw); err != nil {
		return providers.CommitDetail{}, err
	}
	parents := make([]string, 0, len(raw.Parents))
	for _, p := range raw.Parents {
		parents = append(parents, p.SHA)
	}
	return providers.CommitDetail{SHA: raw.SHA, Parents: parents, Message: raw.Commit.Message}, nil
}

// IsAncestor reports whether ancestor is part of descendant's history.
func (c *Client) IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return false, err
	}
	var cmp struct {
		Status    string `json:"status"`
		MergeBase struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	// per_page=1 keeps the answer small: only the relation is read, never the lists.
	p := fmt.Sprintf("/repos/%s/%s/compare/%s...%s?per_page=1", owner, name, url.PathEscape(ancestor), url.PathEscape(descendant))
	if err := c.do(ctx, http.MethodGet, p, nil, &cmp); err != nil {
		return false, err
	}
	return (cmp.Status == "ahead" || cmp.Status == "identical") && strings.EqualFold(cmp.MergeBase.SHA, ancestor), nil
}

// treeSHA returns the root tree of a commit.
func (c *Client) treeSHA(ctx context.Context, owner, name, commit string) (string, error) {
	var out struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/git/commits/%s", owner, name, url.PathEscape(commit)), nil, &out); err != nil {
		return "", err
	}
	return out.Tree.SHA, nil
}

// ListDir returns the entries of one directory. A listing GitHub cut is an error.
func (c *Client) ListDir(ctx context.Context, repo string, dir providers.TreeDir) ([]providers.TreeEntry, error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return nil, err
	}
	sha := dir.SHA
	if sha == "" {
		if sha, err = c.treeSHA(ctx, owner, name, dir.Commit); err != nil {
			return nil, err
		}
	}
	out, complete, err := c.tree(ctx, owner, name, url.PathEscape(sha))
	if err == nil && !complete {
		err = fmt.Errorf("github tree %s of %s is too large to list in full", sha, repo)
	}
	return out, err
}

// ListTree returns every entry of a commit, named by its full path. complete is false when
// GitHub cut the listing (over 100,000 entries or 7 MB).
func (c *Client) ListTree(ctx context.Context, repo, commit string) (entries []providers.TreeEntry, complete bool, err error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return nil, false, err
	}
	sha, err := c.treeSHA(ctx, owner, name, commit)
	if err != nil {
		return nil, false, err
	}
	return c.tree(ctx, owner, name, url.PathEscape(sha)+"?recursive=1")
}

func (c *Client) tree(ctx context.Context, owner, name, which string) (entries []providers.TreeEntry, complete bool, err error) {
	var raw struct {
		Tree []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/git/trees/%s", owner, name, which), nil, &raw); err != nil {
		return nil, false, err
	}
	entries = make([]providers.TreeEntry, 0, len(raw.Tree))
	for _, e := range raw.Tree {
		entries = append(entries, providers.TreeEntry{Name: e.Path, Mode: e.Mode, Type: e.Type, SHA: e.SHA})
	}
	return entries, !raw.Truncated, nil
}

// FindOpenPRsByHead lists the open pull requests from repo's own headBranch.
func (c *Client) FindOpenPRsByHead(ctx context.Context, repo, headBranch string) ([]providers.OpenPR, error) {
	owner, name, err := splitGitHubRepo(repo)
	if err != nil {
		return nil, err
	}
	type side struct {
		Ref  string `json:"ref"`
		Repo struct {
			ID int64 `json:"id"`
		} `json:"repo"`
	}
	var prs []struct {
		HTMLURL string `json:"html_url"`
		Head    side   `json:"head"`
		Base    side   `json:"base"`
	}
	p := fmt.Sprintf("/repos/%s/%s/pulls?state=open&head=%s&per_page=100", owner, name, url.QueryEscape(owner+":"+headBranch))
	if err := c.do(ctx, http.MethodGet, p, nil, &prs); err != nil {
		return nil, err
	}
	var out []providers.OpenPR
	for _, pr := range prs {
		// The filter names an owner, who may have a fork with a branch of the same name.
		if pr.Head.Repo.ID == pr.Base.Repo.ID {
			out = append(out, providers.OpenPR{URL: pr.HTMLURL, BaseBranch: pr.Base.Ref})
		}
	}
	return out, nil
}

// CheckRevertFile accepts every file: the Git Data API writes any mode.
func (c *Client) CheckRevertFile(providers.RevertFileAction) error { return nil }

// CreateRevertBranch builds a single inverse commit on req.BaseSHA via the GitHub Git Data
// API (tree -> commit -> ref). Restored files reuse the parent's blobs, so no content is sent.
func (c *Client) CreateRevertBranch(ctx context.Context, req providers.RevertPRRequest) error {
	owner, name, err := splitGitHubRepo(req.Repo)
	if err != nil {
		return err
	}
	baseTree, err := c.treeSHA(ctx, owner, name, req.BaseSHA)
	if err != nil {
		return err
	}
	type treeEntry struct {
		Path string  `json:"path"`
		Mode string  `json:"mode"`
		Type string  `json:"type"`
		SHA  *string `json:"sha"` // null deletes
	}
	entries := make([]treeEntry, 0, len(req.Files))
	for _, f := range req.Files {
		if f.Delete {
			entries = append(entries, treeEntry{Path: f.Path, Mode: f.BaseMode, Type: "blob"})
			continue
		}
		sha := f.SHA
		entries = append(entries, treeEntry{Path: f.Path, Mode: f.Mode, Type: "blob", SHA: &sha})
	}
	var newTree struct {
		SHA string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/trees", owner, name), map[string]any{
		"base_tree": baseTree,
		"tree":      entries,
	}, &newTree); err != nil {
		return err
	}
	var newCommit struct {
		SHA string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/commits", owner, name), map[string]any{
		"message": req.CommitMessage,
		"tree":    newTree.SHA,
		"parents": []string{req.BaseSHA},
	}, &newCommit); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/refs", owner, name), map[string]any{
		"ref": "refs/heads/" + req.HeadBranch,
		"sha": newCommit.SHA,
	}, nil)
}

// CreateRevertDraftPR opens a Draft pull request from the revert branch.
func (c *Client) CreateRevertDraftPR(ctx context.Context, req providers.RevertPRRequest) (string, int, error) {
	owner, name, err := splitGitHubRepo(req.Repo)
	if err != nil {
		return "", 0, err
	}
	// draft: true is hardcoded; never auto-ready.
	var pr struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls", owner, name), map[string]any{
		"title": req.Title,
		"head":  req.HeadBranch,
		"base":  req.BaseBranch,
		"body":  req.Body,
		"draft": true,
	}, &pr); err != nil {
		return "", 0, err
	}
	return pr.HTMLURL, pr.Number, nil
}
