// Package flow implements the deterministic step-sequence engine for
// looper flows. A flow is a YAML document that declares an ordered set of
// steps; each step binds to one of looper's queue-driven roles (planner,
// worker, reviewer, fixer) and names the prompt file that supplies the
// role's instructions. The engine owns the sequence: steps run in
// declaration order constrained by `needs`, conditions gate entry, and
// `repeat` drives ping-pong cycles. Agents never infer the sequence.
package flow

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Roles is the set of role names a flow step may bind to. These are the
// roles the scheduler dispatches as queue items; coordinator/triage stays
// discovery-driven and is not a flow step.
var Roles = []string{"planner", "worker", "reviewer", "fixer"}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Flow is a parsed flow document.
type Flow struct {
	Name    string  `yaml:"name" json:"name"`
	Trigger Trigger `yaml:"trigger" json:"trigger"`
	Steps   []Step  `yaml:"steps" json:"steps"`
	Dir     string  `yaml:"-" json:"-"` // directory of the source file, for resolving prompt paths
}

// Trigger declares how a flow starts on an issue.
type Trigger struct {
	Label string `yaml:"label" json:"label"`
}

// Step is one deterministic unit of work in a flow.
type Step struct {
	ID   string `yaml:"id" json:"id"`
	Role string `yaml:"role" json:"role"`
	// Needs lists step IDs that must complete (or be skipped) before this
	// step is eligible. Needs may only reference steps declared earlier;
	// declaration order plus needs is the full ordering contract.
	Needs  []string `yaml:"needs,omitempty" json:"needs,omitempty"`
	Prompt string   `yaml:"prompt" json:"prompt"`
	// When gates entry into the step. An empty When always passes.
	When *When `yaml:"when,omitempty" json:"when,omitempty"`
	// Repeat names a step ID to re-run after this step completes. Used for
	// ping-pong cycles (fixer -> reviewer). The repeated step's
	// MaxIterations caps how many times the cycle runs.
	Repeat string `yaml:"repeat,omitempty" json:"repeat,omitempty"`
	// MaxIterations caps how many times this step may run when it is the
	// target of another step's Repeat. Default 3 when unset on a step that
	// is repeated.
	MaxIterations int `yaml:"maxIterations,omitempty" json:"maxIterations,omitempty"`
	// Model pins the agent model for this step's runs. Empty means the
	// role's config-resolved model is used (daemon config agent.<role>.model).
	// A set value overrides the role default for every fresh run of this
	// step; sticky retries still copy the predecessor's snapshot verbatim.
	Model string `yaml:"model,omitempty" json:"model,omitempty"`
}

// When is a step entry condition evaluated against engine observations.
type When struct {
	// ReviewOutcome proceeds only when the last completed review step
	// observed this outcome ("approved" or "changes_requested").
	ReviewOutcome string `yaml:"reviewOutcome,omitempty" json:"reviewOutcome,omitempty"`
}

// Wrapper is the JSON envelope persisted in a flow loop's ConfigJSON: the
// parsed document, the engine state, and facts the scheduler learns from
// child loops (the worker's created PR number, the planner's spec path).
// Dir travels alongside the document because Flow.Dir is not serialized.
type Wrapper struct {
	Flow     Flow   `json:"flow"`
	State    State  `json:"state"`
	PRNumber int64  `json:"prNumber,omitempty"`
	SpecPath string `json:"specPath,omitempty"`
	Dir      string `json:"dir,omitempty"`
}

// Parse decodes and validates a flow document. promptCheck, when non-nil,
// is called for each step prompt path relative to dir; it returns an error
// when the file is missing or unreadable.
func Parse(data []byte, dir string, promptCheck func(path string) error) (Flow, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var f Flow
	if err := decoder.Decode(&f); err != nil {
		return Flow{}, fmt.Errorf("parse flow: %w", err)
	}
	f.Dir = dir
	if err := f.Validate(promptCheck); err != nil {
		return Flow{}, err
	}
	return f, nil
}

// Validate checks the flow's internal consistency.
func (f Flow) Validate(promptCheck func(path string) error) error {
	if !namePattern.MatchString(f.Name) {
		return fmt.Errorf("flow name %q must match %s", f.Name, namePattern)
	}
	if strings.TrimSpace(f.Trigger.Label) == "" {
		return fmt.Errorf("flow %q: trigger.label is required", f.Name)
	}
	if len(f.Steps) == 0 {
		return fmt.Errorf("flow %q: at least one step is required", f.Name)
	}
	seen := map[string]int{}
	for i, step := range f.Steps {
		where := fmt.Sprintf("flow %q step %d", f.Name, i)
		if !namePattern.MatchString(step.ID) {
			return fmt.Errorf("%s: id %q must match %s", where, step.ID, namePattern)
		}
		if _, dup := seen[step.ID]; dup {
			return fmt.Errorf("%s: duplicate step id %q", where, step.ID)
		}
		seen[step.ID] = i
		if !validRole(step.Role) {
			return fmt.Errorf("%s (%s): role %q must be one of %s", where, step.ID, step.Role, strings.Join(Roles, ", "))
		}
		if strings.TrimSpace(step.Prompt) == "" {
			return fmt.Errorf("%s (%s): prompt is required", where, step.ID)
		}
		for _, need := range step.Needs {
			dep, ok := seen[need]
			if !ok || dep >= i {
				return fmt.Errorf("%s (%s): needs %q must reference an earlier step", where, step.ID, need)
			}
		}
		if step.Repeat != "" {
			dep, ok := seen[step.Repeat]
			if !ok || dep >= i {
				return fmt.Errorf("%s (%s): repeat %q must reference an earlier step", where, step.ID, step.Repeat)
			}
		}
		if step.MaxIterations < 0 {
			return fmt.Errorf("%s (%s): maxIterations must not be negative", where, step.ID)
		}
		if step.Model != "" && strings.TrimSpace(step.Model) == "" {
			return fmt.Errorf("%s (%s): model must not be blank", where, step.ID)
		}
		if step.When != nil && step.When.ReviewOutcome != "" &&
			step.When.ReviewOutcome != OutcomeApproved && step.When.ReviewOutcome != OutcomeChangesRequested {
			return fmt.Errorf("%s (%s): when.reviewOutcome must be %q or %q", where, step.ID, OutcomeApproved, OutcomeChangesRequested)
		}
		if promptCheck != nil {
			if err := promptCheck(step.Prompt); err != nil {
				return fmt.Errorf("%s (%s): prompt %q: %w", where, step.ID, step.Prompt, err)
			}
		}
	}
	return nil
}

// PromptPath resolves a step's prompt path against the flow's directory.
func (f Flow) PromptPath(step Step) string {
	if strings.HasPrefix(step.Prompt, "/") {
		return step.Prompt
	}
	if f.Dir == "" {
		return step.Prompt
	}
	return f.Dir + "/" + step.Prompt
}

func validRole(role string) bool {
	for _, candidate := range Roles {
		if role == candidate {
			return true
		}
	}
	return false
}
