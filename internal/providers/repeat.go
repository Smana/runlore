// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Repeat is one more sighting of an incident that already has an open PR.
type Repeat struct {
	At         time.Time
	Resource   string  // the resource that alerted this time
	Cause      string  // the cause found this time
	Confidence float64 // confidence of the investigation that found it, 0 to 1
	SameCause  bool    // a comparison confirmed the cause; false when only the trigger matched
}

// RepeatState is what the single repeat comment remembers, in a hidden marker.
type RepeatState struct {
	Count     int       `json:"count"`
	First     time.Time `json:"first"`
	Last      time.Time `json:"last"`
	Resources []string  `json:"resources,omitempty"` // newest last, at most 20
}

// RepeatComment is one comment on a PR that RunLore itself wrote, as a forge lists it.
type RepeatComment struct {
	ID        int64
	Body      string
	CreatedAt time.Time
}

const (
	repeatMarkerPrefix = "<!-- runlore-repeat: "
	repeatMaxResources = 20
	repeatTime         = "2006-01-02 15:04 UTC"
)

// Add returns the state with one more sighting. A resource seen again moves to the end.
func (s RepeatState) Add(r Repeat) RepeatState {
	s.Count++
	if s.First.IsZero() {
		s.First = r.At
	}
	s.Last = r.At
	if r.Resource != "" {
		res := slices.DeleteFunc(slices.Clone(s.Resources), func(x string) bool { return x == r.Resource })
		res = append(res, r.Resource)
		s.Resources = res[max(0, len(res)-repeatMaxResources):]
	}
	return s
}

// repeatText puts untrusted text on one line that can neither open or close an HTML
// comment nor load an image. One line also keeps it from starting a GitLab quick action.
var repeatText = strings.NewReplacer("<", "&lt;", ">", "&gt;", "![", "!&#91;")

func repeatInline(s string) string {
	return repeatText.Replace(strings.Join(strings.Fields(s), " "))
}

// RenderRepeatComment renders the one repeat comment of a PR: the state marker, then the
// count, the sightings, the resources and the cause found by r.
func RenderRepeatComment(s RepeatState, r Repeat) string {
	// json.Marshal escapes "<" and ">", so no value can end the marker early. It cannot
	// fail on these types, short of a year past 9999.
	state, _ := json.Marshal(s)
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s -->\n", repeatMarkerPrefix, state)
	times := "times"
	if s.Count == 1 {
		times = "time"
	}
	fmt.Fprintf(&b, "RunLore saw this incident again: %d more %s, first %s, last %s.\n",
		s.Count, times, s.First.UTC().Format(repeatTime), s.Last.UTC().Format(repeatTime))
	if len(s.Resources) > 0 {
		names := make([]string, len(s.Resources))
		for i, n := range s.Resources {
			names[i] = repeatInline(n)
		}
		fmt.Fprintf(&b, "\nResources: %s\n", strings.Join(names, ", "))
	}
	cause := repeatInline(r.Cause)
	if cause == "" {
		cause = "(no root cause identified)"
	}
	fmt.Fprintf(&b, "\nObserved root cause this time (confidence %.0f%%): %s\n", r.Confidence*100, cause)
	if !r.SameCause {
		// The open-PR dedup keys on the trigger, not the cause.
		b.WriteString("\nCoalesced onto this PR rather than re-filing (on alert/GitOps incidents the dedup key is the trigger, not the cause). " +
			"If that differs from the root cause documented above, this symptom may now have a *different* cause — worth a human check.\n")
	}
	return b.String()
}

// ParseRepeatComment reads the state back from a repeat comment. The marker must open the
// body: other comments RunLore posts quote human and model text, which may carry a copy.
// The caller checks the author.
func ParseRepeatComment(body string) (RepeatState, bool) {
	rest, ok := strings.CutPrefix(body, repeatMarkerPrefix)
	if !ok {
		return RepeatState{}, false
	}
	raw, _, ok := strings.Cut(rest, " -->")
	var s RepeatState
	if !ok || json.Unmarshal([]byte(raw), &s) != nil || s.Count < 1 {
		return RepeatState{}, false
	}
	return s, true
}

// NextRepeatComment decides what a forge writes for r, given the comments RunLore wrote on
// the PR: the id of the one to edit, or 0 to post the first one, and the body either way.
// The newest repeat comment is edited whatever its age. There can be two when two
// investigations each posted a first one.
func NextRepeatComment(own []RepeatComment, r Repeat) (editID int64, body string) {
	var state RepeatState
	var newest RepeatComment
	for _, c := range own {
		if s, ok := ParseRepeatComment(c.Body); ok && (newest.ID == 0 || c.CreatedAt.After(newest.CreatedAt)) {
			state, newest = s, c
		}
	}
	return newest.ID, RenderRepeatComment(state.Add(r), r)
}
