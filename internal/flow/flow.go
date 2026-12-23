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

// Roles is the set of role names a flow step may bind to. Core roles
// (planner, worker, reviewer, fixer) name the queue runner that executes
// the step. Seat names triager/architect (from pr-autofix) are also valid:
// they execute on the planner runner unless the step sets Runner
// explicitly. Coordinator stays discovery-driven and is not a flow step.
var Roles = []string{"planner", "worker", "reviewer", "fixer", "triager", "architect"}

// RunnerRoles is the set of queue runners a step may bind execution to via
// Step.Runner (or implicitly via Step.Role for core roles).
var RunnerRoles = []string{"planner", "worker", "reviewer", "fixer"}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Flow is a parsed flow document.
type Flow struct {
	Name    string  `yaml:"name" json:"name"`
	Trigger Trigger `yaml:"trigger" json:"trigger"`
	Steps   []Step  `yaml:"steps" json:"steps"`
	Dir     string  `yaml:"-" json:"-"` // directory of the source file, for resolving prompt paths
}

// Trigger declares how a flow starts. An issue flow sets Label (issues
// carrying it start the flow); a trusted-contributor PR flow sets
// PRAuthor (open PRs by these authors start the flow) and optionally Repo
// to scope it to one repository.
type Trigger struct {
	Label    string   `yaml:"label,omitempty" json:"label,omitempty"`
	PRAuthor []string `yaml:"prAuthor,omitempty" json:"prAuthor,omitempty"`
	Repo     string   `yaml:"repo,omitempty" json:"repo,omitempty"`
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
	// Artifact selects where the step publishes its output. Empty is the
	// default branch artifact; "ticket" means the step posts on the issue
	// thread itself and creates no branch or PR (triage, architect).
	Artifact string `yaml:"artifact,omitempty" json:"artifact,omitempty"`
	// Runner pins which queue runner executes the step when Role names a
	// seat (e.g. role fixer + runner worker for the implement step, while
	// role fixer alone means the fixer runner). Empty means ExecutionRole
	// derives the runner from Role.
	Runner string `yaml:"runner,omitempty" json:"runner,omitempty"`
	// ModelBySeverity optionally pins the model per ticket severity
	// (keys low/medium/high/critical, plus default for missing/unknown).
	// The lane selects at step start from the flow's frozen severity, so
	// effort policy lives in flow config, not base code. Absent entries
	// fall back to Model.
	ModelBySeverity map[string]string `yaml:"modelBySeverity,omitempty" json:"modelBySeverity,omitempty"`
}

// EffectiveModel returns the model pin for a step at a given ticket
// severity: the severity-specific entry when present, else the default
// entry, else the step's plain Model.
func (s Step) EffectiveModel(severity string) string {
	if len(s.ModelBySeverity) > 0 {
		key := strings.ToLower(strings.TrimSpace(severity))
		if value := strings.TrimSpace(s.ModelBySeverity[key]); value != "" {
			return value
		}
		if value := strings.TrimSpace(s.ModelBySeverity["default"]); value != "" {
			return value
		}
	}
	return s.Model
}

// ExecutionRole returns the queue runner that executes this step.
// Triager/architect seats run on the planner runner; every other role
// runs on itself unless Runner pins it explicitly.
func (s Step) ExecutionRole() string {
	if strings.TrimSpace(s.Runner) != "" {
		return s.Runner
	}
	switch s.Role {
	case "triager", "architect":
		return "planner"
	default:
		return s.Role
	}
}

// When is a step entry condition evaluated against engine observations.
type When struct {
	// ReviewOutcome proceeds only when the last completed review step
	// observed this outcome ("approved" or "changes_requested").
	ReviewOutcome string `yaml:"reviewOutcome,omitempty" json:"reviewOutcome,omitempty"`
	// MinSeverity proceeds only when the observed ticket severity ranks at
	// or above this floor ("low", "medium", "high", or "critical"). A
	// missing or unknown observed severity never satisfies the gate.
	MinSeverity string `yaml:"minSeverity,omitempty" json:"minSeverity,omitempty"`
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
	// Severity is the ticket severity resolved when the flow loop was
	// created. The lane feeds it back as Observation.Severity so
	// `when.minSeverity` gates evaluate against the severity the ticket
	// carried at start time.
	Severity string `json:"severity,omitempty"`
	// IssueTitle is the ticket title captured when the flow loop was
	// created; the implement step uses it as the PR title instead of a
	// generated placeholder.
	IssueTitle string `json:"issueTitle,omitempty"`
	// HeadSHA is the PR head a PR-triggered flow was created for; settled
	// flows dedupe on it so the same head is not re-reviewed every tick.
	HeadSHA string `json:"headSha,omitempty"`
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
	hasAuthor := false
	for _, author := range f.Trigger.PRAuthor {
		if strings.TrimSpace(author) == "" {
			return fmt.Errorf("flow %q: trigger.prAuthor entries must not be blank", f.Name)
		}
		hasAuthor = true
	}
	if strings.TrimSpace(f.Trigger.Label) == "" && !hasAuthor {
		return fmt.Errorf("flow %q: trigger.label or trigger.prAuthor is required", f.Name)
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
		for key, value := range step.ModelBySeverity {
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "low", "medium", "high", "critical", "default":
			default:
				return fmt.Errorf("%s (%s): modelBySeverity key %q must be one of low, medium, high, critical, default", where, step.ID, key)
			}
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("%s (%s): modelBySeverity[%q] must not be blank", where, step.ID, key)
			}
		}
		if step.Artifact != "" && step.Artifact != "ticket" {
			return fmt.Errorf("%s (%s): artifact %q must be empty or \"ticket\"", where, step.ID, step.Artifact)
		}
		if step.Runner != "" && !validRunnerRole(step.Runner) {
			return fmt.Errorf("%s (%s): runner %q must be one of %s", where, step.ID, step.Runner, strings.Join(RunnerRoles, ", "))
		}
		if step.When != nil && step.When.ReviewOutcome != "" &&
			step.When.ReviewOutcome != OutcomeApproved && step.When.ReviewOutcome != OutcomeChangesRequested {
			return fmt.Errorf("%s (%s): when.reviewOutcome must be %q or %q", where, step.ID, OutcomeApproved, OutcomeChangesRequested)
		}
		if step.When != nil && strings.TrimSpace(step.When.MinSeverity) != "" {
			if _, ok := SeverityRank(step.When.MinSeverity); !ok {
				return fmt.Errorf("%s (%s): when.minSeverity must be one of low, medium, high, critical", where, step.ID)
			}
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

func validRunnerRole(role string) bool {
	for _, candidate := range RunnerRoles {
		if role == candidate {
			return true
		}
	}
	return false
}

func validRole(role string) bool {
	for _, candidate := range Roles {
		if role == candidate {
			return true
		}
	}
	return false
}
