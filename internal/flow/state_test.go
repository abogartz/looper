package flow

import "testing"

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
