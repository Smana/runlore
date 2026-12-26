// SPDX-License-Identifier: Apache-2.0

package samecause_test

// Replay of real drafts against the same-cause comparison. testdata/pairs.json
// holds pairs of drafts, labelled "same" or "different" cause.
//
//   - TestPairsFile and TestReplayScoring always run; neither calls a model.
//   - TestReplayLive measures a real model. It is what the dedup_skip_above and
//     dedup_annotate_above values must be derived from:
//
//	RUNLORE_EVAL_MODEL_BASE_URL=https://api.anthropic.com \
//	RUNLORE_EVAL_MODEL=<model> RUNLORE_EVAL_MODEL_API_KEY=<key> \
//	RUNLORE_EVAL_MODEL_PROVIDER=anthropic \
//	go test ./internal/samecause/ -run TestReplayLive -v -count=1 -timeout 40m
//
// PROVIDER is anthropic, gemini or openai (the default, for any compatible
// endpoint). RUNLORE_EVAL_MODEL_EFFORT and _THINKING are optional and should
// match the deployment's model settings.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/app"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/samecause"
)

const (
	labelSame      = "same"
	labelDifferent = "different"

	pairsPath = "testdata/pairs.json"

	replayRepeats     = 3
	replayParallel    = 4
	replayMaxOffered  = 8
	replayTimeout     = 30 * time.Minute
	replayMaxTokens   = 8192
	maxSamePerSubject = 10
	minDifferent      = 25
)

// draft is one side of a pair: a real draft entry, keyed by its PR number.
type draft struct {
	PR            int    `json:"pr"`
	Resource      string `json:"resource"`
	AlertResource string `json:"alert_resource"`
	Cause         string `json:"cause"`
}

type pair struct {
	A          draft  `json:"a"`
	B          draft  `json:"b"`
	Label      string `json:"label"`
	LabelledBy string `json:"labelled_by"`
}

func loadPairs(t *testing.T) ([]pair, []byte) {
	t.Helper()
	raw, err := os.ReadFile(pairsPath)
	if err != nil {
		t.Fatal(err)
	}
	var pairs []pair
	if err := json.Unmarshal(raw, &pairs); err != nil {
		t.Fatalf("%s: %v", pairsPath, err)
	}
	return pairs, raw
}

// instanceMetadataIP is the cloud metadata endpoint: a public constant, not
// somebody's address.
const instanceMetadataIP = "169.254.169.254"

var (
	emailPattern   = regexp.MustCompile(`[\w.+-]+@[\w-]+\.[A-Za-z]{2,}`)
	accountPattern = regexp.MustCompile(`\b\d{12}\b`)
	ipv4Pattern    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// An EC2 node name spells its private address.
	nodePattern = regexp.MustCompile(`\bip-\d{1,3}-\d{1,3}-\d{1,3}-\d{1,3}\b`)
)

func TestPairsFile(t *testing.T) {
	pairs, raw := loadPairs(t)
	seen := map[[2]int]bool{}
	drafts := map[int]draft{}
	same := map[string]int{}
	different := 0
	for i, p := range pairs {
		name := fmt.Sprintf("pair %d (#%d, #%d)", i, p.A.PR, p.B.PR)
		for _, d := range []draft{p.A, p.B} {
			// alert_resource is optional: a draft need not have one.
			if d.PR <= 0 || d.Resource == "" || strings.TrimSpace(d.Cause) == "" {
				t.Errorf("%s: side #%d is incomplete", name, d.PR)
			}
			// The replay keys drafts by PR number, so one PR must read the same everywhere.
			if old, ok := drafts[d.PR]; ok && old != d {
				t.Errorf("%s: #%d differs from its earlier copy", name, d.PR)
			}
			drafts[d.PR] = d
		}
		key := [2]int{min(p.A.PR, p.B.PR), max(p.A.PR, p.B.PR)}
		if key[0] == key[1] || seen[key] {
			t.Errorf("%s: repeated or self pair", name)
		}
		seen[key] = true
		if p.LabelledBy == "" {
			t.Errorf("%s: no labelled_by", name)
		}
		switch p.Label {
		case labelSame:
			same[p.A.Resource]++
			if p.B.Resource != p.A.Resource {
				same[p.B.Resource]++
			}
		case labelDifferent:
			different++
		default:
			t.Errorf("%s: label %q", name, p.Label)
		}
	}
	for resource, n := range same {
		if n > maxSamePerSubject {
			t.Errorf("%s has %d %q pairs, want at most %d", resource, n, labelSame, maxSamePerSubject)
		}
	}
	if different < minDifferent {
		t.Errorf("%d %q pairs, want at least %d", different, labelDifferent, minDifferent)
	}
	for what, found := range map[string][]string{
		"email address": emailPattern.FindAllString(string(raw), -1),
		"account id":    accountPattern.FindAllString(string(raw), -1),
		"node address":  nodePattern.FindAllString(string(raw), -1),
		"IPv4 address": slices.DeleteFunc(ipv4Pattern.FindAllString(string(raw), -1),
			func(ip string) bool { return ip == instanceMetadataIP }),
	} {
		if len(found) > 0 {
			t.Errorf("%s holds %d strings that look like an %s", pairsPath, len(found), what)
		}
	}
}

// answer is one comparison's outcome. An empty id with no error means "none".
type answer struct {
	id         string
	confidence float64
	err        error
}

// direction is one pair asked one way round.
type direction struct{ ab, ba []answer }

// crowd is one finding asked against several records at once.
type crowd struct {
	pr      int
	offered []int
	answers []answer
}

type replay struct {
	pairs  []pair
	alone  []direction // parallel to pairs
	crowds []crowd
}

func recordID(pr int) string { return fmt.Sprintf("pr-%d", pr) }

func labelsOf(pairs []pair) map[[2]int]string {
	out := map[[2]int]string{}
	for _, p := range pairs {
		out[[2]int{p.A.PR, p.B.PR}], out[[2]int{p.B.PR, p.A.PR}] = p.Label, p.Label
	}
	return out
}

// offeredTo picks the records shown with one draft: its labelled partners, then
// others on the same resource. They are returned in PR order, so that the
// position says nothing about the label.
func offeredTo(d draft, pairs []pair) []draft {
	var partners, others []draft
	drafts := map[int]draft{}
	for _, p := range pairs {
		drafts[p.A.PR], drafts[p.B.PR] = p.A, p.B
		switch d.PR {
		case p.A.PR:
			partners = append(partners, p.B)
		case p.B.PR:
			partners = append(partners, p.A)
		}
	}
	byPR := func(a, b draft) int { return cmp.Compare(a.PR, b.PR) }
	for _, o := range drafts {
		if o.PR != d.PR && o.Resource == d.Resource && !slices.Contains(partners, o) {
			others = append(others, o)
		}
	}
	slices.SortFunc(partners, byPR)
	slices.SortFunc(others, byPR)
	out := slices.Concat(partners, others)
	out = out[:min(len(out), replayMaxOffered)]
	slices.SortFunc(out, byPR)
	return out
}

// runReplay asks the comparer every question, at most replayParallel at a time.
func runReplay(ctx context.Context, c samecause.Comparer, pairs []pair, repeats int) replay {
	r := replay{pairs: pairs, alone: make([]direction, len(pairs))}
	var wg sync.WaitGroup
	slots := make(chan struct{}, replayParallel)
	ask := func(d draft, offered []draft, into *answer) {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			cands := make([]samecause.Candidate, len(offered))
			for i, o := range offered {
				cands[i] = samecause.Candidate{ID: recordID(o.PR), Resource: o.Resource, AlertResource: o.AlertResource, Cause: o.Cause}
			}
			m, err := c.Compare(ctx, samecause.Finding{Resource: d.Resource, AlertResource: d.AlertResource, Cause: d.Cause}, cands)
			*into = answer{id: m.ID, confidence: m.Confidence, err: err}
		}()
	}

	var drafts []draft
	seen := map[int]bool{}
	for i, p := range pairs {
		r.alone[i] = direction{ab: make([]answer, repeats), ba: make([]answer, repeats)}
		for n := range repeats {
			ask(p.A, []draft{p.B}, &r.alone[i].ab[n])
			ask(p.B, []draft{p.A}, &r.alone[i].ba[n])
		}
		for _, d := range []draft{p.A, p.B} {
			if !seen[d.PR] {
				seen[d.PR] = true
				drafts = append(drafts, d)
			}
		}
	}
	slices.SortFunc(drafts, func(a, b draft) int { return cmp.Compare(a.PR, b.PR) })
	r.crowds = make([]crowd, len(drafts))
	for i, d := range drafts {
		offered := offeredTo(d, pairs)
		r.crowds[i] = crowd{pr: d.PR, answers: make([]answer, repeats)}
		for _, o := range offered {
			r.crowds[i].offered = append(r.crowds[i].offered, o.PR)
		}
		for n := range repeats {
			ask(d, offered, &r.crowds[i].answers[n])
		}
	}
	wg.Wait()
	return r
}

// tally counts, at one bar, the cases and the single answers that went wrong.
type tally struct{ cases, answers int }

type barScore struct {
	bar                                 float64
	wrongMerges, missed                 tally
	crowdWrong, crowdMissed, unlabelled tally
}

type verdict struct {
	bars             []barScore
	errors           int
	unmeasured       []string // cases with no usable answer at all
	highestDifferent float64
	report           string
}

// merges reports whether a answered "this is id" at or above bar.
func (a answer) merges(id string, bar float64) bool {
	return a.err == nil && a.id == id && a.confidence >= bar
}

// shown prints one answer: the confidence in a match, or "none(confidence)".
func (a answer) shown() string {
	switch {
	case a.err != nil:
		return "err"
	case a.id == "":
		return fmt.Sprintf("none(%.2f)", a.confidence)
	default:
		return fmt.Sprintf("%.2f", a.confidence)
	}
}

func (t *tally) add(answers int) {
	if answers > 0 {
		t.cases++
		t.answers += answers
	}
}

func (t tally) String() string { return fmt.Sprintf("%d(%d)", t.cases, t.answers) }

// score judges every answer against the labels at each bar. An errored answer is
// neither a merge nor a missed repeat: errors are counted apart.
func score(r replay, bars []float64) verdict {
	v := verdict{bars: make([]barScore, len(bars))}
	for i, bar := range bars {
		v.bars[i].bar = bar
	}
	labels := labelsOf(r.pairs)
	errs := map[string]int{}
	total := 0
	// usable counts the answers that can be judged, and records the others.
	usable := func(answers []answer) (n int) {
		for _, a := range answers {
			total++
			if a.err != nil {
				v.errors++
				errs[redact.Secrets(a.err.Error())]++
				continue
			}
			n++
		}
		return n
	}
	var b strings.Builder

	b.WriteString("\nOne record offered (confidence that it is the same cause, both directions):\n")
	for i, p := range r.pairs {
		d := r.alone[i]
		name := fmt.Sprintf("#%d~#%d", p.A.PR, p.B.PR)
		fmt.Fprintf(&b, "  %-11s %-9s", name, p.Label)
		for _, dir := range []struct {
			way     string
			other   int
			answers []answer
		}{{"a>b", p.B.PR, d.ab}, {"b>a", p.A.PR, d.ba}} {
			fmt.Fprintf(&b, " | %s", dir.way)
			for _, a := range dir.answers {
				b.WriteString(" " + a.shown())
				if p.Label == labelDifferent && a.merges(recordID(dir.other), 0) {
					v.highestDifferent = max(v.highestDifferent, a.confidence)
				}
			}
		}
		b.WriteByte('\n')
		if usable(d.ab)+usable(d.ba) == 0 {
			v.unmeasured = append(v.unmeasured, name)
		}
		for j := range v.bars {
			merged, missed := 0, 0
			for _, x := range []struct {
				other   int
				answers []answer
			}{{p.B.PR, d.ab}, {p.A.PR, d.ba}} {
				for _, a := range x.answers {
					switch {
					case a.err != nil:
					case a.merges(recordID(x.other), v.bars[j].bar):
						merged++
					default:
						missed++
					}
				}
			}
			if p.Label == labelDifferent {
				v.bars[j].wrongMerges.add(merged)
			} else {
				v.bars[j].missed.add(missed)
			}
		}
	}

	b.WriteString("\nSeveral records offered (the record each answer chose):\n")
	for _, c := range r.crowds {
		byID := map[string]int{}
		repeatOffered := false
		for _, pr := range c.offered {
			byID[recordID(pr)] = pr
			repeatOffered = repeatOffered || labels[[2]int{c.pr, pr}] == labelSame
		}
		label := func(a answer) string {
			if a.err != nil || a.id == "" {
				return ""
			}
			return cmp.Or(labels[[2]int{c.pr, byID[a.id]}], "unlabelled")
		}
		fmt.Fprintf(&b, "  #%-4d of %d:", c.pr, len(c.offered))
		for _, a := range c.answers {
			l := label(a)
			if l == "" {
				b.WriteString(" " + a.shown())
				continue
			}
			fmt.Fprintf(&b, " #%d=%s(%s)", byID[a.id], a.shown(), l)
			if l == labelDifferent {
				v.highestDifferent = max(v.highestDifferent, a.confidence)
			}
		}
		b.WriteByte('\n')
		if usable(c.answers) == 0 {
			v.unmeasured = append(v.unmeasured, fmt.Sprintf("#%d with %d records", c.pr, len(c.offered)))
		}
		for j := range v.bars {
			wrong, missed, unlabelled := 0, 0, 0
			for _, a := range c.answers {
				if a.err != nil {
					continue
				}
				merged := a.id != "" && a.confidence >= v.bars[j].bar
				l := label(a)
				if merged && l == labelDifferent {
					wrong++
				}
				if merged && l == "unlabelled" {
					unlabelled++
				} else if repeatOffered && (!merged || l != labelSame) {
					missed++
				}
			}
			v.bars[j].crowdWrong.add(wrong)
			v.bars[j].crowdMissed.add(missed)
			v.bars[j].unlabelled.add(unlabelled)
		}
	}

	b.WriteString("\nPer bar, cases(answers). Wrong = a \"different\" record at or above the bar; missed = a repeat not matched at it.\n")
	fmt.Fprintf(&b, "  %-5s | %-10s %-10s | %-10s %-10s %s\n", "bar", "one:wrong", "missed", "many:wrong", "missed", "unlabelled")
	for _, s := range v.bars {
		fmt.Fprintf(&b, "  %-5.2f | %-10s %-10s | %-10s %-10s %s\n",
			s.bar, s.wrongMerges, s.missed, s.crowdWrong, s.crowdMissed, s.unlabelled)
	}
	fmt.Fprintf(&b, "\nErrors: %d of %d answers\n", v.errors, total)
	for _, msg := range slices.Sorted(maps.Keys(errs)) {
		fmt.Fprintf(&b, "  %dx %s\n", errs[msg], msg)
	}
	fmt.Fprintf(&b, "Highest confidence any \"different\" pair reached: %.2f", v.highestDifferent)
	v.report = b.String()
	return v
}

// failures says why this run does not clear the bar.
func (v verdict) failures(bar float64) []string {
	var out []string
	if v.highestDifferent >= bar {
		out = append(out, fmt.Sprintf("WRONG MERGE: a %q pair reached %.2f, at or above dedup_skip_above %.2f",
			labelDifferent, v.highestDifferent, bar))
	}
	if len(v.unmeasured) > 0 {
		out = append(out, fmt.Sprintf("%d cases got no usable answer, so nothing is proven about them (see the errors above): %s",
			len(v.unmeasured), strings.Join(v.unmeasured, ", ")))
	}
	return out
}

// fakeComparer answers from the drafts' causes, so the scoring can be proven
// without a model.
type fakeComparer func(ctx context.Context, f samecause.Finding, cands []samecause.Candidate) (samecause.Match, error)

func (c fakeComparer) Compare(ctx context.Context, f samecause.Finding, cands []samecause.Candidate) (samecause.Match, error) {
	return c(ctx, f, cands)
}

func TestReplayScoring(t *testing.T) {
	d := func(pr int, cause string) draft { return draft{PR: pr, Resource: "ns/app", Cause: cause} }
	// #5 is in no pair with #1 or #2: choosing it for them is unlabelled.
	pairs := []pair{
		{A: d(1, "disk"), B: d(2, "disk"), Label: labelSame},
		{A: d(3, "dns"), B: d(4, "dns"), Label: labelSame},
		{A: d(1, "disk"), B: d(3, "dns"), Label: labelDifferent},
		{A: d(4, "dns"), B: d(5, "quota"), Label: labelDifferent},
	}
	perfect := fakeComparer(func(_ context.Context, f samecause.Finding, cands []samecause.Candidate) (samecause.Match, error) {
		for _, c := range cands {
			if c.Cause == f.Cause {
				return samecause.Match{ID: c.ID, Confidence: 0.95}, nil
			}
		}
		return samecause.Match{Confidence: 0.99}, nil // a confident "none" is not a merge
	})
	alwaysSame := fakeComparer(func(_ context.Context, _ samecause.Finding, cands []samecause.Candidate) (samecause.Match, error) {
		return samecause.Match{ID: cands[0].ID, Confidence: 1}, nil
	})
	broken := fakeComparer(func(context.Context, samecause.Finding, []samecause.Candidate) (samecause.Match, error) {
		return samecause.Match{}, errors.New("endpoint down")
	})
	run := func(c samecause.Comparer) verdict {
		return score(runReplay(context.Background(), c, pairs, 2), []float64{0.9, 0.99})
	}

	t.Run("perfect", func(t *testing.T) {
		v := run(perfect)
		if f := v.failures(0.9); len(f) != 0 {
			t.Fatalf("failures: %v", f)
		}
		at := v.bars[0]
		if at.wrongMerges != (tally{}) || at.missed != (tally{}) || at.crowdWrong != (tally{}) || at.crowdMissed != (tally{}) || v.errors != 0 {
			t.Fatalf("at 0.9: %+v errors=%d", at, v.errors)
		}
		// Above its confidence, both repeats are missed, on every answer.
		if got := v.bars[1].missed; got != (tally{cases: 2, answers: 8}) {
			t.Fatalf("missed at 0.99 = %+v", got)
		}
		if v.highestDifferent != 0 {
			t.Fatalf("highest different = %v", v.highestDifferent)
		}
	})
	t.Run("always same", func(t *testing.T) {
		v := run(alwaysSame)
		at := v.bars[0]
		if at.wrongMerges != (tally{cases: 2, answers: 8}) || at.missed != (tally{}) {
			t.Fatalf("at 0.9: %+v", at)
		}
		// The first record offered to #1..#5 is #2, #1, #1, #1, #1: #3 takes a
		// different one, and #4 and #5 take one that has no label with them.
		if at.crowdWrong != (tally{cases: 1, answers: 2}) || at.unlabelled != (tally{cases: 2, answers: 4}) {
			t.Fatalf("crowd at 0.9: %+v", at)
		}
		// #3 had its repeat (#4) on offer and chose something else.
		if at.crowdMissed != (tally{cases: 1, answers: 2}) {
			t.Fatalf("crowd missed at 0.9: %+v", at.crowdMissed)
		}
		if v.highestDifferent != 1 || len(v.failures(0.9)) == 0 {
			t.Fatalf("highest=%v failures=%v", v.highestDifferent, v.failures(0.9))
		}
		if last := lastLine(v.report); !strings.Contains(last, "1.00") {
			t.Fatalf("last line = %q", last)
		}
	})
	t.Run("always errors", func(t *testing.T) {
		v := run(broken)
		if at := v.bars[0]; at.wrongMerges != (tally{}) || at.missed != (tally{}) || at.crowdMissed != (tally{}) {
			t.Fatalf("errors counted as answers: %+v", at)
		}
		if v.errors != 26 || len(v.unmeasured) != 9 || len(v.failures(0.9)) == 0 {
			t.Fatalf("errors=%d unmeasured=%d failures=%v", v.errors, len(v.unmeasured), v.failures(0.9))
		}
		if !strings.Contains(v.report, "endpoint down") {
			t.Fatalf("report hides the error:\n%s", v.report)
		}
	})
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// TestReplayLive is the measurement run; see the file comment.
func TestReplayLive(t *testing.T) {
	base := os.Getenv("RUNLORE_EVAL_MODEL_BASE_URL")
	model := os.Getenv("RUNLORE_EVAL_MODEL")
	key := os.Getenv("RUNLORE_EVAL_MODEL_API_KEY")
	if base == "" || model == "" || key == "" {
		t.Skip("SKIPPED (loud): the live replay needs RUNLORE_EVAL_MODEL_BASE_URL, RUNLORE_EVAL_MODEL and " +
			"RUNLORE_EVAL_MODEL_API_KEY (optional RUNLORE_EVAL_MODEL_PROVIDER, _EFFORT, _THINKING). " +
			"THIS run is what makes the dedup bars 'measured'.")
	}
	defaults := &config.Config{}
	defaults.Forge.DedupBackend = "model"
	config.ApplyDefaults(defaults)
	skip, annotate := defaults.Forge.DedupSkipAbove, defaults.Forge.DedupAnnotateAbove

	llm := samecause.LLM{Model: app.NewModelClient(os.Getenv("RUNLORE_EVAL_MODEL_PROVIDER"), base, model, key,
		replayMaxTokens, os.Getenv("RUNLORE_EVAL_MODEL_EFFORT"), os.Getenv("RUNLORE_EVAL_MODEL_THINKING"))}
	// An endpoint may echo the request back in its error: the key must not reach the log.
	hideKey := fakeComparer(func(ctx context.Context, f samecause.Finding, cands []samecause.Candidate) (samecause.Match, error) {
		m, err := llm.Compare(ctx, f, cands)
		if err != nil {
			err = errors.New(strings.ReplaceAll(err.Error(), key, "[key]"))
		}
		return m, err
	})

	timeout := replayTimeout
	if deadline, ok := t.Deadline(); ok {
		// Stop early enough to still print the table.
		timeout = min(timeout, time.Until(deadline)-30*time.Second)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	pairs, _ := loadPairs(t)
	v := score(runReplay(ctx, hideKey, pairs, replayRepeats),
		[]float64{annotate, 0.7, 0.8, skip, 0.95, 0.99})
	t.Logf("same-cause replay, model %s, %d pairs\n%s", model, len(pairs), v.report)
	for _, f := range v.failures(skip) {
		t.Error(f)
	}
}
