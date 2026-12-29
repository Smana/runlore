// SPDX-License-Identifier: Apache-2.0

package revertpr_test

// An in-memory Git repository served as the GitHub and the GitLab REST API, so the executor
// is tested through the real forge clients.

import (
	"context"
	"crypto/sha1" //nolint:gosec // names fake Git objects
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	github "github.com/Smana/runlore/internal/forge/github"
	gitlab "github.com/Smana/runlore/internal/forge/gitlab"
	"github.com/Smana/runlore/internal/providers"
)

const (
	regular    = "100644"
	executable = "100755"
	symlink    = "120000"
	submodule  = "160000"
)

type file struct{ mode, data string }

type snapshot map[string]file

type commit struct {
	parents []string
	message string
	files   snapshot
}

type pull struct {
	url, base string
	fork      bool // from a branch of the same name in a fork
}

type node struct {
	Name, Mode, Type, SHA string
}

type repo struct {
	t  *testing.T
	mu sync.Mutex

	commits  map[string]commit
	branches map[string]string
	trees    map[string][]node
	blobs    map[string]string
	open     map[string][]pull // open pull requests, by head branch

	requests []string // "METHOD path"
	writes   []string // bodies of writing requests
	seq      int

	failPR       int    // fail this many pull request creations
	beforeCommit func() // runs before a GitLab commit is applied
	cutTrees     bool   // GitHub cuts the listing of a whole tree
	crlf         bool   // GitLab rewrites line endings on commit
}

func newRepo(t *testing.T) *repo {
	return &repo{
		t: t, commits: map[string]commit{}, branches: map[string]string{},
		trees: map[string][]node{}, blobs: map[string]string{}, open: map[string][]pull{},
	}
}

func hash(s string) string {
	h := sha1.Sum([]byte(s)) //nolint:gosec // fake object names
	return hex.EncodeToString(h[:])
}

// tree stores the directory of files under prefix and returns its hash.
func (r *repo) tree(files snapshot, prefix string) string {
	var nodes []node
	dirs := map[string]bool{}
	for p, f := range files {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		if dir, _, nested := strings.Cut(rest, "/"); nested {
			dirs[dir] = true
			continue
		}
		n := node{Name: rest, Mode: f.mode, Type: "blob", SHA: hash("blob " + f.data)}
		if f.mode == submodule {
			n.Type, n.SHA = "commit", f.data
		} else {
			r.blobs[n.SHA] = f.data
		}
		nodes = append(nodes, n)
	}
	for d := range dirs {
		nodes = append(nodes, node{Name: d, Mode: "040000", Type: "tree", SHA: r.tree(files, prefix+d+"/")})
	}
	slices.SortFunc(nodes, func(a, b node) int { return strings.Compare(a.Name, b.Name) })
	sha := hash(fmt.Sprint("tree ", nodes))
	r.trees[sha] = nodes
	return sha
}

func (r *repo) add(message string, files snapshot, parents ...string) string {
	r.seq++
	sha := hash(fmt.Sprint("commit ", r.seq, message))
	r.commits[sha] = commit{parents: parents, message: message, files: maps.Clone(files)}
	r.tree(files, "")
	return sha
}

// push commits the changes on top of branch; a nil entry deletes a file.
func (r *repo) push(branch, message string, changes map[string]*file) string {
	parent := r.branches[branch]
	files := maps.Clone(r.commits[parent].files)
	if files == nil {
		files = snapshot{}
	}
	for p, f := range changes {
		if f == nil {
			delete(files, p)
		} else {
			files[p] = *f
		}
	}
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	r.branches[branch] = r.add(message, files, parents...)
	return r.branches[branch]
}

func f(data string) *file { return &file{mode: regular, data: data} }

func (r *repo) ancestors(sha string) map[string]bool {
	out := map[string]bool{}
	for todo := []string{sha}; len(todo) > 0; {
		s := todo[0]
		todo = todo[1:]
		if !out[s] {
			out[s] = true
			todo = append(todo, r.commits[s].parents...)
		}
	}
	return out
}

func (r *repo) mergeBase(a, b string) string {
	in := r.ancestors(b)
	for todo := []string{a}; len(todo) > 0; {
		s := todo[0]
		todo = todo[1:]
		if in[s] {
			return s
		}
		todo = append(todo, r.commits[s].parents...)
	}
	return ""
}

// wrote reports the requests that could change the repository.
func (r *repo) wrote() []string {
	var out []string
	for _, q := range r.requests {
		if !strings.HasPrefix(q, "GET ") {
			out = append(out, q)
		}
	}
	return out
}

func reply(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

func refuse(w http.ResponseWriter, code int, why string) {
	w.WriteHeader(code)
	reply(w, map[string]string{"message": why})
}

func (r *repo) serve(h func(w http.ResponseWriter, req *http.Request, path string, body map[string]any)) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		path := req.URL.EscapedPath()
		r.requests = append(r.requests, req.Method+" "+path)
		var body map[string]any
		if req.Method != http.MethodGet {
			_ = json.NewDecoder(req.Body).Decode(&body)
			b, _ := json.Marshal(body)
			r.writes = append(r.writes, string(b))
		}
		h(w, req, path, body)
	}))
	r.t.Cleanup(srv.Close)
	return srv
}

func str(body map[string]any, key string) string { s, _ := body[key].(string); return s }

func (r *repo) openPR(w http.ResponseWriter, head, base string) {
	if r.failPR > 0 {
		r.failPR--
		refuse(w, http.StatusBadGateway, "try later")
		return
	}
	const url = "https://forge/pr/1"
	r.open[head] = append(r.open[head], pull{url: url, base: base})
	reply(w, map[string]any{"html_url": url, "web_url": url, "number": 1, "iid": 1})
}

func (r *repo) github() providers.RevertForge {
	staged := map[string]snapshot{} // trees posted and not yet committed
	srv := r.serve(func(w http.ResponseWriter, req *http.Request, path string, body map[string]any) {
		rest, ok := strings.CutPrefix(path, "/repos/org/gitops")
		if !ok {
			refuse(w, http.StatusNotFound, "no such repository")
			return
		}
		switch get := req.Method == http.MethodGet; {
		case get && rest == "":
			reply(w, map[string]any{"default_branch": "main"})
		case get && strings.HasPrefix(rest, "/git/ref/heads/"):
			sha, found := r.branches[strings.TrimPrefix(rest, "/git/ref/heads/")]
			if !found {
				refuse(w, http.StatusNotFound, "Not Found")
				return
			}
			reply(w, map[string]any{"object": map[string]any{"sha": sha}})
		case get && strings.HasPrefix(rest, "/commits/"):
			sha := strings.TrimPrefix(rest, "/commits/")
			c, found := r.commits[sha]
			if !found {
				refuse(w, http.StatusNotFound, "Not Found")
				return
			}
			parents := []map[string]any{}
			for _, p := range c.parents {
				parents = append(parents, map[string]any{"sha": p})
			}
			reply(w, map[string]any{"sha": sha, "parents": parents, "commit": map[string]any{"message": c.message}})
		case get && strings.HasPrefix(rest, "/compare/"):
			a, b, _ := strings.Cut(strings.TrimPrefix(rest, "/compare/"), "...")
			base := r.mergeBase(a, b)
			status := "diverged"
			switch {
			case a == b:
				status = "identical"
			case base == a:
				status = "ahead"
			case base == b:
				status = "behind"
			}
			// The real API lists at most 300 files.
			var files []map[string]any
			for p, v := range r.commits[b].files {
				if r.commits[a].files[p] != v && len(files) < 300 {
					files = append(files, map[string]any{"filename": p})
				}
			}
			reply(w, map[string]any{"status": status, "merge_base_commit": map[string]any{"sha": base}, "files": files})
		case get && strings.HasPrefix(rest, "/git/commits/"):
			c := r.commits[strings.TrimPrefix(rest, "/git/commits/")]
			reply(w, map[string]any{"tree": map[string]any{"sha": r.tree(c.files, "")}})
		case get && strings.HasPrefix(rest, "/git/trees/"):
			nodes, found := r.trees[strings.TrimPrefix(rest, "/git/trees/")]
			if !found {
				refuse(w, http.StatusNotFound, "Not Found")
				return
			}
			recursive := req.URL.Query().Get("recursive") != ""
			out := []map[string]any{}
			var list func(nodes []node, prefix string)
			list = func(nodes []node, prefix string) {
				for _, n := range nodes {
					out = append(out, map[string]any{"path": prefix + n.Name, "mode": n.Mode, "type": n.Type, "sha": n.SHA})
					if recursive && n.Type == "tree" {
						list(r.trees[n.SHA], prefix+n.Name+"/")
					}
				}
			}
			list(nodes, "")
			cut := recursive && r.cutTrees
			if cut {
				out = out[:len(out)/2]
			}
			reply(w, map[string]any{"tree": out, "truncated": cut})
		case get && rest == "/pulls":
			head := strings.TrimPrefix(req.URL.Query().Get("head"), "org:")
			prs := []map[string]any{}
			for i, pr := range r.open[head] {
				from := 1
				if pr.fork {
					from = 2
				}
				prs = append(prs, map[string]any{"html_url": pr.url, "number": i + 1,
					"head": map[string]any{"ref": head, "repo": map[string]any{"id": from}},
					"base": map[string]any{"ref": pr.base, "repo": map[string]any{"id": 1}}})
			}
			reply(w, prs)
		case rest == "/git/trees":
			files := snapshot{}
			for _, c := range r.commits {
				if r.tree(c.files, "") == str(body, "base_tree") {
					files = maps.Clone(c.files)
				}
			}
			entries, _ := body["tree"].([]any)
			for _, e := range entries {
				m, _ := e.(map[string]any)
				if m["sha"] == nil {
					delete(files, str(m, "path"))
					continue
				}
				data, found := r.blobs[str(m, "sha")]
				if !found {
					refuse(w, http.StatusUnprocessableEntity, "no such blob")
					return
				}
				files[str(m, "path")] = file{mode: str(m, "mode"), data: data}
			}
			sha := r.tree(files, "")
			staged[sha] = files
			reply(w, map[string]any{"sha": sha})
		case rest == "/git/commits":
			parents, _ := body["parents"].([]any)
			parent, _ := parents[0].(string)
			reply(w, map[string]any{"sha": r.add(str(body, "message"), staged[str(body, "tree")], parent)})
		case rest == "/git/refs":
			name := strings.TrimPrefix(str(body, "ref"), "refs/heads/")
			if _, taken := r.branches[name]; taken {
				refuse(w, http.StatusUnprocessableEntity, "Reference already exists")
				return
			}
			r.branches[name] = str(body, "sha")
			reply(w, map[string]any{})
		case rest == "/pulls":
			r.openPR(w, str(body, "head"), str(body, "base"))
		default:
			refuse(w, http.StatusNotFound, "unexpected "+req.Method+" "+path)
		}
	})
	return github.New(srv.URL, "", "", "", func(context.Context) (string, error) { return "tok", nil })
}

func (r *repo) gitlab() providers.RevertForge {
	srv := r.serve(func(w http.ResponseWriter, req *http.Request, path string, body map[string]any) {
		rest, ok := strings.CutPrefix(path, "/api/v4/projects/org%2Fgitops")
		if !ok {
			refuse(w, http.StatusNotFound, "no such project")
			return
		}
		q := req.URL.Query()
		switch get := req.Method == http.MethodGet; {
		case get && rest == "":
			reply(w, map[string]any{"default_branch": "main"})
		case get && strings.HasPrefix(rest, "/repository/branches/"):
			sha, found := r.branches[strings.ReplaceAll(strings.TrimPrefix(rest, "/repository/branches/"), "%2F", "/")]
			if !found {
				refuse(w, http.StatusNotFound, "404 Branch Not Found")
				return
			}
			reply(w, map[string]any{"commit": map[string]any{"id": sha}})
		case get && rest == "/repository/merge_base":
			refs := q["refs[]"]
			reply(w, map[string]any{"id": r.mergeBase(refs[0], refs[1])})
		case get && strings.HasPrefix(rest, "/repository/commits/"):
			sha := strings.TrimPrefix(rest, "/repository/commits/")
			c, found := r.commits[sha]
			if !found {
				refuse(w, http.StatusNotFound, "404 Commit Not Found")
				return
			}
			reply(w, map[string]any{"id": sha, "parent_ids": c.parents, "message": c.message})
		case get && rest == "/repository/tree":
			sha := r.tree(r.commits[q.Get("ref")].files, "")
			if p := q.Get("path"); p != "" {
				for _, seg := range strings.Split(p, "/") {
					i := slices.IndexFunc(r.trees[sha], func(n node) bool { return n.Name == seg && n.Type == "tree" })
					if i < 0 {
						refuse(w, http.StatusNotFound, "404 Tree Not Found")
						return
					}
					sha = r.trees[sha][i].SHA
				}
			}
			size, _ := strconv.Atoi(q.Get("per_page"))
			page, _ := strconv.Atoi(q.Get("page"))
			nodes := r.trees[sha]
			from, to := min((page-1)*size, len(nodes)), min(page*size, len(nodes))
			next := ""
			if to < len(nodes) {
				next = strconv.Itoa(page + 1)
			}
			w.Header().Set("X-Next-Page", next)
			out := []map[string]any{}
			for _, n := range nodes[from:to] {
				out = append(out, map[string]any{"id": n.SHA, "name": n.Name, "type": n.Type, "mode": n.Mode})
			}
			reply(w, out)
		case get && strings.HasPrefix(rest, "/repository/blobs/"):
			data, found := r.blobs[strings.TrimSuffix(strings.TrimPrefix(rest, "/repository/blobs/"), "/raw")]
			if !found {
				refuse(w, http.StatusNotFound, "404 Blob Not Found")
				return
			}
			_, _ = w.Write([]byte(data))
		case get && rest == "/merge_requests":
			mrs := []map[string]any{}
			for i, mr := range r.open[q.Get("source_branch")] {
				from := 1
				if mr.fork {
					from = 2
				}
				mrs = append(mrs, map[string]any{"web_url": mr.url, "iid": i + 1, "target_branch": mr.base,
					"source_project_id": from, "target_project_id": 1})
			}
			reply(w, mrs)
		case rest == "/repository/commits":
			r.gitlabCommit(w, body)
		case rest == "/merge_requests":
			r.openPR(w, str(body, "source_branch"), str(body, "target_branch"))
		default:
			refuse(w, http.StatusNotFound, "unexpected "+req.Method+" "+path)
		}
	})
	return gitlab.New(srv.URL, "", "", func(context.Context) (string, error) { return "tok", nil })
}

// gitlabCommit applies actions as GitLab does: an update keeps the file's mode.
func (r *repo) gitlabCommit(w http.ResponseWriter, body map[string]any) {
	if r.beforeCommit != nil {
		r.beforeCommit()
	}
	branch := str(body, "branch")
	if _, taken := r.branches[branch]; taken {
		refuse(w, http.StatusBadRequest, "A branch called '"+branch+"' already exists")
		return
	}
	start := str(body, "start_sha")
	if start == "" {
		start = r.branches[str(body, "start_branch")]
	}
	files := maps.Clone(r.commits[start].files)
	actions, _ := body["actions"].([]any)
	for _, a := range actions {
		m, _ := a.(map[string]any)
		p := str(m, "file_path")
		old, exists := files[p]
		if exists == (str(m, "action") == "create") {
			refuse(w, http.StatusBadRequest, "A file with this name does or does not exist: "+p)
			return
		}
		data, _ := base64.StdEncoding.DecodeString(str(m, "content"))
		if r.crlf {
			data = []byte(strings.ReplaceAll(string(data), "\n", "\r\n"))
		}
		mode := regular
		if m["execute_filemode"] == true {
			mode = executable
		}
		switch str(m, "action") {
		case "create":
			files[p] = file{mode: mode, data: string(data)}
		case "update":
			files[p] = file{mode: old.mode, data: string(data)}
		case "chmod":
			files[p] = file{mode: mode, data: old.data}
		case "delete":
			delete(files, p)
		}
	}
	r.branches[branch] = r.add(str(body, "commit_message"), files, start)
	reply(w, map[string]any{"id": r.branches[branch]})
}
