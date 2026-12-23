package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexu-io/looper/internal/flow"
	"github.com/nexu-io/looper/internal/storage"
)

// flowLaneFixture wires the pieces the flow lane needs: migrated storage,
// a project, and a flow document with real prompt files on disk.
type flowLaneFixture struct {
	repos   *storage.Repositories
	project storage.ProjectRecord
	dir     string
}

func newFlowLaneFixture(t *testing.T) flowLaneFixture {
	t.Helper()
	workingDir := t.TempDir()
	coordinator := openMigratedCoordinator(t, filepath.Join(workingDir, "scheduler.sqlite"), filepath.Join(workingDir, "backups"))
	t.Cleanup(func() { _ = coordinator.Close() })
	repos := storage.NewRepositories(coordinator.DB())

	flowDir := t.TempDir()
	promptsDir := filepath.Join(flowDir, "prompts")
	if err := os.MkdirAll(promptsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	for _, role := range []string{"planner", "worker", "reviewer", "fixer"} {
		path := filepath.Join(promptsDir, role+".md")
		if err := os.WriteFile(path, []byte(role+" prompt"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	nowISO := formatJavaScriptISOString(time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC))
	baseBranch := "main"
	projectMetadata := `{"repo":"acme/scratch"}`
	project := storage.ProjectRecord{
		ID: "scratch", Name: "Scratch", RepoPath: filepath.Join(workingDir, "repo"),
		BaseBranch: &baseBranch, MetadataJSON: &projectMetadata, CreatedAt: nowISO, UpdatedAt: nowISO,
	}
	if err := repos.Projects.Upsert(context.Background(), project); err != nil {
		t.Fatalf("Projects.Upsert() error = %v", err)
	}
	return flowLaneFixture{repos: repos, project: project, dir: flowDir}
}

func flowLaneDocument(dir string) flow.Flow {
	return flow.Flow{
		Name: "pr-autofix",
		Dir:  dir,
		Steps: []flow.Step{
			{ID: "spec", Role: "planner", Prompt: "prompts/planner.md"},
			{ID: "implement", Role: "worker", Needs: []string{"spec"}, Prompt: "prompts/worker.md"},
			{ID: "review", Role: "reviewer", Needs: []string{"implement"}, Prompt: "prompts/reviewer.md"},
			{ID: "fix", Role: "fixer", Needs: []string{"review"}, When: &flow.When{ReviewOutcome: flow.OutcomeChangesRequested}, Prompt: "prompts/fixer.md", Repeat: "review", MaxIterations: 3},
		},
	}
}

func seedFlowLoop(t *testing.T, f flowLaneFixture, state flow.State) storage.LoopRecord {
	t.Helper()
	return seedFlowLoopWithDoc(t, f, flowLaneDocument(f.dir), state)
}

func seedFlowLoopWithDoc(t *testing.T, f flowLaneFixture, doc flow.Flow, state flow.State) storage.LoopRecord {
	t.Helper()
	wrapper := flow.Wrapper{Flow: doc, State: state, PRNumber: 14, Dir: f.dir}
	configBytes, err := json.Marshal(wrapper)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	configJSON := string(configBytes)
	nowISO := formatJavaScriptISOString(time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC))
	targetID := "issue:acme/scratch:12"
	repo := "acme/scratch"
	loop := storage.LoopRecord{
		ID: "loop_flow_lane_test", Seq: 1, ProjectID: f.project.ID, Type: "flow", Status: "active",
		TargetType: "issue", TargetID: &targetID, Repo: &repo, ConfigJSON: &configJSON,
		CreatedAt: nowISO, UpdatedAt: nowISO,
	}
	if err := f.repos.Loops.Upsert(context.Background(), loop); err != nil {
		t.Fatalf("Loops.Upsert() error = %v", err)
	}
	return loop
}

// TestFlowLaneChildrenAreManual is the regression test for the reviewer
// skip bug: a flow-driven reviewer child without manual:true is filtered by
// the reviewer runner's review-request check ("current user is not requested
// for review"), so the lane records a hollow review outcome and the PR is
// never actually reviewed. Both PR-targeted roles must carry manual:true so
// the role runners treat them as lane-driven.
func TestFlowLaneChildrenAreManual(t *testing.T) {
	cases := []struct {
		name     string
		state    flow.State
		wantRole string
		wantStep string
	}{
		{
			name: "reviewer",
			state: flow.State{
				Flow:       "pr-autofix",
				Completed:  map[string]string{"spec": flow.OutcomeCompleted, "implement": flow.OutcomeCompleted},
				Iterations: map[string]int{"spec": 1, "implement": 1},
			},
			wantRole: "reviewer",
			wantStep: "review",
		},
		{
			name: "fixer",
			state: flow.State{
				Flow:       "pr-autofix",
				Completed:  map[string]string{"spec": flow.OutcomeCompleted, "implement": flow.OutcomeCompleted, "review": flow.OutcomeChangesRequested},
				Iterations: map[string]int{"spec": 1, "implement": 1, "review": 1},
				LastReview: flow.OutcomeChangesRequested,
			},
			wantRole: "fixer",
			wantStep: "fix",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFlowLaneFixture(t)
			seedFlowLoop(t, f, tc.state)
			input := defaultSchedulerTickInput{
				Repos: f.repos,
				Now:   func() time.Time { return time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC) },
			}
			items, err := runFlowLane(ctx, input, f.project, "acme/scratch")
			if err != nil {
				t.Fatalf("runFlowLane() error = %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("runFlowLane() created %d queue items, want 1", len(items))
			}

			children, err := f.repos.Loops.ListFiltered(ctx, storage.ListLoopsOptions{ProjectID: f.project.ID})
			if err != nil {
				t.Fatalf("Loops.ListFiltered() error = %v", err)
			}
			var child *storage.LoopRecord
			for i := range children {
				if children[i].Type == tc.wantRole {
					child = &children[i]
					break
				}
			}
			if child == nil {
				t.Fatalf("no %s child loop created", tc.wantRole)
			}
			if child.TargetType != "pull_request" || child.PRNumber == nil || *child.PRNumber != 14 {
				t.Errorf("child target = %q pr=%v, want pull_request pr=14", child.TargetType, child.PRNumber)
			}
			meta := map[string]any{}
			if child.MetadataJSON == nil {
				t.Fatalf("child loop has no metadata")
			}
			if err := json.Unmarshal([]byte(*child.MetadataJSON), &meta); err != nil {
				t.Fatalf("json.Unmarshal(child metadata) error = %v", err)
			}
			if manual, _ := meta["manual"].(bool); !manual {
				t.Errorf("child metadata manual = %v, want true (role runners would apply auto-lane filters)", meta["manual"])
			}
			if got, _ := meta["flowStep"].(string); got != tc.wantStep {
				t.Errorf("child metadata flowStep = %q, want %q", got, tc.wantStep)
			}

			item := items[0]
			if item.Type != tc.wantRole {
				t.Errorf("queue item type = %q, want %q", item.Type, tc.wantRole)
			}
			payload := map[string]any{}
			if item.PayloadJSON == nil {
				t.Fatalf("queue item has no payload")
			}
			if err := json.Unmarshal([]byte(*item.PayloadJSON), &payload); err != nil {
				t.Fatalf("json.Unmarshal(payload) error = %v", err)
			}
			if prompt, _ := payload["prompt"].(string); prompt != tc.wantRole+" prompt" {
				t.Errorf("queue item prompt = %q, want %q", prompt, tc.wantRole+" prompt")
			}

			persisted, err := f.repos.Loops.GetByID(ctx, "loop_flow_lane_test")
			if err != nil || persisted == nil {
				t.Fatalf("GetByID(flow loop) error = %v", err)
			}
			var wrapper flow.Wrapper
			if persisted.ConfigJSON == nil {
				t.Fatalf("flow loop lost its config")
			}
			if err := json.Unmarshal([]byte(*persisted.ConfigJSON), &wrapper); err != nil {
				t.Fatalf("json.Unmarshal(wrapper) error = %v", err)
			}
			if wrapper.State.Current != tc.wantStep {
				t.Errorf("flow state current = %q, want %q", wrapper.State.Current, tc.wantStep)
			}
			if wrapper.State.ChildLoopID != child.ID {
				t.Errorf("flow state childLoopId = %q, want %q", wrapper.State.ChildLoopID, child.ID)
			}
		})
	}
}

// TestFlowLaneStepModelOverride pins the per-step model mechanism at the
// scheduler boundary: a step with Model set puts that value in the queue
// item payload (the runners resolve it via modelOverrideFromPayload), and a
// step without Model omits the key so runners fall back to the role's
// config-resolved default.
func TestFlowLaneStepModelOverride(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		wantModel string
		wantSet   bool
	}{
		{name: "model set", model: "Nemochonk", wantModel: "Nemochonk", wantSet: true},
		{name: "model absent", model: "", wantSet: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFlowLaneFixture(t)
			doc := flowLaneDocument(f.dir)
			doc.Steps[2].Model = tc.model // review step
			seedFlowLoopWithDoc(t, f, doc, flow.State{
				Flow:       "pr-autofix",
				Completed:  map[string]string{"spec": flow.OutcomeCompleted, "implement": flow.OutcomeCompleted},
				Iterations: map[string]int{"spec": 1, "implement": 1},
			})
			input := defaultSchedulerTickInput{
				Repos: f.repos,
				Now:   func() time.Time { return time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC) },
			}
			items, err := runFlowLane(ctx, input, f.project, "acme/scratch")
			if err != nil {
				t.Fatalf("runFlowLane() error = %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("runFlowLane() created %d queue items, want 1", len(items))
			}
			payload := map[string]any{}
			if items[0].PayloadJSON == nil {
				t.Fatalf("queue item has no payload")
			}
			if err := json.Unmarshal([]byte(*items[0].PayloadJSON), &payload); err != nil {
				t.Fatalf("json.Unmarshal(payload) error = %v", err)
			}
			got, ok := payload["model"].(string)
			if ok != tc.wantSet {
				t.Fatalf("payload model key present = %v, want %v", ok, tc.wantSet)
			}
			if tc.wantSet && got != tc.wantModel {
				t.Errorf("payload model = %q, want %q", got, tc.wantModel)
			}
		})
	}
}
