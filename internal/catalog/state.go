// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"
)

// ErrTracksState refuses a revision that tracks a path where RunLore keeps its own state:
// checking it out would replace that state.
var ErrTracksState = errors.New("the repository tracks a path RunLore keeps for its own state")

// asideMarks start what RunLore adds to a state file's name for a copy it leaves beside it.
var asideMarks = []string{".archived-", ".new-", ".tmp", ".torn-", ".unreadable-"}

// refuseState returns ErrTracksState, naming the path, when commit tracks one of s.State.
func (s *Syncer) refuseState(repo *git.Repository, commit plumbing.Hash) error {
	state, err := s.stateInMirror()
	if err != nil {
		return err
	}
	c, err := repo.CommitObject(commit)
	if err != nil {
		return err
	}
	for _, p := range state {
		name, err := tracked(repo, c.TreeHash, "", p)
		if err != nil {
			return fmt.Errorf("look for RunLore's state in %s: %w", commit, err)
		}
		if name != "" {
			return fmt.Errorf("revision %s refused: %w: %q. Remove that path from the repository, or move RunLore's file out of %s",
				commit, ErrTracksState, name, s.Dir)
		}
	}
	return nil
}

// tracked returns the entry of a tree that takes the place of state, or "". It reads only
// the directories on the way to state, and dir is the path of tree with its slash.
func tracked(repo *git.Repository, tree plumbing.Hash, dir string, state []string) (string, error) {
	t, err := repo.TreeObject(tree)
	if err != nil {
		return "", err
	}
	for _, e := range t.Entries {
		name := dir + e.Name
		if !takes(name, state) {
			continue
		}
		if e.Mode != filemode.Dir || strings.Count(name, "/")+1 >= len(state) {
			return name, nil
		}
		if below, err := tracked(repo, e.Hash, name+"/", state); below != "" || err != nil {
			return below, err
		}
	}
	return "", nil
}

// takes reports whether a tracked path is at state, under it, on the way to it, or a copy
// kept beside it. Case never counts: some filesystems ignore it.
func takes(name string, state []string) bool {
	for i, part := range strings.Split(name, "/") {
		if i == len(state)-1 {
			return strings.EqualFold(part, state[i]) || slices.ContainsFunc(asideMarks, func(mark string) bool {
				n := len(state[i]) + len(mark)
				return len(part) >= n && strings.EqualFold(part[:n], state[i]+mark)
			})
		}
		if !strings.EqualFold(part, state[i]) {
			return false
		}
	}
	return true
}

// untrackState takes s.State out of the mirror's index, so that leaving a revision that
// tracked such a file does not delete it.
func (s *Syncer) untrackState(repo *git.Repository) error {
	state, err := s.stateInMirror()
	if err != nil {
		return err
	}
	idx, err := repo.Storer.Index()
	if err != nil {
		return err
	}
	before := len(idx.Entries)
	idx.Entries = slices.DeleteFunc(idx.Entries, func(e *index.Entry) bool {
		return slices.ContainsFunc(state, func(p []string) bool { return takes(e.Name, p) })
	})
	if len(idx.Entries) == before {
		return nil
	}
	return repo.Storer.SetIndex(idx)
}

// stateInMirror returns the paths of s.State that are inside the mirror, relative to it
// and split at each slash.
func (s *Syncer) stateInMirror() ([][]string, error) {
	dirs, err := spellings(s.Dir)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, p := range s.State {
		if p == "" {
			continue
		}
		paths, err := spellings(p)
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			for _, path := range paths {
				if len(path) > len(dir) && slices.EqualFunc(path[:len(dir)], dir, strings.EqualFold) {
					out = append(out, path[len(dir):])
				}
			}
		}
	}
	return out, nil
}

// spellings returns the absolute path as written, with the links of its directory resolved,
// and with all of them resolved, each split at the slashes.
func spellings(path string) ([][]string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, p := range []string{abs, filepath.Join(resolve(filepath.Dir(abs)), filepath.Base(abs)), resolve(abs)} {
		out = append(out, strings.FieldsFunc(filepath.ToSlash(p), func(r rune) bool { return r == '/' }))
	}
	return out, nil
}

// resolve follows the links of path as far as it exists.
func resolve(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolve(parent), filepath.Base(path))
}
