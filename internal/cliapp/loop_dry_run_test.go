package cliapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func loopDryRunWorkflowPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "prototype", "workflows.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoopStartDryRunRoutesWithoutHTTP(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	configPath := writeCLIConfig(t, server.URL, "")
	workflowPath := loopDryRunWorkflowPath(t)

	tests := []struct {
		name         string
		args         []string
		wantWorkflow string
		wantSteps    []string
		wantPR       int
	}{
		{
			name: "WM pull request",
			args: []string{
				"loop", "start", "--dry-run", "--event", "pr",
				"--pr", "acme/looper#2", "--author", "WhollyMindless",
				"--workflows", workflowPath, "--config", configPath, "--json",
			},
			wantWorkflow: "wm-external",
			wantSteps:    []string{"external-contributor-review"},
			wantPR:       2,
		},
		{
			name: "ticket labels",
			args: []string{
				"loop", "start", "--dry-run", "--event", "ticket", "--labels", "bug,severity:medium",
				"--workflows", workflowPath, "--config", configPath, "--json",
			},
			wantWorkflow: "ticket",
			wantSteps:    []string{"triage", "architect", "fixer", "arch-check", "reviewer"},
		},
		{
			name: "ticket explicit severity",
			args: []string{
				"loop", "start", "--dry-run", "--event", "ticket", "--severity", "medium",
				"--workflows", workflowPath, "--config", configPath, "--json",
			},
			wantWorkflow: "ticket",
			wantSteps:    []string{"triage", "architect", "fixer", "arch-check", "reviewer"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			exitCode, stdout, stderr := runApp(t, test.args...)
			if exitCode != 0 {
				t.Fatalf("Run(%v) exit code = %d, want 0; stderr = %q", test.args, exitCode, stderr)
			}
			if stderr != "" {
				t.Fatalf("Run(%v) stderr = %q, want empty string", test.args, stderr)
			}
			var output loopStartDryRunOutput
			if err := json.Unmarshal([]byte(stdout), &output); err != nil {
				t.Fatalf("decode stdout %q: %v", stdout, err)
			}
			if !output.DryRun || output.Workflow != test.wantWorkflow || !reflect.DeepEqual(output.Steps, test.wantSteps) {
				t.Fatalf("unexpected dry-run output: %#v", output)
			}
			if output.Event.Kind == "pr" && output.Event.PR != test.wantPR {
				t.Fatalf("event PR = %d, want %d", output.Event.PR, test.wantPR)
			}
		})
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("HTTP requests = %d, want 0", got)
	}
}

func TestLoopStartDryRunTicketReferenceReadsGitHubLabels(t *testing.T) {
	configPath := writeCLIConfig(t, "http://127.0.0.1:1", "")
	var gotCommand string
	var gotArgs []string
	app := New(Deps{
		LookPath: func(string) (string, error) {
			return "/fake/gh", nil
		},
		RunCommand: func(_ context.Context, command string, args []string, _ time.Duration) (commandExecutionResult, error) {
			gotCommand = command
			gotArgs = append([]string(nil), args...)
			return commandExecutionResult{Stdout: `{"labels":[{"name":"bug"},{"name":"severity:medium"}]}`}, nil
		},
	})

	exitCode, stdout, stderr := runAppWithDeps(t, app, []string{
		"loop", "start", "--dry-run", "--event", "ticket", "--ticket", "acme/looper#42",
		"--workflows", loopDryRunWorkflowPath(t), "--config", configPath, "--json",
	})
	if exitCode != 0 {
		t.Fatalf("Run() exit code = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if gotCommand != "/fake/gh" {
		t.Fatalf("command = %q, want /fake/gh", gotCommand)
	}
	wantArgs := []string{"issue", "view", "42", "--repo", "acme/looper", "--json", "labels,title"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("gh args = %#v, want %#v", gotArgs, wantArgs)
	}
	var output loopStartDryRunOutput
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout, err)
	}
	wantSteps := []string{"triage", "architect", "fixer", "arch-check", "reviewer"}
	if output.Event.Severity != "medium" || !reflect.DeepEqual(output.Steps, wantSteps) {
		t.Fatalf("unexpected dry-run output: %#v", output)
	}
}

func TestLoopStartDryRunFailsClosedWithoutHTTP(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	configPath := writeCLIConfig(t, server.URL, "")

	exitCode, stdout, stderr := runApp(t,
		"loop", "start", "--dry-run", "--event", "pr",
		"--pr", "acme/looper#4", "--author", "WhollyMindless",
		"--workflows", loopDryRunWorkflowPath(t), "--config", configPath, "--json",
	)
	if exitCode == 0 {
		t.Fatalf("Run() exit code = 0, want non-zero; stdout = %q", stdout)
	}
	if stdout != "" {
		t.Fatalf("Run() stdout = %q, want empty string", stdout)
	}
	if !strings.Contains(stderr, "no scenario matched") {
		t.Fatalf("Run() stderr = %q, want fail-closed error", stderr)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("HTTP requests = %d, want 0", got)
	}
}

func TestLoopStartDryRunHumanOutputDoesNotNeedConfig(t *testing.T) {
	missingConfig := filepath.Join(t.TempDir(), "missing-config.json")
	exitCode, stdout, stderr := runApp(t,
		"loop", "start", "--dry-run", "--event", "ticket", "--severity", "medium",
		"--workflows", loopDryRunWorkflowPath(t), "--config", missingConfig,
	)
	if exitCode != 0 {
		t.Fatalf("Run() exit code = %d, want 0; stderr = %q", exitCode, stderr)
	}
	if stderr != "" {
		t.Fatalf("Run() stderr = %q, want empty string", stderr)
	}
	for _, want := range []string{"Dry run: no loop started", "workflow", "ticket", "triage, architect, fixer, arch-check, reviewer"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("Run() stdout = %q, want to contain %q", stdout, want)
		}
	}
}
