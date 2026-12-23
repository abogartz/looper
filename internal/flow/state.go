package flow

import (
	"fmt"
	"strings"
)

// Step and review outcomes recorded on a flow state.
const (
	OutcomeCompleted        = "completed"
	OutcomeSkipped          = "skipped"
	OutcomeFailed           = "failed"
	OutcomeApproved         = "approved"
	OutcomeChangesRequested = "changes_requested"
	// OutcomeStopped ends the flow without running dependents: triage
	// marked the ticket spec:incomplete (no actionable acceptance
	// criterion), so there is nothing for later steps to work on.
	OutcomeStopped = "stopped"
	// OutcomeNotReproduced ends the flow at the implement step: the worker
	// reproduced first, the bug did not reproduce, and it stopped with a
	// report on the ticket instead of changing code.
	OutcomeNotReproduced = "not_reproduced"
	defaultMaxIterations = 3
)

// State is the durable position of one flow loop. It is stored as JSON in
// the loop's ConfigJSON alongside the flow name.
type State struct {
	Flow          string            `json:"flow"`
	Current       string            `json:"current,omitempty"`
	ChildLoopID   string            `json:"childLoopId,omitempty"`
	Completed     map[string]string `json:"completed"`
	Iterations    map[string]int    `json:"iterations"`
	PendingRepeat string            `json:"pendingRepeat,omitempty"`
	// LastReview is the outcome of the most recent review step (approved or
	// changes_requested). The engine feeds it back as Observation.ReviewOutcome
	// so `when` gates see the latest verdict.
	LastReview string `json:"lastReview,omitempty"`
}

// Observation carries engine-observed facts that gate step entry. The
// scheduler fills it from GitHub state; the state machine stays pure.
type Observation struct {
	// ReviewOutcome is the outcome of the most recent completed review.
	ReviewOutcome string
	// Severity is the ticket severity resolved when the flow started.
	Severity string
}

// severityRanks orders ticket severities for `when.minSeverity` gates:
// low < medium < high < critical.
var severityRanks = map[string]int{
	"low":      1,
	"medium":   2,
	"high":     3,
	"critical": 4,
}

// SeverityRank returns the rank of a severity label ("low".."critical"),
// case-insensitively. The boolean is false for missing or unknown values.
func SeverityRank(severity string) (int, bool) {
	rank, ok := severityRanks[strings.ToLower(strings.TrimSpace(severity))]
	return rank, ok
}

// severityAtLeast reports whether actual ranks at or above minimum. A
// missing or unknown actual severity never satisfies the gate.
func severityAtLeast(actual, minimum string) bool {
	actualRank, ok := SeverityRank(actual)
	if !ok {
		return false
	}
	minimumRank, ok := SeverityRank(minimum)
	if !ok {
		return false
	}
	return actualRank >= minimumRank
}

// InitialState returns the state that starts a flow: nothing completed,
// nothing running.
func InitialState(flowName string) State {
	return State{Flow: flowName, Completed: map[string]string{}, Iterations: map[string]int{}}
}

// Next returns the next step to run. done is true when the flow has no
// remaining eligible steps. The engine calls Next only while no step is
// running (State.Current == "").
func Next(f Flow, st State, obs Observation) (Step, bool, error) {
	if st.Current != "" {
		return Step{}, false, fmt.Errorf("flow %q: step %s is still running", f.Name, st.Current)
	}
	if st.PendingRepeat != "" {
		step, ok := f.StepByID(st.PendingRepeat)
		if !ok {
			return Step{}, false, fmt.Errorf("flow %q: pending repeat %q names unknown step", f.Name, st.PendingRepeat)
		}
		if st.Iterations[step.ID] < maxIterationsFor(step) {
			return step, false, nil
		}
		// Cycle exhausted: drop the pending repeat and fall through.
		st.PendingRepeat = ""
	}
	for _, step := range f.Steps {
		if _, done := st.Completed[step.ID]; done {
			continue
		}
		if !needsSatisfied(f, st, step) {
			continue
		}
		if !whenPasses(step, obs) {
			// A gated step that does not pass is skipped, not deferred:
			// skipping keeps the sequence deterministic and lets later
			// steps' needs resolve.
			continue
		}
		return step, false, nil
	}
	return Step{}, true, nil
}

// Skipped returns the IDs of steps that are complete-or-skipped in state,
// for callers that need the full resolved set (gates with unmet conditions
// are reported as skipped by Resolve).
func Skipped(f Flow, st State, obs Observation) []string {
	var skipped []string
	for _, step := range f.Steps {
		if outcome, done := st.Completed[step.ID]; done {
			if outcome == OutcomeSkipped {
				skipped = append(skipped, step.ID)
			}
			continue
		}
		if !needsSatisfied(f, st, step) {
			continue
		}
		if !whenPasses(step, obs) {
			skipped = append(skipped, step.ID)
		}
	}
	return skipped
}

// StartStep marks a step running, records the child loop that carries the
// work, and counts the iteration.
func StartStep(st State, step Step, childLoopID string) State {
	if st.Completed == nil {
		st.Completed = map[string]string{}
	}
	if st.Iterations == nil {
		st.Iterations = map[string]int{}
	}
	st.Current = step.ID
	st.ChildLoopID = childLoopID
	st.Iterations[step.ID]++
	st.PendingRepeat = ""
	return st
}

// FinishStep records a step's outcome, clears the running child, and arms
// its repeat target. Review verdicts (approved, changes_requested) are also
// remembered as LastReview so `when` gates observe them on later entries.
//
// A step that completes with `repeat: X` re-runs X. A review step that ends
// in changes_requested reverse-arms the step whose Repeat names this review,
// so the fixer runs again: the review step cannot declare `repeat` on a
// later step (declaration order forbids it), so the arm lives on the fix
// step and is read backwards here.
func FinishStep(f Flow, st State, step Step, outcome string) State {
	if st.Completed == nil {
		st.Completed = map[string]string{}
	}
	st.Completed[step.ID] = outcome
	st.Current = ""
	st.ChildLoopID = ""
	if outcome == OutcomeApproved || outcome == OutcomeChangesRequested {
		st.LastReview = outcome
	}
	switch {
	case outcome == OutcomeCompleted && step.Repeat != "":
		st.PendingRepeat = step.Repeat
	case outcome == OutcomeChangesRequested:
		if rearm := reverseRepeatTarget(f, step.ID); rearm != "" {
			st.PendingRepeat = rearm
		}
	}
	return st
}

// FinalOutcome returns the outcome a flow loop settles at when no step
// remains: approved when the flow ended on an approval, changes_requested
// when it ended with changes outstanding (repeats exhausted), completed
// otherwise.
func FinalOutcome(f Flow, st State) string {
	for _, outcome := range st.Completed {
		if outcome == OutcomeStopped {
			return OutcomeStopped
		}
		if outcome == OutcomeNotReproduced {
			return OutcomeNotReproduced
		}
	}
	switch st.LastReview {
	case OutcomeApproved:
		return OutcomeApproved
	case OutcomeChangesRequested:
		return OutcomeChangesRequested
	}
	return OutcomeCompleted
}

// reverseRepeatTarget returns the ID of the step whose Repeat names target,
// or "" when no step repeats target.
func reverseRepeatTarget(f Flow, target string) string {
	for _, step := range f.Steps {
		if step.Repeat == target {
			return step.ID
		}
	}
	return ""
}

func needsSatisfied(f Flow, st State, step Step) bool {
	for _, need := range step.Needs {
		outcome, done := st.Completed[need]
		if !done || outcome == OutcomeFailed || outcome == OutcomeStopped || outcome == OutcomeNotReproduced {
			return false
		}
	}
	return true
}

func whenPasses(step Step, obs Observation) bool {
	if step.When == nil {
		return true
	}
	// Conditions are conjunctive: every declared condition must pass.
	if step.When.ReviewOutcome != "" && obs.ReviewOutcome != step.When.ReviewOutcome {
		return false
	}
	if strings.TrimSpace(step.When.MinSeverity) != "" && !severityAtLeast(obs.Severity, step.When.MinSeverity) {
		return false
	}
	return true
}

func maxIterationsFor(step Step) int {
	if step.MaxIterations > 0 {
		return step.MaxIterations
	}
	return defaultMaxIterations
}

// StepByID finds a step by ID.
func (f Flow) StepByID(id string) (Step, bool) {
	for _, step := range f.Steps {
		if step.ID == id {
			return step, true
		}
	}
	return Step{}, false
}
