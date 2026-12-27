// SPDX-License-Identifier: Apache-2.0

package revertpr

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/providers"
)

// change is one file that differs between two commits. A zero entry means it is not there.
type change struct {
	path          string
	before, after providers.TreeEntry
}

// state is what a commit holds at a path: the entry there, or the file standing where one
// of its directories would be.
type state struct {
	entry   providers.TreeEntry
	blocked string
	blocker providers.TreeEntry
}

// trees reads the directories of one repository, each once: a directory unchanged between two
// commits has the same hash in both, and most are.
type trees struct {
	ctx  context.Context
	e    *Executor
	repo string
	seen map[providers.TreeDir]map[string]providers.TreeEntry
}

// wholeTree is implemented by a forge that lists a commit's whole tree in one request: the
// checks then take a few requests, not one per directory. Entries are named by their full
// path. complete is false when the forge cut the listing, which is then not used.
type wholeTree interface {
	ListTree(ctx context.Context, repo, commit string) (entries []providers.TreeEntry, complete bool, err error)
}

// load reads the whole tree of a commit, when the forge can.
func (t *trees) load(commit string) error {
	forge, ok := t.e.forge.(wholeTree)
	if !ok {
		return nil
	}
	entries, complete, err := forge.ListTree(t.ctx, t.repo, commit)
	if err != nil {
		return t.e.unreadable("list the files of the repository", err)
	}
	if !complete {
		return nil
	}
	dirs := map[string]map[string]providers.TreeEntry{"": {}}
	for _, en := range entries {
		if en.Type == "tree" {
			dirs[en.Name] = map[string]providers.TreeEntry{}
		}
	}
	for _, en := range entries {
		dir, name := path.Split(en.Name)
		in, ok := dirs[strings.TrimSuffix(dir, "/")]
		if !ok {
			return fmt.Errorf("the forge lists %s but not its directory", en.Name)
		}
		full := en.Name
		en.Name = name
		in[name] = en
		if en.Type == "tree" {
			t.seen[providers.TreeDir{SHA: en.SHA}] = dirs[full]
		}
	}
	t.seen[providers.TreeDir{Commit: commit}] = dirs[""]
	return nil
}

func (e *Executor) trees(ctx context.Context, repo string) *trees {
	return &trees{ctx: ctx, e: e, repo: repo, seen: map[providers.TreeDir]map[string]providers.TreeEntry{}}
}

// list returns dir's entries by name. The zero TreeDir is an empty directory.
func (t *trees) list(dir providers.TreeDir) (map[string]providers.TreeEntry, error) {
	if dir == (providers.TreeDir{}) {
		return nil, nil
	}
	key := dir
	if dir.SHA != "" {
		key = providers.TreeDir{SHA: dir.SHA}
	}
	if m, ok := t.seen[key]; ok {
		return m, nil
	}
	if dir.Path == "" {
		if err := t.load(dir.Commit); err != nil {
			return nil, err
		}
		if m, ok := t.seen[key]; ok {
			return m, nil
		}
	}
	entries, err := t.e.forge.ListDir(t.ctx, t.repo, dir)
	if err != nil {
		return nil, t.e.unreadable("list the files of the repository", err)
	}
	m := make(map[string]providers.TreeEntry, len(entries))
	for _, en := range entries {
		m[en.Name] = en
	}
	t.seen[key] = m
	return m, nil
}

// diff returns the files that differ between two commits, in path order. It descends only
// into directories whose hashes differ.
func (t *trees) diff(from, to string) ([]change, error) {
	var out []change
	err := t.walk(providers.TreeDir{Commit: from}, providers.TreeDir{Commit: to}, "", &out)
	slices.SortFunc(out, func(a, b change) int { return strings.Compare(a.path, b.path) })
	return out, err
}

func (t *trees) walk(from, to providers.TreeDir, prefix string, out *[]change) error {
	a, err := t.list(from)
	if err != nil {
		return err
	}
	b, err := t.list(to)
	if err != nil {
		return err
	}
	names := slices.Collect(maps.Keys(a))
	names = slices.AppendSeq(names, maps.Keys(b))
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		x, y := a[name], b[name]
		if x == y {
			continue
		}
		p := prefix + name
		var none providers.TreeEntry
		switch {
		case x.Type == "commit" || y.Type == "commit":
			return fmt.Errorf("%s is a submodule", p)
		case x.Type == "tree" || y.Type == "tree":
			if (x != none && x.Type != "tree") || (y != none && y.Type != "tree") {
				return fmt.Errorf("a file and a directory changed places at %s", p)
			}
			var sx, sy providers.TreeDir
			if x != none {
				sx = providers.TreeDir{Commit: from.Commit, Path: p, SHA: x.SHA}
			}
			if y != none {
				sy = providers.TreeDir{Commit: to.Commit, Path: p, SHA: y.SHA}
			}
			if err := t.walk(sx, sy, p+"/", out); err != nil {
				return err
			}
		default:
			*out = append(*out, change{path: p, before: x, after: y})
			if len(*out) > maxRevertFiles {
				return fmt.Errorf("it touches more than %d files", maxRevertFiles)
			}
		}
	}
	return nil
}

// at returns what commit holds at the path file.
func (t *trees) at(commit, file string) (state, error) {
	dir := providers.TreeDir{Commit: commit}
	segs := strings.Split(file, "/")
	for i, seg := range segs {
		m, err := t.list(dir)
		if err != nil {
			return state{}, err
		}
		en, ok := m[seg]
		switch {
		case !ok:
			return state{}, nil
		case i == len(segs)-1:
			return state{entry: en}, nil
		case en.Type != "tree":
			return state{blocked: strings.Join(segs[:i+1], "/"), blocker: en}, nil
		}
		dir = providers.TreeDir{Commit: commit, Path: strings.Join(segs[:i+1], "/"), SHA: en.SHA}
	}
	return state{}, nil
}
