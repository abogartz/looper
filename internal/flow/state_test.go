package flow

import (
	"os"
	"strings"
	"testing"
)

// pingPongFlow is the happy path: spec -> implement -> review -> fix, with
// the fixer repeating review after every round.
func pingPongFlow() Flow {
	return Flow{
		Name:    "pingpong",
		Trigger: Trigger{Label: "autofix"},
		Steps: []Step{
			{ID: "spec", Role: "planner", Prompt: "spec.md"},
			{ID: "implement", Role: "worker", Prompt: "impl.md", Needs: []string{"spec"}},
			{ID: "review", Role: "reviewer", Prompt: "review.md", Needs: []string{"implement"}},
			{ID: "fix", Role: "fixer", Prompt: "fix.md", Needs: []string{"review"}, Repeat: "review"},
		},
	}
}

// runFlow drives the state machine the way the scheduler lane does: while no
// step is running, ask Next for the next step, start it, then finish it with
// the outcome outcomeFor reports for that step's run number. It fails the
// test when the flow does not settle within 100 steps.
func runFlow(t *testing.T, f Flow, outcomeFor func(stepID string, run int) string) (State, bool) {
	t.Helper()
	st := InitialState(f.Name)
	runs := map[string]int{}
	for i := 0; i < 100; i++ {
		if st.Current == "" {
			step, done, err := Next(f, st, Observation{ReviewOutcome: st.LastReview})
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if done {
				return st, true
			}
			st = StartStep(st, step, "loop-"+step.ID)
		}
		step, ok := f.StepByID(st.Current)
		if !ok {
			t.Fatalf("current step %q is unknown", st.Current)
		}
		runs[step.ID]++
		st = FinishStep(f, st, step, outcomeFor(step.ID, runs[step.ID]))
	}
	t.Fatal("flow did not settle within 100 steps")
	return State{}, false
}

func TestPingPongConvergesToApproved(t *testing.T) {
	f := pingPongFlow()
	st, done := runFlow(t, f, func(id string, run int) string {
		if id == "review" {
			if run == 1 {
				return OutcomeChangesRequested
			}
			return OutcomeApproved
		}
		return OutcomeCompleted
	})
	if !done {
		t.Fatal("expected the flow to settle")
	}
	if st.Iterations["fix"] != 1 {
		t.Errorf("fixer ran %d times, want 1", st.Iterations["fix"])
	}
	if st.Iterations["review"] != 2 {
		t.Errorf("reviewer ran %d times, want 2", st.Iterations["review"])
	}
	if got := FinalOutcome(f, st); got != OutcomeApproved {
		t.Errorf("final outcome = %q, want %q", got, OutcomeApproved)
	}
}

func TestRepeatExhaustionSettlesChangesRequested(t *testing.T) {
	f := pingPongFlow()
	f.Steps[3].MaxIterations = 1 // cap the fixer at one round

	st, done := runFlow(t, f, func(id string, run int) string {
		if id == "review" {
			return OutcomeChangesRequested
		}
		return OutcomeCompleted
	})
	if !done {
		t.Fatal("expected the flow to settle")
	}
	if st.Iterations["fix"] != 1 {
		t.Errorf("fixer ran %d times, want 1", st.Iterations["fix"])
	}
	if st.Iterations["review"] != 2 {
		t.Errorf("reviewer ran %d times, want 2", st.Iterations["review"])
	}
	if got := FinalOutcome(f, st); got != OutcomeChangesRequested {
		t.Errorf("final outcome = %q, want %q", got, OutcomeChangesRequested)
	}
}

func TestGatedStepSkippedNotRun(t *testing.T) {
	f := Flow{
		Name:    "gated",
		Trigger: Trigger{Label: "autofix"},
		Steps: []Step{
			{ID: "review", Role: "reviewer", Prompt: "review.md"},
			{ID: "ship", Role: "worker", Prompt: "ship.md", Needs: []string{"review"}, When: &When{ReviewOutcome: OutcomeChangesRequested}},
		},
	}

	st, done := runFlow(t, f, func(id string, run int) string { return OutcomeApproved })
	if !done {
		t.Fatal("expected the flow to settle")
	}
	if _, ran := st.Completed["ship"]; ran {
		t.Error("ship ran despite its gate not passing")
	}
	if got := FinalOutcome(f, st); got != OutcomeApproved {
		t.Errorf("final outcome = %q, want %q", got, OutcomeApproved)
	}

	// When the gate passes, the step runs.
	st, done = runFlow(t, f, func(id string, run int) string {
		if id == "review" {
			return OutcomeChangesRequested
		}
		return OutcomeCompleted
	})
	if !done {
		t.Fatal("expected the flow to settle")
	}
	if st.Completed["ship"] != OutcomeCompleted {
		t.Errorf("ship outcome = %q, want %q", st.Completed["ship"], OutcomeCompleted)
	}
}

func TestFailedStepBlocksDependents(t *testing.T) {
	f := pingPongFlow()
	st, done := runFlow(t, f, func(id string, run int) string {
		if id == "spec" {
			return OutcomeFailed
		}
		return OutcomeCompleted
	})
	if !done {
		t.Fatal("expected the flow to settle")
	}
	for _, id := range []string{"implement", "review", "fix"} {
		if _, ran := st.Completed[id]; ran {
			t.Errorf("step %q ran after spec failed", id)
		}
	}
	if got := FinalOutcome(f, st); got != OutcomeCompleted {
		t.Errorf("final outcome = %q, want %q", got, OutcomeCompleted)
	}
}

// runFlowSeverity drives the state machine the way the scheduler lane does,
// including recording gated steps as skipped before asking for the next
// step, with a fixed ticket severity in every observation.
func runFlowSeverity(t *testing.T, f Flow, severity string) State {
	t.Helper()
	st := InitialState(f.Name)
	for i := 0; i < 100; i++ {
		obs := Observation{ReviewOutcome: st.LastReview, Severity: severity}
		if st.Current == "" {
			for _, id := range Skipped(f, st, obs) {
				if _, done := st.Completed[id]; !done {
					step, _ := f.StepByID(id)
					st = FinishStep(f, st, step, OutcomeSkipped)
				}
			}
			step, done, err := Next(f, st, obs)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if done {
				return st
			}
			st = StartStep(st, step, "loop-"+step.ID)
		}
		step, ok := f.StepByID(st.Current)
		if !ok {
			t.Fatalf("current step %q is unknown", st.Current)
		}
		st = FinishStep(f, st, step, OutcomeCompleted)
	}
	t.Fatal("flow did not settle within 100 steps")
	return State{}
}

// runFlowSeverityOutcomes is runFlowSeverity with per-step outcomes, for
// flows where a step ends stopped/not-reproduced instead of completed.
func runFlowSeverityOutcomes(t *testing.T, f Flow, severity string, outcomeFor func(stepID string, run int) string) State {
	t.Helper()
	st := InitialState(f.Name)
	runs := map[string]int{}
	for i := 0; i < 100; i++ {
		obs := Observation{ReviewOutcome: st.LastReview, Severity: severity}
		if st.Current == "" {
			for _, id := range Skipped(f, st, obs) {
				if _, done := st.Completed[id]; !done {
					step, _ := f.StepByID(id)
					st = FinishStep(f, st, step, OutcomeSkipped)
				}
			}
			step, done, err := Next(f, st, obs)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if done {
				return st
			}
			st = StartStep(st, step, "loop-"+step.ID)
		}
		step, ok := f.StepByID(st.Current)
		if !ok {
			t.Fatalf("current step %q is unknown", st.Current)
		}
		runs[step.ID]++
		st = FinishStep(f, st, step, outcomeFor(step.ID, runs[step.ID]))
	}
	t.Fatal("flow did not settle within 100 steps")
	return State{}
}

func TestNotReproducedStopsFlow(t *testing.T) {
	f := Flow{
		Name:    "repro-gated",
		Trigger: Trigger{Label: "looper:ready"},
		Steps: []Step{
			{ID: "triage", Role: "planner", Prompt: "triage.md"},
			{ID: "architect", Role: "planner", Prompt: "arch.md", Needs: []string{"triage"}, When: &When{MinSeverity: "medium"}},
			{ID: "implement", Role: "worker", Prompt: "impl.md", Needs: []string{"triage", "architect"}},
			{ID: "review", Role: "reviewer", Prompt: "review.md", Needs: []string{"implement"}},
			{ID: "fix", Role: "fixer", Prompt: "fix.md", Needs: []string{"review"}, When: &When{ReviewOutcome: OutcomeChangesRequested}, Repeat: "review"},
		},
	}
	st := runFlowSeverityOutcomes(t, f, "critical", func(id string, run int) string {
		if id == "implement" {
			return OutcomeNotReproduced
		}
		return OutcomeCompleted
	})
	if got := st.Completed["implement"]; got != OutcomeNotReproduced {
		t.Errorf("implement outcome = %q, want %q", got, OutcomeNotReproduced)
	}
	if st.Iterations["review"] != 0 || st.Iterations["fix"] != 0 {
		t.Errorf("review/fix iterations = %d/%d, want 0/0 after not-reproduced stop", st.Iterations["review"], st.Iterations["fix"])
	}
	if got := FinalOutcome(f, st); got != OutcomeNotReproduced {
		t.Errorf("final outcome = %q, want %q", got, OutcomeNotReproduced)
	}
}

func severityGatedFlow() Flow {
	return Flow{
		Name:    "severity-gated",
		Trigger: Trigger{Label: "looper:ready"},
		Steps: []Step{
			{ID: "spec", Role: "planner", Prompt: "spec.md"},
			{ID: "architect", Role: "planner", Prompt: "arch.md", Needs: []string{"spec"}, When: &When{MinSeverity: "medium"}},
			{ID: "implement", Role: "worker", Prompt: "impl.md", Needs: []string{"spec", "architect"}},
		},
	}
}

func TestMinSeverityGate(t *testing.T) {
	cases := []struct {
		name        string
		severity    string
		wantArch    string
		wantArchRun int
	}{
		{name: "low skips architect", severity: "low", wantArch: OutcomeSkipped, wantArchRun: 0},
		{name: "medium runs architect", severity: "medium", wantArch: OutcomeCompleted, wantArchRun: 1},
		{name: "critical runs architect", severity: "critical", wantArch: OutcomeCompleted, wantArchRun: 1},
		{name: "missing severity skips architect", severity: "", wantArch: OutcomeSkipped, wantArchRun: 0},
		{name: "unknown severity skips architect", severity: "urgent", wantArch: OutcomeSkipped, wantArchRun: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := runFlowSeverity(t, severityGatedFlow(), tc.severity)
			if got := st.Completed["architect"]; got != tc.wantArch {
				t.Errorf("architect outcome = %q, want %q", got, tc.wantArch)
			}
			if got := st.Iterations["architect"]; got != tc.wantArchRun {
				t.Errorf("architect iterations = %d, want %d", got, tc.wantArchRun)
			}
			if got := st.Completed["implement"]; got != OutcomeCompleted {
				t.Errorf("implement outcome = %q, want %q (skipped architect must not block it)", got, OutcomeCompleted)
			}
		})
	}
}

// TestParseRepoPrAutofixFlow pins the shipped flows/pr-autofix.yaml: it must
// parse cleanly (KnownFields), trigger on looper:ready, gate the architect
// step on severity >= medium, and cap the review/fix ping-pong on the review
// step (the repeat target), not on the fixer step.
func TestParseRepoPrAutofixFlow(t *testing.T) {
	data, err := os.ReadFile("../../flows/pr-autofix.yaml")
	if err != nil {
		t.Fatalf("read repo flow: %v", err)
	}
	doc, err := Parse(data, "../../flows", func(promptPath string) error {
		if _, statErr := os.Stat("../../flows/" + promptPath); statErr != nil {
			return statErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Parse(repo flows/pr-autofix.yaml): %v", err)
	}
	if doc.Trigger.Label != "looper:ready" {
		t.Errorf("trigger label = %q, want looper:ready", doc.Trigger.Label)
	}
	wantIDs := []string{"triage", "architect", "implement", "review", "fix"}
	if len(doc.Steps) != len(wantIDs) {
		t.Fatalf("steps = %d, want %d (%v)", len(doc.Steps), len(wantIDs), wantIDs)
	}
	for i, want := range wantIDs {
		if doc.Steps[i].ID != want {
			t.Errorf("step %d id = %q, want %q", i, doc.Steps[i].ID, want)
		}
	}
	if doc.Steps[0].Role != "triager" || doc.Steps[0].ExecutionRole() != "planner" || doc.Steps[0].Artifact != "ticket" || doc.Steps[0].Model != "evo/swift" {
		t.Errorf("triage step = %#v, want seat triager on planner runner, artifact ticket, evo/swift", doc.Steps[0])
	}
	architect := doc.Steps[1]
	if architect.When == nil || architect.When.MinSeverity != "medium" {
		t.Errorf("architect when = %#v, want minSeverity medium", architect.When)
	}
	if architect.Role != "architect" || architect.ExecutionRole() != "planner" || architect.Artifact != "ticket" || architect.Model != "evo/nemochonk#low" {
		t.Errorf("architect step = %#v, want seat architect on planner runner, artifact ticket, base model evo/nemochonk#low", architect)
	}
	if got := architect.EffectiveModel("medium"); got != "evo/nemochonk#low" {
		t.Errorf("architect effective model (medium) = %q, want evo/nemochonk#low", got)
	}
	if got := architect.EffectiveModel("low"); got != "evo/nemochonk#low" {
		t.Errorf("architect effective model (low) = %q, want evo/nemochonk#low", got)
	}
	if got := architect.EffectiveModel(""); got != "evo/nemochonk#low" {
		t.Errorf("architect effective model (missing severity) = %q, want default evo/nemochonk#low", got)
	}
	if doc.Steps[2].Role != "fixer" || doc.Steps[2].ExecutionRole() != "worker" || doc.Steps[2].Model != "evo/swift" {
		t.Errorf("implement step = %#v, want seat fixer on worker runner, evo/swift", doc.Steps[2])
	}
	if doc.Steps[4].Role != "fixer" || doc.Steps[4].ExecutionRole() != "fixer" {
		t.Errorf("fix step = %#v, want seat fixer on fixer runner (default, no runner pin)", doc.Steps[4])
	}
	if got := doc.Steps[3].EffectiveModel("critical"); got != "evo/nemochonk#low" {
		t.Errorf("review effective model (critical) = %q, want evo/nemochonk#low", got)
	}
	if got := doc.Steps[3].EffectiveModel("low"); got != "evo/swift" {
		t.Errorf("review effective model (low) = %q, want evo/swift", got)
	}
	if doc.Steps[4].Model != "evo/swift" {
		t.Errorf("fix model = %q, want evo/swift", doc.Steps[4].Model)
	}
	if doc.Steps[3].MaxIterations != 3 {
		t.Errorf("review maxIterations = %d, want 3 (cap belongs on the repeat target)", doc.Steps[3].MaxIterations)
	}
	if doc.Steps[4].MaxIterations != 0 {
		t.Errorf("fix maxIterations = %d, want 0 (cap on fixer step is inert)", doc.Steps[4].MaxIterations)
	}
	if doc.Steps[4].Repeat != "review" {
		t.Errorf("fix repeat = %q, want review", doc.Steps[4].Repeat)
	}

	// The shipped prompts are the looper-native templates in flows/prompts
	// (single source; prototype copies were deleted). Pin the contract bits
	// ported from pr-autofix so they cannot silently drift away again.
	wantPromptText := map[string][]string{
		"prompts/triage.md":    {"spec:incomplete", "only" /* placeholder replaced below */},
		"prompts/architect.md": {"Footguns", "architect bot"},
		"prompts/reviewer.md":  {"Delta rounds"},
		"prompts/fixer.md":     {"refuse with a good reason"},
	}
	wantPromptText["prompts/triage.md"] = []string{"spec:incomplete", "never remove or change a user-set severity"}
	for _, step := range doc.Steps {
		content, err := os.ReadFile("../../flows/" + step.Prompt)
		if err != nil {
			t.Fatalf("read prompt %q: %v", step.Prompt, err)
		}
		for _, want := range wantPromptText[step.Prompt] {
			if !strings.Contains(string(content), want) {
				t.Errorf("prompt %q missing %q (expected template contract):\n%s", step.Prompt, want, content)
			}
		}
	}

	// Response-shape templates live alongside the step prompts as the
	// single source (byte-identical copies of upstream pr-autofix
	// templates/responses at cleanup time).
	for _, name := range []string{"ticket.md", "architect-note.md", "fixer-body.md", "review.md"} {
		content, err := os.ReadFile("../../flows/prompts/responses/" + name)
		if err != nil {
			t.Fatalf("read response template %q: %v", name, err)
		}
		if len(strings.TrimSpace(string(content))) == 0 {
			t.Errorf("response template %q is empty", name)
		}
	}
}

// TestParseRepoTrustedReviewFlow pins the trusted-contributor review flow
// shape. The live flows/trusted-review.yaml is machine-local (gitignored:
// it carries operator repo names and trusted authors), so the test parses
// the committed testdata placeholder instead.
func TestParseRepoTrustedReviewFlow(t *testing.T) {
	data, err := os.ReadFile("testdata/trusted-review.yaml")
	if err != nil {
		t.Fatalf("read trusted review flow: %v", err)
	}
	doc, err := Parse(data, "../../flows", func(promptPath string) error {
		if _, statErr := os.Stat("../../flows/" + promptPath); statErr != nil {
			return statErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Parse(testdata/trusted-review.yaml): %v", err)
	}
	if len(doc.Trigger.PRAuthor) != 1 || doc.Trigger.PRAuthor[0] != "your-trusted-user" {
		t.Errorf("trigger.prAuthor = %v, want [your-trusted-user] (the operator's own account routes to my-pr-review.yaml)", doc.Trigger.PRAuthor)
	}
	if doc.Trigger.Repo != "your-org/your-repo" {
		t.Errorf("trigger.repo = %q, want your-org/your-repo (repo scope parses when set)", doc.Trigger.Repo)
	}
	if doc.Trigger.Label != "" {
		t.Errorf("trigger.label = %q, want empty (author-triggered, not label-triggered)", doc.Trigger.Label)
	}
	if len(doc.Steps) != 1 {
		t.Fatalf("steps = %d, want 1 review-only step", len(doc.Steps))
	}
	step := doc.Steps[0]
	if step.ID != "review" || step.Role != "reviewer" || step.ExecutionRole() != "reviewer" || step.Model != "evo/swift" {
		t.Errorf("review step = %#v, want reviewer on base model evo/swift", step)
	}
	if got := step.EffectiveModel(""); got != "evo/swift" {
		t.Errorf("trusted review effective model (missing severity) = %q, want default evo/swift", got)
	}
	if got := step.EffectiveModel("high"); got != "evo/nemochonk#low" {
		t.Errorf("trusted review effective model (high) = %q, want evo/nemochonk#low", got)
	}
}

// TestParseRepoMyPRReviewFlow pins the own-PR review flow shape: author
// trigger with repo scope, reviewer plus fixer rounds (fix repeats review,
// capped on the review step). The live flows/my-pr-review.yaml is
// machine-local (gitignored), so the test parses the committed testdata
// placeholder instead.
func TestParseRepoMyPRReviewFlow(t *testing.T) {
	data, err := os.ReadFile("testdata/my-pr-review.yaml")
	if err != nil {
		t.Fatalf("read my-pr review flow: %v", err)
	}
	doc, err := Parse(data, "../../flows", func(promptPath string) error {
		if _, statErr := os.Stat("../../flows/" + promptPath); statErr != nil {
			return statErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Parse(testdata/my-pr-review.yaml): %v", err)
	}
	if len(doc.Trigger.PRAuthor) != 1 || doc.Trigger.PRAuthor[0] != "your-login" {
		t.Errorf("trigger.prAuthor = %v, want [your-login]", doc.Trigger.PRAuthor)
	}
	if doc.Trigger.Repo != "your-org/your-repo" {
		t.Errorf("trigger.repo = %q, want your-org/your-repo", doc.Trigger.Repo)
	}
	if len(doc.Steps) != 2 {
		t.Fatalf("steps = %d, want review+fix", len(doc.Steps))
	}
	review, fix := doc.Steps[0], doc.Steps[1]
	if review.ID != "review" || review.Role != "reviewer" || review.Model != "evo/nemochonk#low" || review.MaxIterations != 3 {
		t.Errorf("review step = %#v, want reviewer base model evo/nemochonk#low maxIterations 3 (repeat cap lives on the repeat target)", review)
	}
	if got := review.EffectiveModel("medium"); got != "evo/nemochonk#low" {
		t.Errorf("my-pr review effective model (medium) = %q, want evo/nemochonk#low", got)
	}
	if got := review.EffectiveModel(""); got != "evo/swift" {
		t.Errorf("my-pr review effective model (missing severity) = %q, want default evo/swift", got)
	}
	if fix.ID != "fix" || fix.Role != "fixer" || fix.ExecutionRole() != "fixer" || fix.Model != "evo/swift" || fix.Repeat != "review" {
		t.Errorf("fix step = %#v, want fixer seat on fixer runner, evo/swift, repeat review", fix)
	}
	if fix.When == nil || fix.When.ReviewOutcome != OutcomeChangesRequested {
		t.Errorf("fix when = %#v, want reviewOutcome changes_requested", fix.When)
	}
}

// TestEffectiveModel pins severity-based model selection: exact tier hits,
// case-insensitive keys, default for missing/unknown severity, plain model
// fallback when a tier/default entry is absent or blank.
func TestEffectiveModel(t *testing.T) {
	step := Step{Model: "base", ModelBySeverity: map[string]string{
		"low": "L", "medium": "M", "high": "H", "critical": "X", "default": "D",
	}}
	cases := []struct {
		severity string
		want     string
	}{
		{severity: "low", want: "L"},
		{severity: "MEDIUM", want: "M"},
		{severity: "high", want: "H"},
		{severity: "critical", want: "X"},
		{severity: "", want: "D"},
		{severity: "urgent", want: "D"},
	}
	for _, tc := range cases {
		if got := step.EffectiveModel(tc.severity); got != tc.want {
			t.Errorf("EffectiveModel(%q) = %q, want %q", tc.severity, got, tc.want)
		}
	}
	if got := (Step{Model: "base"}).EffectiveModel("high"); got != "base" {
		t.Errorf("EffectiveModel without map = %q, want base", got)
	}
	blankTier := Step{Model: "base", ModelBySeverity: map[string]string{"low": " ", "default": "D"}}
	if got := blankTier.EffectiveModel("low"); got != "D" {
		t.Errorf("EffectiveModel with blank tier = %q, want default D", got)
	}
	noDefault := Step{Model: "base", ModelBySeverity: map[string]string{"low": "L"}}
	if got := noDefault.EffectiveModel("high"); got != "base" {
		t.Errorf("EffectiveModel without default = %q, want base", got)
	}
}
