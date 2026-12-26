// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"encoding/json"
	"strings"
)

// Identity is what a KB pull request records about its entry, so a later finding can
// be compared with the draft without fetching the file.
type Identity struct {
	Resource      string `json:"resource,omitempty"`
	AlertResource string `json:"alert_resource,omitempty"`
	Cause         string `json:"cause,omitempty"`
}

const (
	identityMarkerPrefix = "<!-- runlore-identity: "
	identityCauseRunes   = 600
)

// IdentityMarker renders the hidden PR-body marker carrying id, with the cause cut to
// 600 runes. It returns "" for an empty identity. The caller redacts the cause.
func IdentityMarker(id Identity) string {
	if id == (Identity{}) {
		return ""
	}
	if r := []rune(id.Cause); len(r) > identityCauseRunes {
		id.Cause = string(r[:identityCauseRunes])
	}
	// json.Marshal escapes "<" and ">", so no value can close the comment or open a
	// second marker. It cannot fail on strings.
	b, _ := json.Marshal(id)
	return identityMarkerPrefix + string(b) + " -->"
}

// ParseIdentityMarker reads the identity back from a PR body. The LAST marker counts:
// RunLore writes its own after every untrusted segment. Like the fingerprint marker it
// is only as trustworthy as the right to edit the PR body.
func ParseIdentityMarker(body string) (Identity, bool) {
	i := strings.LastIndex(body, identityMarkerPrefix)
	if i < 0 {
		return Identity{}, false
	}
	raw, _, ok := strings.Cut(body[i+len(identityMarkerPrefix):], " -->")
	var id Identity
	if !ok || json.Unmarshal([]byte(raw), &id) != nil || id == (Identity{}) {
		return Identity{}, false
	}
	return id, true
}

// ResourceIdentityRef rewrites a rendered "namespace/name" resource ref to the
// identity two refs are compared by, reusing ParseResourceID, the single source of
// truth the recall gate and the curator keys already read.
//
// Only the NAME half is rewritten, and the ref is cut on the FIRST "/": a Kubernetes
// namespace never contains one, so a slash-style ARN ("…:instance/i-0abc") survives
// whole in the name half. A ref with no "/" is a bare namespace and is returned
// untouched.
//
// The account is appended when the name carried one, with "@", the shape
// DupFingerprint qualifies its ref with: collapsing an ARN to its bare identifier
// would otherwise make two accounts' instances of one name equal. A Kubernetes ref
// never has an account, so its bytes are unchanged.
//
// Known residual: a ref only says which account it is in when it was spelled as an
// ARN, so the ARN and the short spelling of one cloud resource stay apart.
func ResourceIdentityRef(ref string) string {
	namespace, name, scoped := strings.Cut(ref, "/")
	if !scoped {
		return ref
	}
	id := ParseResourceID(name)
	out := namespace + "/" + id.Name
	if id.Account != "" {
		out += "@" + id.Account
	}
	return out
}
