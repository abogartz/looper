package cliapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nexu-io/looper/internal/workflow"
	"github.com/spf13/cobra"
)

type loopStartDryRunOutput struct {
	DryRun   bool           `json:"dryRun"`
	Event    workflow.Event `json:"event"`
	Workflow string         `json:"workflow"`
	Steps    []string       `json:"steps"`
}

func (r *commandRuntime) loopStartDryRunPayload(ctx context.Context, cmd *cobra.Command) (json.RawMessage, error) {
	eventKind := strings.TrimSpace(getStringFlag(cmd, "event"))
	if eventKind != "pr" && eventKind != "ticket" {
		return nil, fmt.Errorf("loop start --dry-run requires --event pr or --event ticket")
	}

	workflowsPath := strings.TrimSpace(getStringFlag(cmd, "workflows"))
	if workflowsPath == "" {
		return nil, fmt.Errorf("loop start --dry-run requires --workflows <path>")
	}

	ticketRef := strings.TrimSpace(getStringFlag(cmd, "ticket"))
	if eventKind == "pr" && ticketRef != "" {
		return nil, fmt.Errorf("--ticket cannot be used with --event pr")
	}

	input := workflow.Event{
		Kind:     eventKind,
		Author:   strings.TrimSpace(getStringFlag(cmd, "author")),
		Severity: strings.TrimSpace(getStringFlag(cmd, "severity")),
	}
	for _, label := range strings.Split(getStringFlag(cmd, "labels"), ",") {
		if label = strings.TrimSpace(label); label != "" {
			input.Labels = append(input.Labels, label)
		}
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
	} else {
		if refText != "" {
			return nil, fmt.Errorf("--pr cannot be used with --event ticket")
		}
		if ticketRef != "" {
			labels, err := r.fetchTicketLabels(ctx, ticketRef)
			if err != nil {
				return nil, err
			}
			input.Labels = append(input.Labels, labels...)
		}
	}

	severity, err := workflow.ResolveSeverity(input)
	if err != nil {
		return nil, err
	}
	input.Severity = severity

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

func (r *commandRuntime) fetchTicketLabels(ctx context.Context, ref string) (workflow.LabelList, error) {
	labels, _, err := r.fetchTicketLabelsAndTitle(ctx, ref)
	return labels, err
}

func (r *commandRuntime) fetchTicketLabelsAndTitle(ctx context.Context, ref string) (workflow.LabelList, string, error) {
	repo, number, err := parsePullRequestRef(ref)
	if err != nil {
		return nil, "", fmt.Errorf("ticket reference must be <repo>#<number>")
	}
	ghPath, err := r.lookPath()("gh")
	if err != nil {
		return nil, "", fmt.Errorf("GitHub CLI (gh) not found: %w", err)
	}
	result, err := r.runCommand(ctx, ghPath, []string{
		"issue", "view", fmt.Sprint(number), "--repo", repo, "--json", "labels,title",
	}, 30*time.Second)
	if err != nil {
		return nil, "", fmt.Errorf("fetch ticket labels: %w", err)
	}
	if result.ExitCode != 0 {
		message := strings.TrimSpace(result.Stderr)
		if message == "" {
			message = fmt.Sprintf("gh issue view exited with status %d", result.ExitCode)
		}
		return nil, "", fmt.Errorf("fetch ticket labels: %s", message)
	}
	var payload struct {
		Labels workflow.LabelList `json:"labels"`
		Title  string             `json:"title"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &payload); err != nil {
		return nil, "", fmt.Errorf("decode ticket labels: %w", err)
	}
	return payload.Labels, payload.Title, nil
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
	if data.Event.Severity != "" {
		entries = append(entries, [2]any{"severity", data.Event.Severity})
	}
	entries = append(entries,
		[2]any{"workflow", data.Workflow},
		[2]any{"steps", strings.Join(data.Steps, ", ")},
	)
	printSection(w, "Dry run: no loop started", entries)
	return nil
}
