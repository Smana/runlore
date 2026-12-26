// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
)

// Every firing is reported, the ones the policy or the dedup drop included: a re-fire
// is how a resolved alert stops being resolved.
func TestPipelineReportsEveryFiring(t *testing.T) {
	var got []string
	p := NewPipeline(&config.Config{}, &capEnq{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
		WithFiring(func(fp string) { got = append(got, fp) })
	res := DecodeResult{Requests: []investigate.Request{{Title: "t", Fingerprint: "a"}, {Title: "no id"}}}
	p.Ingest(context.Background(), MatchGated, res)
	p.Ingest(context.Background(), MatchGated, res)
	if !slices.Equal(got, []string{"a", "a"}) {
		t.Fatalf("firings = %v, want [a a]", got)
	}
}
