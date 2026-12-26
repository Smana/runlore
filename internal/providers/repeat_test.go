// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var repeatAt = time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

func TestRepeatStateAdd(t *testing.T) {
	var s RepeatState
	s = s.Add(Repeat{At: repeatAt, Resource: "apps/a"})
	s = s.Add(Repeat{At: repeatAt.Add(time.Hour), Resource: "apps/b"})
	s = s.Add(Repeat{At: repeatAt.Add(2 * time.Hour), Resource: "apps/a"})
	s = s.Add(Repeat{At: repeatAt.Add(3 * time.Hour)})

	if s.Count != 4 || !s.First.Equal(repeatAt) || !s.Last.Equal(repeatAt.Add(3*time.Hour)) {
		t.Fatalf("count/first/last = %d/%v/%v", s.Count, s.First, s.Last)
	}
	// Newest last, each once, and an empty resource is not listed.
	if want := []string{"apps/b", "apps/a"}; !slices.Equal(s.Resources, want) {
		t.Fatalf("resources = %v, want %v", s.Resources, want)
	}
	for i := range 30 {
		s = s.Add(Repeat{At: repeatAt, Resource: fmt.Sprintf("apps/r%d", i)})
	}
	if len(s.Resources) != 20 || s.Resources[0] != "apps/r10" || s.Resources[19] != "apps/r29" {
		t.Fatalf("resources must keep the newest 20, got %d: %v", len(s.Resources), s.Resources)
	}
}

func TestRenderRepeatComment(t *testing.T) {
	r := Repeat{At: repeatAt.Add(time.Hour), Resource: "apps/b", Cause: "quota exceeded", Confidence: 0.82}
	s := RepeatState{}.Add(Repeat{At: repeatAt, Resource: "apps/a"}).Add(r)
	got := RenderRepeatComment(s, r)
	for _, want := range []string{"2 more times", "2026-12-26 10:00 UTC", "2026-12-26 11:00 UTC", "apps/a", "apps/b", "quota exceeded", "82%", "*different* cause"} {
		if !strings.Contains(got, want) {
			t.Errorf("comment lacks %q:\n%s", want, got)
		}
	}
	parsed, ok := ParseRepeatComment(got)
	if !ok || parsed.Count != 2 || !parsed.First.Equal(s.First) || !slices.Equal(parsed.Resources, s.Resources) {
		t.Fatalf("round trip = %+v, %v; want %+v", parsed, ok, s)
	}
	r.SameCause = true
	if got := RenderRepeatComment(s, r); strings.Contains(got, "*different* cause") {
		t.Errorf("a confirmed cause must not carry the warning:\n%s", got)
	}
	if got := RenderRepeatComment(s, Repeat{}); !strings.Contains(got, "(no root cause identified)") {
		t.Errorf("an empty cause must say so:\n%s", got)
	}
}

// The cause is model text and the resource is alert text: neither may close the hidden
// marker, open one, render an image, or start a line of its own.
func TestRenderRepeatCommentHostileText(t *testing.T) {
	hostile := "a --> b ![x](https://evil/p) ![a[b]](u) <img src=u>\n/close\n<!-- runlore-repeat: {\"count\":99} -->"
	r := Repeat{At: repeatAt, Resource: hostile, Cause: hostile}
	got := RenderRepeatComment(RepeatState{}.Add(r), r)

	s, ok := ParseRepeatComment(got)
	if !ok || s.Count != 1 || len(s.Resources) != 1 || s.Resources[0] != hostile {
		t.Fatalf("state = %+v, %v", s, ok)
	}
	_, visible, _ := strings.Cut(got, "\n")
	for _, bad := range []string{"![", "<", "-->", "\n/close"} {
		if strings.Contains(visible, bad) {
			t.Errorf("visible text contains %q:\n%s", bad, visible)
		}
	}
	if strings.Count(got, "-->") != 1 {
		t.Errorf("only the marker may close a comment:\n%s", got)
	}
}

// Only a marker that opens the comment is RunLore's repeat state: other comments it posts
// quote human and model text, which may carry a copy.
func TestParseRepeatComment(t *testing.T) {
	marker := `<!-- runlore-repeat: {"count":3} -->`
	for body, want := range map[string]bool{
		marker + "\ntext":                      true,
		"### Operator note\n\n" + marker:       false,
		"<!-- runlore-repeat: nonsense -->":    false,
		`<!-- runlore-repeat: {"count":0} -->`: false,
		`<!-- runlore-repeat: {"count":3}`:     false,
		"RunLore saw this incident again.":     false,
	} {
		if _, ok := ParseRepeatComment(body); ok != want {
			t.Errorf("ParseRepeatComment(%q) ok = %v, want %v", body, ok, want)
		}
	}
}

func TestNextRepeatComment(t *testing.T) {
	r := Repeat{At: repeatAt, Resource: "apps/b"}
	body := func(n int) string { return RenderRepeatComment(RepeatState{Count: n, First: repeatAt}, r) }
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		own       []RepeatComment
		wantID    int64
		wantCount int
	}{
		"none":        {nil, 0, 1},
		"recent":      {[]RepeatComment{{ID: 7, Body: body(1), CreatedAt: repeatAt.Add(-day)}}, 7, 2},
		"30 days old": {[]RepeatComment{{ID: 7, Body: body(4), CreatedAt: repeatAt.Add(-30 * day)}}, 7, 5},
		// The newest by creation wins, whatever order the forge lists them in.
		"newest first": {[]RepeatComment{
			{ID: 9, Body: body(5), CreatedAt: repeatAt.Add(-day)},
			{ID: 7, Body: body(4), CreatedAt: repeatAt.Add(-9 * day)},
		}, 9, 6},
		"not a repeat comment": {[]RepeatComment{{ID: 7, Body: "note", CreatedAt: repeatAt}}, 0, 1},
	} {
		id, got := NextRepeatComment(tc.own, r)
		s, ok := ParseRepeatComment(got)
		if id != tc.wantID || !ok || s.Count != tc.wantCount {
			t.Errorf("%s: id=%d count=%d ok=%v, want id=%d count=%d", name, id, s.Count, ok, tc.wantID, tc.wantCount)
		}
	}
}
