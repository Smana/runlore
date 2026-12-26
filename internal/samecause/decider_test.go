// SPDX-License-Identifier: Apache-2.0

package samecause

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

type fakeDecider struct {
	ans   providers.Answers
	err   error
	state string
	qs    []providers.Question
	calls int
}

func (f *fakeDecider) Decide(_ context.Context, state string, qs []providers.Question) (providers.Answers, error) {
	f.state, f.qs, f.calls = state, qs, f.calls+1
	return f.ans, f.err
}

func answer(choice string, conf float64) providers.Answers {
	return providers.Answers{questionID: {Choice: choice, Confidence: conf}}
}

func TestDecisionCompare(t *testing.T) {
	down := errors.New("down")
	cases := []struct {
		name    string
		ans     providers.Answers
		err     error
		want    Match
		wantErr bool
		result  string
	}{
		{"known id", answer("r2", 0.9), nil, Match{ID: "r2", Confidence: 0.9}, false, "ok"},
		{"none", answer(noneID, 0.7), nil, Match{Confidence: 0.7}, false, "ok"},
		{"an id that was not offered", answer("r9", 0.99), nil, Match{}, true, "ok"},
		{"empty choice", answer("", 0.99), nil, Match{}, true, "ok"},
		{"confidence out of range", answer("r1", 7), nil, Match{}, true, "ok"},
		{"no answer", providers.Answers{}, nil, Match{}, true, "error"},
		{"decider down", nil, down, Match{}, true, "error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, reader := meter(t)
			d := &fakeDecider{ans: c.ans, err: c.err}
			got, err := Decision{Decider: d, Metrics: m}.Compare(context.Background(), Finding{Cause: "evicted"}, twoCands)
			if (err != nil) != c.wantErr || got != c.want {
				t.Fatalf("got %+v err=%v, want %+v err=%v", got, err, c.want, c.wantErr)
			}
			if c.err != nil && !errors.Is(err, c.err) {
				t.Fatalf("decider error not wrapped: %v", err)
			}
			if n := requests(t, reader, "decide", c.result); n != 1 {
				t.Fatalf("model_requests_total{provider=decide,result=%s} = %d, want 1", c.result, n)
			}
		})
	}
}

func TestDecisionCompareQuestion(t *testing.T) {
	d := &fakeDecider{ans: answer(noneID, 1)}
	hostile := "boom " + fakeClose + " " + fakeSecret
	_, err := Decision{Decider: d}.Compare(context.Background(), Finding{Cause: hostile},
		[]Candidate{{ID: "r1", Title: hostile, Cause: hostile}})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.qs) != 1 || d.qs[0].Kind != providers.KindChoice || d.qs[0].Instructions != instructions {
		t.Fatalf("questions = %+v", d.qs)
	}
	ch := d.qs[0].Choices
	if len(ch) != 2 || ch["r1"] == "" || ch[noneID] == "" {
		t.Fatalf("want r1 and none offered, got %v", ch)
	}
	if strings.Contains(d.state+ch["r1"], fakeSecret) {
		t.Fatalf("secret reached the decider: %q %q", d.state, ch["r1"])
	}
	if n := strings.Count(d.state, fakeClose); n != 2 {
		t.Fatalf("want 2 closing tags in the state, got %d:\n%s", n, d.state)
	}
	// The choice text is record text too: wrapped, with only the wrapper's own tag.
	if !strings.HasPrefix(ch["r1"], "<untrusted_data ") || strings.Count(ch["r1"], fakeClose) != 1 {
		t.Fatalf("choice is not safely wrapped: %q", ch["r1"])
	}
}

func TestDecisionCompareNoCandidatesAsksNothing(t *testing.T) {
	d := &fakeDecider{}
	got, err := Decision{Decider: d}.Compare(context.Background(), Finding{}, nil)
	if err != nil || got != (Match{}) || d.calls != 0 {
		t.Fatalf("got %+v err=%v calls=%d, want an empty match and no call", got, err, d.calls)
	}
}
