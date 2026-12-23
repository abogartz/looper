package workflow

import (
	"bytes"
	"fmt"

	"gopkg.in/yaml.v3"
)

type workflowFile struct {
	Workflows map[string]workflow `yaml:"workflows"`
	Scenarios []scenario          `yaml:"scenarios"`
}

type workflow struct {
	Steps []string `yaml:"steps"`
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

// Event describes the input used to select a workflow.
type Event struct {
	Kind   string `json:"kind"`
	Author string `json:"author,omitempty"`
	PR     int    `json:"pr,omitempty"`
}

// Result is the deterministic workflow selected for an event.
type Result struct {
	Workflow string   `json:"workflow"`
	Steps    []string `json:"steps"`
}

// Route selects exactly one scenario and returns its ordered steps.
func Route(data []byte, event Event) (Result, error) {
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
	return Result{Workflow: selected.Workflow, Steps: append([]string(nil), definition.Steps...)}, nil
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
