// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

// registeredToolNames reads the Name() of every tool type in internal/investigate,
// so a new tool is seen here without anyone having to list it. MCP tools are named
// by their server at run time and cannot be listed.
func registeredToolNames(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../investigate/*.go")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Name" {
				continue
			}
			var lit *ast.BasicLit
			if len(fn.Body.List) == 1 {
				if ret, ok := fn.Body.List[0].(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
					lit, _ = ret.Results[0].(*ast.BasicLit)
				}
			}
			if lit == nil {
				t.Fatalf("%s: a Name() that is not a literal: this test cannot see that tool", path)
			}
			name, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
	}
	return names
}

func TestEveryToolHasASource(t *testing.T) {
	names := registeredToolNames(t)
	if len(names) < 20 {
		t.Fatalf("found only %d tools, the scan is broken: %v", len(names), names)
	}
	found := map[string]bool{}
	for _, n := range names {
		found[n] = true
		group, reason := toolSource[n], noSource[n]
		if (group == "") == (reason == "") {
			t.Errorf("tool %q needs exactly one of: a source group, a reason to have none (group %q, reason %q)", n, group, reason)
		}
	}
	for _, m := range []map[string]string{toolSource, noSource} {
		for n := range m {
			if !found[n] {
				t.Errorf("%q is listed but no tool has that name", n)
			}
		}
	}
}

// seedModel records the opening message of every investigation and concludes at once.
type seedModel struct{ seeds []string }

func (m *seedModel) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	for _, tool := range req.Tools {
		if tool.Name == "submit_findings" {
			m.seeds = append(m.seeds, req.Messages[0].Content)
			break
		}
	}
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "f", Name: "submit_findings",
		Args: `{"confidence":0.5,"root_causes":[{"summary":"x"}]}`}}}, nil
}

// seedTitle is the incident title inside a seed prompt.
func seedTitle(t *testing.T, seed string) string {
	t.Helper()
	_, rest, ok := strings.Cut(seed, "Incident: ")
	title, _, ok2 := strings.Cut(rest, " (source=")
	if !ok || !ok2 {
		t.Fatalf("no incident title in the seed prompt: %q", seed)
	}
	return title
}

// givenAway returns the accepted keywords the title holds and the alert does not.
func givenAway(title, alert string, keywords []string) []string {
	title, alert = strings.ToLower(title), strings.ToLower(alert)
	var out []string
	for _, kw := range keywords {
		for _, alt := range strings.Split(strings.ToLower(kw), "|") {
			if strings.Contains(title, alt) && !strings.Contains(alert, alt) {
				out = append(out, alt)
			}
		}
	}
	return out
}

func TestCaseNameIsNotGivenAway(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, dir := range []string{"../../examples/eval", "../../examples/scenarios"} {
		cases, err := Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			replay, compare := &seedModel{}, &seedModel{}
			(&Runner{Model: replay, Log: quiet}).runOne(context.Background(), c)
			(&ComparisonRunner{Model: compare, Log: quiet}).RunCases(context.Background(), []Case{c}, 1)
			if c.AlertTitle == "" || c.AlertTitle == c.Name {
				t.Errorf("%s: needs an alert_title that is not its name", c.Name)
			}
			for arm, m := range map[string]*seedModel{"replay": replay, "compare": compare} {
				// A case answered by recall never seeds the model.
				for _, seed := range m.seeds {
					title := seedTitle(t, seed)
					kws := append(append([]string{}, c.Expected.MustContain...), c.Expected.RootCauseEntities...)
					if got := givenAway(title, c.Prompt, kws); len(got) > 0 || title == c.Name {
						t.Errorf("%s (%s): title %q gives away %v", c.Name, arm, title, got)
					}
				}
			}
		}
	}

	for _, dir := range []string{"../../eval/scenarios", "../../eval/scenarios-k3d"} {
		scns, err := LoadScenarios(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scns {
			m := &seedModel{}
			(&LiveRunner{Model: m, Log: quiet}).runOnce(context.Background(), s)
			title := seedTitle(t, m.seeds[0])
			if s.Trigger.AlertTitle == "" || title != s.Trigger.AlertTitle || strings.Contains(title, s.ID) {
				t.Errorf("%s: title %q must be the scenario's own alert_title", s.ID, title)
			}
		}
	}
}

// A scenario written without an alert title must not fall back to its id, and the
// recorded replay of it must carry the same title.
func TestUntitledScenarioIsSeededWithItsSymptom(t *testing.T) {
	scn := Scenario{ID: "hpa-ceiling", Trigger: Trigger{Symptom: "latency is climbing"}}
	m := &seedModel{}
	(&LiveRunner{Model: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).runOnce(context.Background(), scn)
	if got := seedTitle(t, m.seeds[0]); got != "latency is climbing" {
		t.Fatalf("title = %q, want the symptom", got)
	}
	if got := RecordedCase(scn, nil).DisplayName(); got != "latency is climbing" {
		t.Fatalf("recorded case title = %q, want the symptom", got)
	}
}

// flakyJudge grades in turn: a nil entry is an outage.
type flakyJudge struct {
	verdicts []*Verdict
	calls    int
}

func (j *flakyJudge) Grade(context.Context, Scenario, providers.Investigation, ...string) (Verdict, error) {
	v := j.verdicts[j.calls%len(j.verdicts)]
	j.calls++
	if v == nil {
		return Verdict{}, errors.New("judge model: 503")
	}
	return *v, nil
}

func TestJudgeOutage(t *testing.T) {
	good := &Verdict{Scores: map[string]int{"root_cause": 3, "evidence": 3}}

	t.Run("live: one run of four is ungraded", func(t *testing.T) {
		lr := liveTestRunner(&recordingSteps{}, &flakyJudge{verdicts: []*Verdict{good, nil, good, good}})
		lr.N = 4
		res := lr.RunScenario(context.Background(), passScenario())
		if res.DimMedian["root_cause"] != 3 || res.DimVariance["root_cause"] != 0 {
			t.Fatalf("the ungraded run moved the averages: %+v %+v", res.DimMedian, res.DimVariance)
		}
		if !res.Pass || res.Ungraded || res.UngradedRuns != 1 {
			t.Fatalf("3 graded runs of 4 are a verdict: %+v", res)
		}
		rep := NewLiveReport("now", 4, []LiveResult{res})
		if rep.UngradedRuns != 1 || !strings.Contains(rep.Markdown(), "1 run(s) ungraded") {
			t.Fatalf("report does not count the ungraded run: %d\n%s", rep.UngradedRuns, rep.Markdown())
		}
	})

	t.Run("live: no grade is not a bad grade", func(t *testing.T) {
		judge := &flakyJudge{verdicts: []*Verdict{nil}}
		res := liveTestRunner(&recordingSteps{}, judge).RunScenario(context.Background(), passScenario())
		if res.Pass || !res.Ungraded {
			t.Fatalf("want ungraded and not passed: %+v", res)
		}
		rep := NewLiveReport("now", 3, []LiveResult{res})
		md := rep.Markdown()
		if rep.Ungraded != 1 || !strings.Contains(md, "UNGRADED") || !strings.Contains(md, "Passed 0/0") {
			t.Fatalf("want the scenario counted apart:\n%s", md)
		}
		if got := rep.RegressionsVS(LiveReport{Results: []LiveResult{{Scenario: res.Scenario, Pass: true}}}); len(got) != 0 {
			t.Fatalf("a judge outage is not a regression: %v", got)
		}
	})

	t.Run("live: one graded run of three is not a pass", func(t *testing.T) {
		judge := &flakyJudge{verdicts: []*Verdict{good, nil, nil}}
		res := liveTestRunner(&recordingSteps{}, judge).RunScenario(context.Background(), passScenario())
		if res.Pass || !res.Ungraded {
			t.Fatalf("want ungraded: %+v", res)
		}
	})

	t.Run("live: a confident-wrong grade still fails", func(t *testing.T) {
		wrong := &Verdict{Scores: map[string]int{"root_cause": 0}, ConfidentWrong: true}
		judge := &flakyJudge{verdicts: []*Verdict{wrong, nil, nil}}
		res := liveTestRunner(&recordingSteps{}, judge).RunScenario(context.Background(), passScenario())
		if res.Pass || res.Ungraded {
			t.Fatalf("want a failure, not an ungraded scenario: %+v", res)
		}
	})

	t.Run("compare", func(t *testing.T) {
		judge := &flakyJudge{verdicts: []*Verdict{good, nil}}
		cr := &ComparisonRunner{Model: &seedModel{}, Judge: judge, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		cases := []Case{{Name: "c", AlertTitle: "A", Prompt: "p", GroundTruth: &GroundTruth{RootCause: "r"}}}
		mc := AggregateModel(ModelEntry{Name: "m"}, cr.RunCases(context.Background(), cases, 2), providers.Usage{})
		if mc.GradedRuns != 1 || mc.UngradedRuns != 1 || mc.RubricMedian["root_cause"] != 3 {
			t.Fatalf("graded=%d ungraded=%d rubric=%v", mc.GradedRuns, mc.UngradedRuns, mc.RubricMedian)
		}
		md := NewComparisonReport("now", 2, "j", []ModelComparison{mc}).Markdown()
		if !strings.Contains(md, "1 run(s) ungraded") {
			t.Fatalf("report does not count the ungraded run:\n%s", md)
		}
	})
}

// cancellingModel stops the campaign in the middle of a case.
type cancellingModel struct {
	twoStepModel
	cancel context.CancelFunc
}

func (m *cancellingModel) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	m.cancel()
	return m.twoStepModel.Complete(ctx, req)
}

// ctxSteps records what each step's context looked like when the step ran.
type ctxSteps struct {
	fail     string // step that fails
	hang     string // step that waits for its context to end
	ran      []string
	dead     map[string]bool
	deadline map[string]bool
}

func (s *ctxSteps) Run(ctx context.Context, step string) error {
	s.ran = append(s.ran, step)
	s.dead[step] = ctx.Err() != nil
	_, s.deadline[step] = ctx.Deadline()
	if step == s.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	if step == s.fail {
		return errors.New("boom")
	}
	return nil
}

func TestLiveCleanupAlwaysRuns(t *testing.T) {
	for name, fail := range map[string]string{"cancelled during a run": "", "cancelled during setup": "setup"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			steps := &ctxSteps{fail: fail, hang: "revert-1", dead: map[string]bool{}, deadline: map[string]bool{}}
			if fail != "" {
				cancel()
			}
			lr := &LiveRunner{
				Model:          &cancellingModel{cancel: cancel},
				BaseTools:      []investigate.Tool{fakeTool{name: "what_changed", out: "diff"}},
				Steps:          steps,
				Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
				CleanupTimeout: 20 * time.Millisecond,
			}
			lr.RunScenario(ctx, Scenario{ID: "s", Invasive: true, Setup: []string{"setup"},
				Teardown: []string{"revert-1", "revert-2"}})

			for _, step := range []string{"revert-1", "revert-2"} {
				if _, ran := steps.dead[step]; !ran {
					t.Fatalf("%s did not run: %v", step, steps.ran)
				}
				// revert-1 hangs until its limit; revert-2 must still get its own.
				if steps.dead[step] || !steps.deadline[step] {
					t.Fatalf("%s: dead context %v, time limit %v", step, steps.dead[step], steps.deadline[step])
				}
			}
		})
	}
}
