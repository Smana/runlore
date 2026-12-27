// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// LiveReport is the serializable output of one live-fire campaign run.
type LiveReport struct {
	At      string       `json:"at"`
	N       int          `json:"n"`   // runs per scenario (live mode); 0 in replay mode
	Ran     int          `json:"ran"` // scenarios actually investigated (not skipped)
	Passed  int          `json:"passed"`
	Skipped int          `json:"skipped"`
	Results []LiveResult `json:"results"`
	// Ungraded is the scenarios that ran but have no verdict; UngradedRuns the runs
	// the judge failed to grade, over every scenario.
	Ungraded     int `json:"ungraded"`
	UngradedRuns int `json:"ungraded_runs"`
}

// NewLiveReport tallies results into a report.
func NewLiveReport(at string, n int, results []LiveResult) LiveReport {
	rep := LiveReport{At: at, N: n, Results: results}
	for _, r := range results {
		if r.Skipped {
			rep.Skipped++
			continue
		}
		rep.Ran++
		rep.UngradedRuns += r.UngradedRuns
		if r.Ungraded {
			rep.Ungraded++
		}
		if r.Pass {
			rep.Passed++
		}
	}
	return rep
}

// JSON is the machine-readable sibling of the markdown report.
func (rep LiveReport) JSON() []byte {
	b, _ := json.MarshalIndent(rep, "", "  ")
	return b
}

// allSources is the column order for the coverage heatmap, derived from the same
// toolSource map that scores it — a hand-listed copy is one more place a group rename
// has to be remembered.
var allSources = SourceGroups()

// Markdown renders the human report: summary, per-scenario table, coverage heatmap.
func (rep LiveReport) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# RunLore eval report — %s\n\n", rep.At)
	fmt.Fprintf(&b, "**Passed %d/%d** graded (%d skipped) · N=%d runs/scenario, pass-rate ≥%.0f%%.\n\n",
		rep.Passed, rep.Ran-rep.Ungraded, rep.Skipped, rep.N, evalMinPassRate*100)
	if rep.UngradedRuns > 0 {
		fmt.Fprintf(&b, "%d run(s) ungraded because the judge failed: they are in no grade. %d scenario(s) UNGRADED.\n\n",
			rep.UngradedRuns, rep.Ungraded)
	}

	b.WriteString("## Scenarios\n\n")
	b.WriteString("| scenario | result | coverage | root_cause | tool errors |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, r := range rep.Results {
		if r.Skipped {
			fmt.Fprintf(&b, "| %s | SKIP | — | — | %s |\n", r.Scenario, r.SkipReason)
			continue
		}
		status, rootCause := "FAIL", fmt.Sprintf("%d", r.DimMedian["root_cause"])
		switch {
		case r.Ungraded:
			status, rootCause = "UNGRADED", "—"
		case r.Pass:
			status = "PASS"
		case r.Flaky:
			status = "FLAKY"
		}
		te := "—"
		if len(r.ToolErrors) > 0 {
			te = strings.Join(r.ToolErrors, ", ")
		}
		fmt.Fprintf(&b, "| %s | %s | %.0f%% | %s | %s |\n", r.Scenario, status, r.CoverageRatio*100, rootCause, te)
	}

	b.WriteString("\n## Coverage heatmap (median touched per source)\n\n")
	b.WriteString("| scenario | " + strings.Join(allSources, " | ") + " |\n")
	b.WriteString("|---|" + strings.Repeat("---|", len(allSources)) + "\n")
	for _, r := range rep.Results {
		if r.Skipped {
			continue
		}
		row := make([]string, len(allSources))
		touched := map[string]bool{}
		if len(r.Runs) > 0 {
			for _, s := range r.Runs[0].Coverage.Touched {
				touched[s] = true
			}
			for _, s := range r.Runs[0].Coverage.Bonus {
				touched[s] = true
			}
		}
		for i, s := range allSources {
			if touched[s] {
				row[i] = "✓"
			} else {
				row[i] = " "
			}
		}
		fmt.Fprintf(&b, "| %s | %s |\n", r.Scenario, strings.Join(row, " | "))
	}
	return b.String()
}

// RegressionsVS returns scenarios that passed in prev but fail/skip now. An ungraded
// scenario says nothing either way.
func (rep LiveReport) RegressionsVS(prev LiveReport) []string {
	was := map[string]bool{}
	for _, r := range prev.Results {
		was[r.Scenario] = r.Pass
	}
	var out []string
	for _, r := range rep.Results {
		if was[r.Scenario] && !r.Pass && !r.Ungraded {
			out = append(out, r.Scenario)
		}
	}
	sort.Strings(out)
	return out
}
