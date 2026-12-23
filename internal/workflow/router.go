package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

type workflowFile struct {
	Workflows map[string]workflow `yaml:"workflows"`
	Scenarios []scenario          `yaml:"scenarios"`
}

type workflow struct {
	Steps []step `yaml:"steps"`
}

// step accepts both the original scalar form (- triage) and a conditional
// mapping (- name: architect; when: {minSeverity: medium}).
type step struct {
	Name string         `yaml:"name"`
	When *stepCondition `yaml:"when,omitempty"`
}

type stepCondition struct {
	MinSeverity string `yaml:"minSeverity,omitempty"`
	// Severity is accepted as an alias for minSeverity.
	Severity string `yaml:"severity,omitempty"`
}

type scenario struct {
	Name     string    `yaml:"name"`
	When     condition `yaml:"when"`
	Workflow string    `yaml:"workflow"`
}

type condition struct {
	Kind   string `yaml:"kind"`
	Author string `yaml:"author,omitempty"`
	PRs    []int  `yaml:"prs,omitempty"`
}

// Event describes the input used to select a workflow and evaluate step conditions.
type Event struct {
	Kind     string    `json:"kind"`
	Author   string    `json:"author,omitempty"`
	PR       int       `json:"pr,omitempty"`
	Severity string    `json:"severity,omitempty"`
	Labels   LabelList `json:"labels,omitempty"`
}

// LabelList accepts both plain label names and GitHub's label objects.
type LabelList []string

func (l *LabelList) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("labels must be an array: %w", err)
	}
	labels := make([]string, 0, len(raw))
	for _, item := range raw {
		var name string
		if err := json.Unmarshal(item, &name); err == nil && strings.TrimSpace(name) != "" {
			labels = append(labels, name)
			continue
		}
		var object struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(item, &object); err != nil || strings.TrimSpace(object.Name) == "" {
			return fmt.Errorf("each label must be a string or an object with a name")
		}
		labels = append(labels, object.Name)
	}
	*l = labels
	return nil
}

// ResolveSeverity combines explicit severity with ticket labels. Explicit
// severity remains supported, but conflicting inputs are rejected.
func ResolveSeverity(event Event) (string, error) {
	labelSeverity, err := severityFromLabels(event.Labels)
	if err != nil {
		return "", err
	}
	explicit := normalizeSeverity(event.Severity)
	if explicit == "" {
		return labelSeverity, nil
	}
	if _, ok := severityRanks[explicit]; !ok {
		return "", fmt.Errorf("unknown severity %q", event.Severity)
	}
	if labelSeverity == "" {
		return explicit, nil
	}
	if explicit != labelSeverity {
		return "", fmt.Errorf("conflicting severity %q and label severity %q", event.Severity, labelSeverity)
	}
	return explicit, nil
}

// Result is the deterministic workflow selected for an event.
type Result struct {
	Workflow string   `json:"workflow"`
	Steps    []string `json:"steps"`
}

// Route selects exactly one scenario and returns the ordered steps whose
// conditions match the event.
func Route(data []byte, event Event) (Result, error) {
	severity, err := ResolveSeverity(event)
	if err != nil {
		return Result{}, err
	}
	event.Severity = severity

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var file workflowFile
	if err := decoder.Decode(&file); err != nil {
		return Result{}, fmt.Errorf("parse workflows: %w", err)
	}

	var matches []scenario
	for _, candidate := range file.Scenarios {
		if matchesCondition(candidate.When, event) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return Result{}, fmt.Errorf("no scenario matched")
	}
	if len(matches) > 1 {
		return Result{}, fmt.Errorf("multiple scenarios matched")
	}

	selected := matches[0]
	definition, ok := file.Workflows[selected.Workflow]
	if !ok {
		return Result{}, fmt.Errorf("scenario %q references missing workflow %q", selected.Name, selected.Workflow)
	}
	if len(definition.Steps) == 0 {
		return Result{}, fmt.Errorf("workflow %q has no steps", selected.Workflow)
	}

	steps := make([]string, 0, len(definition.Steps))
	for _, step := range definition.Steps {
		include, err := step.matches(event)
		if err != nil {
			return Result{}, fmt.Errorf("workflow %q step %q: %w", selected.Workflow, step.Name, err)
		}
		if include {
			steps = append(steps, step.Name)
		}
	}
	if len(steps) == 0 {
		return Result{}, fmt.Errorf("workflow %q has no steps after applying conditions", selected.Workflow)
	}
	return Result{Workflow: selected.Workflow, Steps: steps}, nil
}

func (s *step) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Tag == "!!null" || strings.TrimSpace(node.Value) == "" {
			return fmt.Errorf("step name is required")
		}
		s.Name = node.Value
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("step must be a name or mapping")
	}
	if err := checkMappingKeys(node, "name", "when"); err != nil {
		return err
	}

	type plain step
	var decoded plain
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	if strings.TrimSpace(decoded.Name) == "" {
		return fmt.Errorf("step name is required")
	}
	*s = step(decoded)
	return nil
}

func (c *stepCondition) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("step condition must be a mapping")
	}
	if err := checkMappingKeys(node, "minSeverity", "severity"); err != nil {
		return err
	}

	type plain stepCondition
	var decoded plain
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*c = stepCondition(decoded)
	return nil
}

func checkMappingKeys(node *yaml.Node, allowed ...string) error {
	allowedKeys := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		allowedKeys[key] = true
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if !allowedKeys[key] {
			return fmt.Errorf("unknown field %q", key)
		}
	}
	return nil
}

func (s step) matches(event Event) (bool, error) {
	if s.When == nil {
		return true, nil
	}
	minimum, err := s.When.minimumSeverity()
	if err != nil {
		return false, err
	}
	if minimum == "" {
		return true, nil
	}
	return severityAtLeast(event.Severity, minimum)
}

func (c stepCondition) minimumSeverity() (string, error) {
	if c.MinSeverity != "" && c.Severity != "" {
		return "", fmt.Errorf("minSeverity and severity are mutually exclusive")
	}
	if c.MinSeverity != "" {
		return c.MinSeverity, nil
	}
	return c.Severity, nil
}

var severityRanks = map[string]int{
	"low":      1,
	"medium":   2,
	"high":     3,
	"critical": 4,
}

func severityFromLabels(labels []string) (string, error) {
	var severity string
	for _, label := range labels {
		normalized := strings.ToLower(strings.TrimSpace(label))
		separator := strings.IndexAny(normalized, ":/")
		if separator < 0 || normalized[:separator] != "severity" {
			continue
		}
		value := normalizeSeverity(normalized[separator+1:])
		if _, ok := severityRanks[value]; !ok {
			return "", fmt.Errorf("unknown severity label %q", label)
		}
		if severity != "" && severity != value {
			return "", fmt.Errorf("multiple severity labels %q and %q", severity, value)
		}
		severity = value
	}
	return severity, nil
}

func severityAtLeast(actual, minimum string) (bool, error) {
	minimumRank, ok := severityRanks[normalizeSeverity(minimum)]
	if !ok {
		return false, fmt.Errorf("unknown minimum severity %q", minimum)
	}
	if strings.TrimSpace(actual) == "" {
		return false, fmt.Errorf("severity is required for a conditional step")
	}
	actualRank, ok := severityRanks[normalizeSeverity(actual)]
	if !ok {
		return false, fmt.Errorf("unknown severity %q", actual)
	}
	return actualRank >= minimumRank, nil
}

func normalizeSeverity(severity string) string {
	return strings.ToLower(strings.TrimSpace(severity))
}

func matchesCondition(condition condition, event Event) bool {
	if condition.Kind == "" || condition.Kind != event.Kind {
		return false
	}
	if condition.Author != "" && condition.Author != event.Author {
		return false
	}
	if len(condition.PRs) > 0 {
		for _, pr := range condition.PRs {
			if pr == event.PR {
				return true
			}
		}
		return false
	}
	return true
}
