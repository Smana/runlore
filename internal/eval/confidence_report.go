// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/providers"
)

// The proof the rules' score has to pass before it becomes the default.
const (
	proofBar       = 0.75 // no wrong finding may reach it
	proofIncidents = 17
	proofRuns      = 5
)

const noteNotReviewed = "not reviewed"

// ConfidenceRun is one replay of a recorded incident, scored both ways.
type ConfidenceRun struct {
	Case   string
	Scored bool   // false for a broken or unreviewed run; Note says which
	Note   string // why the run has no score
	// NoFindings says how a run ended when its investigation submitted none; "" when it did.
	NoFindings string
	Right      bool // it passes the case's expectations, its confidence floor aside
	Recalled   bool // answered from the catalog: the rules do not score it
	// Model is the score investigation.confidence: model delivers, Rules the one rules does.
	Model, Rules           float64
	ModelDraft, RulesDraft bool   // the curator would draft it at forge.min_confidence
	Facts                  string // the facts behind Rules

	// What the run answered, redacted and whole, so a campaign can be graded again
	// without paying for it twice.
	Claim   string   // the text Right was decided on
	Answer  string   // the claim with its evidence, open questions and what it ruled out
	Missing []string // why Right is false
}

// ScoreSummary is what one of the two scores did over a campaign.
type ScoreSummary struct {
	LowestRight  float64 // NaN when no finding was right
	HighestWrong float64 // NaN when no finding was wrong
	RightAtBar   int     // right findings that reach 0.75
	WrongAtBar   int     // wrong findings that reach 0.75
	MedianSpread float64 // median over incidents of highest minus lowest score
	Drafts       int
}

// ConfidenceReport compares the model's score with the rules' over a campaign.
type ConfidenceReport struct {
	Model, Rules ScoreSummary
	Unscored     int
	Missing      int           // runs a stopped campaign never made
	Answers      []AnswerCount // how the model answered, per call
	runs         []ConfidenceRun
	draftBar     float64
}

// NewConfidenceReport summarises runs; draftBar is forge.min_confidence.
func NewConfidenceReport(runs []ConfidenceRun, draftBar float64) ConfidenceReport {
	rep := ConfidenceReport{runs: runs, draftBar: draftBar}
	for _, r := range runs {
		if !r.Scored {
			rep.Unscored++
		}
	}
	rep.Model = summarize(runs, func(r ConfidenceRun) (float64, bool) { return r.Model, r.ModelDraft })
	rep.Rules = summarize(runs, func(r ConfidenceRun) (float64, bool) { return r.Rules, r.RulesDraft })
	return rep
}

func summarize(runs []ConfidenceRun, of func(ConfidenceRun) (float64, bool)) ScoreSummary {
	s := ScoreSummary{LowestRight: math.NaN(), HighestWrong: math.NaN()}
	perCase := map[string][]float64{}
	for _, r := range runs {
		if !r.Scored {
			continue
		}
		score, draft := of(r)
		perCase[r.Case] = append(perCase[r.Case], score)
		if draft {
			s.Drafts++
		}
		switch {
		case r.Right:
			if math.IsNaN(s.LowestRight) || score < s.LowestRight {
				s.LowestRight = score
			}
			if score >= proofBar {
				s.RightAtBar++
			}
		default:
			if math.IsNaN(s.HighestWrong) || score > s.HighestWrong {
				s.HighestWrong = score
			}
			if score >= proofBar {
				s.WrongAtBar++
			}
		}
	}
	var spreads []float64
	for _, scores := range perCase {
		spreads = append(spreads, slices.Max(scores)-slices.Min(scores))
	}
	if len(spreads) > 0 {
		s.MedianSpread = medianFloat(spreads)
	}
	return s
}

func (rep ConfidenceReport) scored() bool { return len(rep.runs) > rep.Unscored }

// NoWrongAtBar is the first condition: no wrong finding reaches 0.75 by the rules.
func (rep ConfidenceReport) NoWrongAtBar() bool { return rep.scored() && rep.Rules.WrongAtBar == 0 }

// AsManyRight is the second: the rules take at least as many right findings to 0.75.
func (rep ConfidenceReport) AsManyRight() bool {
	return rep.scored() && rep.Rules.RightAtBar >= rep.Model.RightAtBar
}

// SmallerSpread is the third: the rules' median spread per incident is smaller.
func (rep ConfidenceReport) SmallerSpread() bool {
	return rep.scored() && rep.Rules.MedianSpread < rep.Model.MedianSpread-1e-9
}

// complete reports that the campaign is the proof: every run made, on enough incidents.
func (rep ConfidenceReport) complete() bool {
	per := map[string]int{}
	for _, r := range rep.runs {
		per[r.Case]++
	}
	full := 0
	for _, n := range per {
		if n >= proofRuns {
			full++
		}
	}
	return rep.Missing == 0 && full >= proofIncidents
}

// String renders the report as Markdown.
func (rep ConfidenceReport) String() string {
	var names []string
	byCase := map[string][]ConfidenceRun{}
	for _, r := range rep.runs {
		if _, ok := byCase[r.Case]; !ok {
			names = append(names, r.Case)
		}
		byCase[r.Case] = append(byCase[r.Case], r)
	}
	num := func(v float64) string {
		if math.IsNaN(v) {
			return "—"
		}
		return fmt.Sprintf("%.2f", v)
	}

	var b strings.Builder
	b.WriteString("# Confidence report: model's score vs rules\n\n")
	if rep.Missing > 0 {
		fmt.Fprintf(&b, "**Stopped early: %d of %d runs are missing.** What follows covers the runs that were made.\n\n",
			rep.Missing, len(rep.runs)+rep.Missing)
	}
	fmt.Fprintf(&b, "Each cell is model / rules. Drafts are counted at forge.min_confidence = %.2f.\n\n", rep.draftBar)
	b.WriteString("| incident | scored runs | right | lowest right | highest wrong | spread | drafts |\n|---|---|---|---|---|---|---|\n")
	row := func(name string, runs []ConfidenceRun, m, r ScoreSummary) {
		scored, right := 0, 0
		for _, run := range runs {
			if run.Scored {
				scored++
				if run.Right {
					right++
				}
			}
		}
		fmt.Fprintf(&b, "| %s | %d of %d | %d | %s / %s | %s / %s | %.2f / %.2f | %d / %d |\n", name, scored, len(runs), right,
			num(m.LowestRight), num(r.LowestRight), num(m.HighestWrong), num(r.HighestWrong),
			m.MedianSpread, r.MedianSpread, m.Drafts, r.Drafts)
	}
	full := 0
	for _, name := range names {
		sub := NewConfidenceReport(byCase[name], rep.draftBar)
		row(name, byCase[name], sub.Model, sub.Rules)
		// Runs made, not scored: the proof allows some runs to go unreviewed.
		if len(byCase[name]) >= proofRuns {
			full++
		}
	}
	row("**all** (spread: median)", rep.runs, rep.Model, rep.Rules)

	verdict := func(ok bool) string {
		if ok {
			return "PASS"
		}
		return "FAIL"
	}
	b.WriteString("\n## Conditions for `rules` to become the default\n\n")
	fmt.Fprintf(&b, "1. %s: no wrong finding reaches %.2f. By rules: %d do (by the model's score: %d).\n",
		verdict(rep.NoWrongAtBar()), proofBar, rep.Rules.WrongAtBar, rep.Model.WrongAtBar)
	fmt.Fprintf(&b, "2. %s: as many right findings reach %.2f. Model: %d, rules: %d.\n",
		verdict(rep.AsManyRight()), proofBar, rep.Model.RightAtBar, rep.Rules.RightAtBar)
	fmt.Fprintf(&b, "3. %s: smaller median spread per incident. Model: %.2f, rules: %.2f.\n",
		verdict(rep.SmallerSpread()), rep.Model.MedianSpread, rep.Rules.MedianSpread)
	if full < proofIncidents {
		fmt.Fprintf(&b, "\n**Not the proof yet:** %d incidents have %d runs; it needs %d incidents with %d.\n",
			full, proofRuns, proofIncidents, proofRuns)
	}

	b.WriteString("\n## Facts behind the rules' score\n\n")
	for _, name := range names {
		var lines []string
		count := map[string]int{}
		for _, r := range byCase[name] {
			line := r.Note
			if r.Scored {
				label := "wrong"
				if r.Right {
					label = "right"
				}
				line = fmt.Sprintf("%s, %.2f / %.2f: %s", label, r.Model, r.Rules, cmp.Or(r.Facts, "no cause scored"))
				if r.Recalled {
					line = fmt.Sprintf("%s, %.2f / %.2f: recalled from the catalog", label, r.Model, r.Rules)
				}
				if len(r.Missing) > 0 {
					line += " — not accepted: " + strings.Join(r.Missing, ", ")
				}
			}
			if r.NoFindings != "" {
				line = "no findings submitted (" + r.NoFindings + ")"
			}
			if count[line] == 0 {
				lines = append(lines, line)
			}
			count[line]++
		}
		fmt.Fprintf(&b, "- %s\n", name)
		for _, line := range lines {
			fmt.Fprintf(&b, "  - %d× %s\n", count[line], line)
		}
	}
	rep.writeAnswers(&b)
	return b.String()
}

// ConfidenceRuns replays every case n times, each finding reviewed, and scores it both
// ways. It stops early on a cancelled context.
func (r *Runner) ConfidenceRuns(ctx context.Context, cases []Case, n int, draftBar float64) []ConfidenceRun {
	return r.ConfidenceCampaign(ctx, cases, n, draftBar).runs
}

// ConfidenceCampaign is ConfidenceRuns as a report, with the runs a stopped campaign
// is missing and, when r.Answers is set, how the model answered.
func (r *Runner) ConfidenceCampaign(ctx context.Context, cases []Case, n int, draftBar float64) ConfidenceReport {
	reviewing := *r
	reviewing.Review, reviewing.Rules = true, false
	var out []ConfidenceRun
	var answers []AnswerCount
	ends := map[string]int64{}
	for i, c := range cases {
		results := make([]Result, 0, n)
		for range n {
			if ctx.Err() != nil {
				break
			}
			res := reviewing.runOne(ctx, c)
			run := confidenceRun(c, res, draftBar)
			var after map[string]int64
			var counted []AnswerCount
			if r.Answers != nil {
				counted, after = r.Answers.read()
				// A refusal or a spent budget still delivers a result: only the loop's
				// own completion label says that nothing was submitted.
				run.NoFindings = noFindings(ends, after)
				ends = after
			}
			if res.finding == nil && run.NoFindings == "" {
				run.NoFindings = "error"
			}
			// A run the stop cut short is missing, not a failure of the model.
			if ctx.Err() != nil && (run.NoFindings != "" || run.Note == noteNotReviewed) {
				break
			}
			answers = counted
			results = append(results, res)
			out = append(out, run)
		}
		if r.OnCaseDone != nil && len(results) > 0 {
			r.OnCaseDone(i+1, len(cases), aggregateResults(c, results))
		}
	}
	rep := NewConfidenceReport(out, draftBar)
	rep.Answers, rep.Missing = answers, len(cases)*n-len(out)
	return rep
}

func confidenceRun(c Case, res Result, draftBar float64) ConfidenceRun {
	run := ConfidenceRun{Case: c.Name}
	if res.finding == nil {
		run.Note = strings.Join(res.Missing, "; ")
		return run
	}
	inv := *res.finding
	if inv.NotReviewed() {
		run.Note = noteNotReviewed
		return run
	}
	// Right is about what was claimed: the case's confidence floor would judge a finding
	// by one of the two scores under comparison.
	expected := c.Expected
	expected.MinConfidence = 0
	graded := Score(c.Name, inv, expected)
	run.Scored, run.Right, run.Recalled = true, graded.Pass, inv.Recalled
	run.Missing, run.Claim, run.Answer = graded.Missing, reportableClaim(claimText(inv)), reportableClaim(investigationText(inv))
	run.Model, run.Rules = inv.ModelConfidence, inv.ModelConfidence

	// The causes as `rules` mode would order them.
	causes := slices.Clone(inv.RootCauses)
	slices.SortStableFunc(causes, func(a, b providers.Hypothesis) int {
		if a.Unreviewed != b.Unreviewed {
			if a.Unreviewed {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.RuleConfidence, a.RuleConfidence)
	})
	if len(causes) > 0 && !inv.Recalled {
		run.Rules, run.Facts = causes[0].RuleConfidence, causes[0].Facts
	}
	bar := curator.Curator{MinConfidence: draftBar}
	drafts := func(score float64, causes []providers.Hypothesis) bool {
		d := inv
		d.Confidence, d.RootCauses = score, causes
		return !d.Recalled && bar.MeetsBar(d)
	}
	run.ModelDraft, run.RulesDraft = drafts(run.Model, inv.RootCauses), drafts(run.Rules, causes)
	return run
}
