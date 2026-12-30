// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/Smana/runlore/internal/providers"
)

// Preflighter is implemented by an executor that can tell, before a person is asked,
// whether an action would be refused. Preflight writes nothing. Execute must make the same
// checks again: the approval may come much later.
type Preflighter interface {
	Preflight(ctx context.Context, a providers.Action) error
}

// Describe says what an action will really do, from the fields the server set, never from
// the model's text. It is "" for a suggestion.
//
// A target's name is still a string the model chose, so every rune that no Kubernetes
// name or repository path holds is written as an escape: the result cannot break a line,
// add a mention or a link, or hide part of itself on any notifier. It is never cut.
func Describe(a providers.Action) string {
	if a.Op == "" {
		return ""
	}
	op := inert(a.Op, "")
	if a.Op == "revert_pr" {
		if a.Revert == nil {
			return op + " (no target)"
		}
		sha := strings.TrimSpace(a.Revert.CommitSHA)
		if len(sha) > 12 {
			sha = sha[:12]
		}
		return op + " " + inert(strings.TrimSpace(a.Revert.Repo), "/") + "@" + inert(sha, "")
	}
	name := inert(a.Target.Name, "")
	if a.Target.Namespace != "" {
		name = inert(a.Target.Namespace, "") + "/" + name
	}
	desc := op + " " + inert(a.Target.Kind, "") + " " + name
	if a.Cluster != "" {
		desc += " on " + inert(a.Cluster, "")
	}
	return desc
}

// inert keeps letters, digits, ".", "_", "-" and the runes of also, and escapes the rest.
func inert(s, also string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-', strings.ContainsRune(also, r):
			b.WriteRune(r)
		case r < 0x80:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u{%x}`, r)
		}
	}
	return b.String()
}

var (
	commitSHARe = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	linkPartRe  = regexp.MustCompile(`^[A-Za-z0-9._/:-]+$`)
)

// CommitURL links the commit a revert_pr undoes, or "" when no safe link can be built.
// A link to any repository but the one that is reverted is not safe.
func CommitURL(a providers.Action) string {
	if a.Op != "revert_pr" || a.Revert == nil {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(a.Revert.RepoURL))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	sha := strings.TrimSpace(a.Revert.CommitSHA)
	// Folded as repoAllowed folds it: two folding rules disagree on some input.
	want, got := strings.ToLower(strings.TrimSpace(a.Revert.Repo)), strings.ToLower(path)
	if got != want || !commitSHARe.MatchString(sha) ||
		!linkPartRe.MatchString(u.Host) || !linkPartRe.MatchString(path) {
		return ""
	}
	return "https://" + u.Host + "/" + path + "/commit/" + sha
}
