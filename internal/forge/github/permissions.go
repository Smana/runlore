// SPDX-License-Identifier: Apache-2.0

package github

import (
	"maps"
	"slices"
	"strings"
)

// Permissions are what an installation token may do: GitHub's permission names, each with
// "read" or "write".
type Permissions map[string]string

// The tokens RunLore asks for. An App may be granted more than one of them needs.
var (
	// KBWrite files and grooms knowledge-base entries: branches, pull requests, issues.
	KBWrite = Permissions{"metadata": "read", "contents": "write", "issues": "write", "pull_requests": "write"}
	// CloneRead clones a repository.
	CloneRead = Permissions{"metadata": "read", "contents": "read"}
	// PullRead reads a pull request and its files.
	PullRead = Permissions{"metadata": "read", "contents": "read", "pull_requests": "read"}
	// RevertWrite pushes a branch and opens a pull request.
	RevertWrite = Permissions{"metadata": "read", "contents": "write", "pull_requests": "write"}

	findRepo = Permissions{"metadata": "read"}
)

// WritePermissions returns a sorted slice of "<name>: <level>" for every
// permission granted above read-only (any non-empty level other than "read").
// Returns nil when all permissions are "read" or empty.
func (p Permissions) WritePermissions() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(p)) {
		if level := p[name]; level != "" && level != "read" {
			out = append(out, name+": "+level)
		}
	}
	return out
}

// within returns the part of p that granted allows, and lists the rest.
func (p Permissions) within(granted map[string]string) (allowed Permissions, missing []string) {
	allowed = Permissions{}
	for _, name := range slices.Sorted(maps.Keys(p)) {
		have := granted[name]
		if have == p[name] || have == "write" {
			allowed[name] = p[name]
			continue
		}
		missing = append(missing, name+": "+p[name])
		if have == "read" {
			allowed[name] = have
		}
	}
	return allowed, missing
}

// repoOf returns the "owner/name" an API path is about, and false when it is about none.
func repoOf(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/repos/")
	if !ok {
		return "", false
	}
	owner, rest, _ := strings.Cut(rest, "/")
	name, _, _ := strings.Cut(rest, "/")
	return owner + "/" + name, true
}
