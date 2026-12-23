package cliapp

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nexu-io/looper/internal/workflow"
	"github.com/spf13/cobra"
)

type loopStartDryRunOutput struct {
	DryRun   bool           `json:"dryRun"`
	Event    workflow.Event `json:"event"`
	Workflow string         `json:"workflow"`
	Steps    []string       `json:"steps"`
}

func loopStartDryRunPayload(cmd *cobra.Command) (json.RawMessage, error) {
	eventKind := strings.TrimSpace(getStringFlag(cmd, "event"))
	if eventKind != "pr" && eventKind != "ticket" {
		return nil, fmt.Errorf("loop start --dry-run requires --event pr or --event ticket")
	}

	workflowsPath := strings.TrimSpace(getStringFlag(cmd, "workflows"))
	if workflowsPath == "" {
		return nil, fmt.Errorf("loop start --dry-run requires --workflows <path>")
	}

	input := workflow.Event{
		Kind:   eventKind,
		Author: strings.TrimSpace(getStringFlag(cmd, "author")),
	}
	refText := strings.TrimSpace(getStringFlag(cmd, "pr"))
	if eventKind == "pr" {
		if refText == "" {
			return nil, fmt.Errorf("loop start --dry-run --event pr requires --pr <repo>#<number>")
		}
		_, prNumber, err := parsePullRequestRef(refText)
		if err != nil {
			return nil, err
		}
		if int64(int(prNumber)) != prNumber {
			return nil, fmt.Errorf("pull request number is out of range: %d", prNumber)
		}
		input.PR = int(prNumber)
	} else if refText != "" {
		return nil, fmt.Errorf("--pr cannot be used with --event ticket")
	}

	data, err := os.ReadFile(workflowsPath)
	if err != nil {
		return nil, fmt.Errorf("read workflows: %w", err)
	}
	selected, err := workflow.Route(data, input)
	if err != nil {
		return nil, err
	}

	payload, err := json.Marshal(loopStartDryRunOutput{
		DryRun:   true,
		Event:    input,
		Workflow: selected.Workflow,
		Steps:    selected.Steps,
	})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(payload), nil
}

func writeHumanLoopDryRun(w io.Writer, payload json.RawMessage) error {
	var data loopStartDryRunOutput
	if err := json.Unmarshal(payload, &data); err != nil {
		return fmt.Errorf("decode dry-run response: %w", err)
	}

	entries := [][2]any{{"event", data.Event.Kind}}
	if data.Event.Author != "" {
		entries = append(entries, [2]any{"author", data.Event.Author})
	}
	if data.Event.PR != 0 {
		entries = append(entries, [2]any{"pr", data.Event.PR})
	}
	entries = append(entries,
		[2]any{"workflow", data.Workflow},
		[2]any{"steps", strings.Join(data.Steps, ", ")},
	)
	printSection(w, "Dry run: no loop started", entries)
	return nil
}
