// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestDedupBackendModel(t *testing.T) {
	for name, tc := range map[string]struct {
		skip, annotate         float64
		wantSkip, wantAnnotate float64
		wantErr                string
	}{
		"defaults":          {wantSkip: 0.85, wantAnnotate: 0.5},
		"explicit bars":     {skip: 0.8, annotate: 0.6, wantSkip: 0.8, wantAnnotate: 0.6},
		"one explicit bar":  {skip: 0.95, wantSkip: 0.95, wantAnnotate: 0.5},
		"unorderable":       {skip: 0.4, wantErr: "must be greater than"},
		"skip out of range": {skip: 1.5, wantErr: "dedup_skip_above"},
		"negative annotate": {annotate: -1, wantErr: "dedup_annotate_above"},
	} {
		c := minimalValidConfig(t)
		c.Forge.DedupBackend = "model"
		c.Forge.DedupSkipAbove, c.Forge.DedupAnnotateAbove = tc.skip, tc.annotate
		ApplyDefaults(c)
		err := c.Validate()
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want %q", name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || c.Forge.DedupSkipAbove != tc.wantSkip || c.Forge.DedupAnnotateAbove != tc.wantAnnotate {
			t.Errorf("%s: err=%v bars=%v/%v", name, err, c.Forge.DedupSkipAbove, c.Forge.DedupAnnotateAbove)
		}
	}
	// bm25 gets no bars it did not ask for.
	c := minimalValidConfig(t)
	c.Forge.DedupBackend = "bm25"
	ApplyDefaults(c)
	if c.Forge.DedupSkipAbove != 0 || c.Forge.DedupAnnotateAbove != 0 {
		t.Errorf("bm25 bars = %v/%v, want unset", c.Forge.DedupSkipAbove, c.Forge.DedupAnnotateAbove)
	}
}

// Causes are compared by default where a model can compare them; an explicit backend is
// never replaced.
func TestDedupBackendDefault(t *testing.T) {
	for name, tc := range map[string]struct {
		backend string
		model   Model
		want    string
		skip    float64
	}{
		"unset, with a model":              {model: Model{Provider: "anthropic"}, want: "model", skip: 0.85},
		"unset, with a base_url only":      {model: Model{BaseURL: "http://vllm:8000/v1"}, want: "model", skip: 0.85},
		"unset, without a model":           {want: "bm25"},
		"unset, openai without a base_url": {model: Model{Provider: "openai"}, want: "bm25"},
		"bm25, with a model":               {backend: "bm25", model: Model{Provider: "anthropic"}, want: "bm25"},
		"bm25, without a model":            {backend: "bm25", want: "bm25"},
		"jev, with a model":                {backend: "jev", model: Model{Provider: "anthropic"}, want: "jev"},
		"model, without a model":           {backend: "model", want: "model", skip: 0.85},
	} {
		var c Config
		c.Model, c.Forge.DedupBackend = tc.model, tc.backend
		ApplyDefaults(&c)
		if c.Forge.DedupBackend != tc.want || c.Forge.DedupSkipAbove != tc.skip {
			t.Errorf("%s: backend=%q skip=%v, want %q %v", name, c.Forge.DedupBackend, c.Forge.DedupSkipAbove, tc.want, tc.skip)
		}
	}
}
