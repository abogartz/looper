package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/flow"
	githubinfra "github.com/nexu-io/looper/internal/infra/github"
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

type fakeFlowIssueLister struct {
	issues    []githubinfra.IssueSummary
	removed   []githubinfra.IssueLabelsInput
	lastInput githubinfra.ListOpenIssuesInput
}

func (f *fakeFlowIssueLister) ListOpenIssues(_ context.Context, input githubinfra.ListOpenIssuesInput) ([]githubinfra.IssueSummary, error) {
	f.lastInput = input
	var out []githubinfra.IssueSummary
	for _, issue := range f.issues {
		for _, label := range issue.Labels {
			if label == input.Label {
				out = append(out, issue)
				break
			}
		}
	}
	return out, nil
}

func (f *fakeFlowIssueLister) RemoveIssueLabels(_ context.Context, input githubinfra.IssueLabelsInput) error {
	f.removed = append(f.removed, input)
	for i := range f.issues {
		if f.issues[i].Number != input.IssueNumber {
			continue
		}
		var kept []string
		for _, label := range f.issues[i].Labels {
			remove := false
			for _, drop := range input.Labels {
				if label == drop {
					remove = true
					break
				}
			}
			if !remove {
				kept = append(kept, label)
			}
		}
		f.issues[i].Labels = kept
	}
	return nil
}

// TestFlowDiscoveryStartsReadyIssuesWithoutAssignee covers the looper:ready
// starter: an unassigned severity:medium issue gets a flow loop carrying the
// resolved severity and loses the trigger label; a missing-severity issue
// still starts (triage assigns severity during the run, stored empty for
// now); an unknown-severity issue is skipped with no loop created.
func TestFlowDiscoveryStartsReadyIssuesWithoutAssignee(t *testing.T) {
	ctx := context.Background()
	f := newFlowLaneFixture(t)
	if err := os.WriteFile(filepath.Join(f.dir, "prompts", "architect.md"), []byte("architect prompt"), 0o644); err != nil {
		t.Fatalf("WriteFile(architect prompt) error = %v", err)
	}
	doc := flow.Flow{
		Name:    "pr-autofix",
		Trigger: flow.Trigger{Label: "looper:ready"},
		Dir:     f.dir,
		Steps: []flow.Step{
			{ID: "spec", Role: "planner", Prompt: "prompts/planner.md"},
			{ID: "architect", Role: "planner", Prompt: "prompts/architect.md", Needs: []string{"spec"}, When: &flow.When{MinSeverity: "medium"}},
			{ID: "implement", Role: "worker", Prompt: "prompts/worker.md", Needs: []string{"spec", "architect"}},
		},
	}
	lister := &fakeFlowIssueLister{issues: []githubinfra.IssueSummary{
		{Number: 12, Title: "ready medium", Labels: []string{"looper:ready", "severity:medium"}, UpdatedAt: "2026-12-23T11:00:00Z"},
		{Number: 13, Title: "ready no severity", Labels: []string{"looper:ready"}, UpdatedAt: "2026-12-23T11:00:00Z"},
		{Number: 14, Title: "ready bad severity", Labels: []string{"looper:ready", "severity:banana"}, UpdatedAt: "2026-12-23T11:00:00Z"},
	}}
	input := defaultSchedulerTickInput{
		Repos: f.repos,
		Now:   func() time.Time { return time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC) },
	}
	created, err := discoverReadyFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("discoverReadyFlowsForDocument() error = %v", err)
	}
	if lister.lastInput.Label != "looper:ready" || lister.lastInput.Assignee != "" {
		t.Errorf("list input = %#v, want label looper:ready with no assignee filter", lister.lastInput)
	}
	if len(created) != 2 {
		t.Fatalf("discoverReadyFlowsForDocument() created %d loops, want 2 (medium issue + missing-severity issue)", len(created))
	}
	record := created[0]
	if record.Type != "flow" || record.TargetID == nil || *record.TargetID != "issue:acme/scratch:12" {
		t.Fatalf("created loop = %#v, want flow loop for issue:acme/scratch:12", record)
	}
	if record.ConfigJSON == nil {
		t.Fatal("created loop has no ConfigJSON")
	}
	wrapper := flow.Wrapper{}
	if err := json.Unmarshal([]byte(*record.ConfigJSON), &wrapper); err != nil {
		t.Fatalf("json.Unmarshal(wrapper) error = %v", err)
	}
	if wrapper.Severity != "medium" {
		t.Errorf("wrapper severity = %q, want medium", wrapper.Severity)
	}
	if wrapper.IssueTitle != "ready medium" {
		t.Errorf("wrapper issue title = %q, want the ticket title (used as PR title)", wrapper.IssueTitle)
	}
	second := created[1]
	if second.TargetID == nil || *second.TargetID != "issue:acme/scratch:13" || second.ConfigJSON == nil {
		t.Fatalf("second created loop = %#v, want flow loop for issue:acme/scratch:13", second)
	}
	secondWrapper := flow.Wrapper{}
	if err := json.Unmarshal([]byte(*second.ConfigJSON), &secondWrapper); err != nil {
		t.Fatalf("json.Unmarshal(second wrapper) error = %v", err)
	}
	if secondWrapper.Severity != "" {
		t.Errorf("second wrapper severity = %q, want empty (triage assigns it during the run)", secondWrapper.Severity)
	}
	if len(lister.removed) != 2 || lister.removed[0].IssueNumber != 12 || lister.removed[1].IssueNumber != 13 || len(lister.removed[0].Labels) != 1 || lister.removed[0].Labels[0] != "looper:ready" {
		t.Errorf("removed labels = %#v, want looper:ready removed from issues 12 and 13 only", lister.removed)
	}

	createdAgain, err := discoverReadyFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("second discoverReadyFlowsForDocument() error = %v", err)
	}
	if len(createdAgain) != 0 {
		t.Errorf("second discovery created %d loops, want 0 (trigger label already consumed)", len(createdAgain))
	}
}

type fakeFlowIssueViewer struct {
	labels []string
}

func (f fakeFlowIssueViewer) ViewIssue(_ context.Context, _ githubinfra.ViewIssueInput) (githubinfra.IssueDetail, error) {
	return githubinfra.IssueDetail{Labels: f.labels}, nil
}

func TestLinkedIssueNumberFromPRBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int64
	}{
		{name: "issue url trailer", body: "Some fix.\n\nIssue URL: https://github.com/acme/scratch/issues/9\nCloses #9", want: 9},
		{name: "cross-repo url ignored", body: "Issue URL: https://github.com/other/repo/issues/9", want: 0},
		{name: "closing keyword", body: "Fixes the guard.\n\nCloses #12", want: 12},
		{name: "closing keyword with colon", body: "Resolves: #7", want: 7},
		{name: "no links", body: "Just prose.", want: 0},
	}
	for _, tc := range cases {
		if got := linkedIssueNumberFromPRBody(tc.body, "acme/scratch"); got != tc.want {
			t.Errorf("%s: linkedIssueNumberFromPRBody() = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestTrustedPRSeverity pins the PR-flow severity precedence: the PR's own
// label wins, a conflicting/invalid label falls through to the linked
// ticket's label, and nothing resolvable freezes empty (the flow's
// modelBySeverity default then applies — review never skips on severity).
func TestTrustedPRSeverity(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		pr     githubinfra.PullRequestSummary
		viewer flowIssueViewer
		want   string
	}{
		{name: "pr label wins over ticket", pr: githubinfra.PullRequestSummary{Labels: []string{"severity:high"}, Body: "Closes #12"}, viewer: fakeFlowIssueViewer{labels: []string{"severity:low"}}, want: "high"},
		{name: "conflicting pr labels fall through to ticket", pr: githubinfra.PullRequestSummary{Labels: []string{"severity:low", "severity:high"}, Body: "Closes #12"}, viewer: fakeFlowIssueViewer{labels: []string{"severity:medium"}}, want: "medium"},
		{name: "issue url reads ticket label", pr: githubinfra.PullRequestSummary{Body: "Issue URL: https://github.com/acme/scratch/issues/9"}, viewer: fakeFlowIssueViewer{labels: []string{"severity:critical"}}, want: "critical"},
		{name: "cross-repo url ignored", pr: githubinfra.PullRequestSummary{Body: "Issue URL: https://github.com/other/repo/issues/9"}, viewer: fakeFlowIssueViewer{labels: []string{"severity:low"}}, want: ""},
		{name: "nothing to resolve", pr: githubinfra.PullRequestSummary{}, viewer: nil, want: ""},
		{name: "ticket without severity label stays empty", pr: githubinfra.PullRequestSummary{Body: "Closes #3"}, viewer: fakeFlowIssueViewer{labels: []string{"bug"}}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trustedPRSeverity(ctx, tc.viewer, "/cwd", "acme/scratch", tc.pr); got != tc.want {
				t.Errorf("trustedPRSeverity() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTriageOutcomeAfterStep covers the lane read-back after triage:
// spec:incomplete stops the flow; a missing severity adopts the label
// triage added; a severity stored at creation is never overridden.
func TestTriageOutcomeAfterStep(t *testing.T) {
	cases := []struct {
		name        string
		labels      []string
		current     string
		wantOutcome string
		wantSev     string
	}{
		{name: "adopts triage-assigned severity", labels: []string{"severity:high"}, current: "", wantOutcome: flow.OutcomeCompleted, wantSev: "high"},
		{name: "never overrides user-set severity", labels: []string{"severity:low"}, current: "critical", wantOutcome: flow.OutcomeCompleted, wantSev: "critical"},
		{name: "spec incomplete stops", labels: []string{"spec:incomplete", "severity:medium"}, current: "", wantOutcome: flow.OutcomeStopped, wantSev: ""},
		{name: "still missing stays empty", labels: []string{"bug"}, current: "", wantOutcome: flow.OutcomeCompleted, wantSev: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, sev, err := triageOutcomeAfterStep(context.Background(), fakeFlowIssueViewer{labels: tc.labels}, "acme/scratch", 12, tc.current)
			if err != nil {
				t.Fatalf("triageOutcomeAfterStep() error = %v", err)
			}
			if outcome != tc.wantOutcome || sev != tc.wantSev {
				t.Errorf("triageOutcomeAfterStep() = (%q, %q), want (%q, %q)", outcome, sev, tc.wantOutcome, tc.wantSev)
			}
		})
	}
}

// TestFlowLoopExistsForTargetSettled pins the rededupe rule after a manual
// mid-run re-add of the trigger label: re-adding while the flow is active
// must not start a second flow once the first settles, but re-adding after
// settle is a deliberate rerun and must be allowed.
func TestFlowLoopExistsForTargetSettled(t *testing.T) {
	settled := []storage.LoopRecord{{ID: "loop_flow_done", Type: "flow", Status: "completed", CreatedAt: "2026-12-23T12:00:00.000Z", UpdatedAt: "2026-12-23T12:30:00.000Z"}}
	if !flowLoopExistsForTarget(settled, "2026-12-23T12:15:00Z") {
		t.Error("label re-added during run (before settle) should dedupe the settled loop")
	}
	if flowLoopExistsForTarget(settled, "2026-12-23T12:45:00Z") {
		t.Error("label re-added after settle should allow a fresh flow")
	}
	active := []storage.LoopRecord{{ID: "loop_flow_active", Type: "flow", Status: "running", CreatedAt: "2026-12-23T12:00:00.000Z", UpdatedAt: "2026-12-23T12:30:00.000Z"}}
	if !flowLoopExistsForTarget(active, "2026-12-23T13:00:00Z") {
		t.Error("active flow loop should always dedupe")
	}
}

type fakeFlowPRLister struct {
	prs []githubinfra.PullRequestSummary
}

func (f *fakeFlowPRLister) ListOpenPullRequests(_ context.Context, _ githubinfra.ListOpenPullRequestsInput) ([]githubinfra.PullRequestSummary, error) {
	return f.prs, nil
}

// TestDiscoverTrustedPRFlowsForDocument covers author-triggered review
// flows: trusted authors' open non-draft PRs start flows with the PR number
// and head SHA preset; untrusted authors and drafts are skipped; active
// and settled-same-head flows dedupe; a new head starts a fresh flow.
func TestDiscoverTrustedPRFlowsForDocument(t *testing.T) {
	ctx := context.Background()
	f := newFlowLaneFixture(t)
	doc := flow.Flow{
		Name:    "trusted-review",
		Trigger: flow.Trigger{PRAuthor: []string{"WhollyMindless", "abogartz"}, Repo: "acme/scratch"},
		Dir:     f.dir,
		Steps: []flow.Step{
			{ID: "review", Role: "reviewer", Prompt: "prompts/reviewer.md", Model: "evo/nemochonk#low"},
		},
	}
	lister := &fakeFlowPRLister{prs: []githubinfra.PullRequestSummary{
		{Number: 30, Title: "feat(calc): add divide", Author: "WhollyMindless", State: "OPEN", HeadSHA: "abc123"},
		{Number: 31, Title: "fix(calc): zero guard", Author: "abogartz", State: "OPEN", HeadSHA: "def456", Labels: []string{"severity:high"}},
		{Number: 32, Title: "random PR", Author: "randomuser", State: "OPEN", HeadSHA: "ghi789"},
		{Number: 33, Title: "draft PR", Author: "WhollyMindless", State: "OPEN", IsDraft: true, HeadSHA: "jkl000"},
	}}
	input := defaultSchedulerTickInput{
		Repos: f.repos,
		Now:   func() time.Time { return time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC) },
	}
	created, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(created) != 2 {
		t.Fatalf("discoverTrustedPRFlowsForDocument() created %d loops, want 2 (WhollyMindless + abogartz PRs)", len(created))
	}
	first := created[0]
	if first.TargetType != "pull_request" || first.TargetID == nil || *first.TargetID != "pr:acme/scratch:30" {
		t.Fatalf("first created loop target = %q/%v, want pull_request pr:acme/scratch:30", first.TargetType, first.TargetID)
	}
	if first.ConfigJSON == nil {
		t.Fatal("first created loop has no ConfigJSON")
	}
	wrapper := flow.Wrapper{}
	if err := json.Unmarshal([]byte(*first.ConfigJSON), &wrapper); err != nil {
		t.Fatalf("json.Unmarshal(wrapper) error = %v", err)
	}
	if wrapper.PRNumber != 30 || wrapper.HeadSHA != "abc123" || wrapper.IssueTitle != "feat(calc): add divide" {
		t.Errorf("wrapper = {pr:%d head:%q title:%q}, want {pr:30 head:abc123 title:feat(calc): add divide}", wrapper.PRNumber, wrapper.HeadSHA, wrapper.IssueTitle)
	}
	if wrapper.Severity != "" {
		t.Errorf("PR 30 without severity labels should freeze empty severity, got %q", wrapper.Severity)
	}
	secondWrapper := flow.Wrapper{}
	if err := json.Unmarshal([]byte(*created[1].ConfigJSON), &secondWrapper); err != nil {
		t.Fatalf("json.Unmarshal(second wrapper) error = %v", err)
	}
	if secondWrapper.Severity != "high" {
		t.Errorf("PR 31 with severity:high label froze %q, want high", secondWrapper.Severity)
	}

	createdAgain, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("second discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(createdAgain) != 0 {
		t.Errorf("second discovery created %d loops, want 0 (active flows dedupe)", len(createdAgain))
	}

	// Settle both flows on the same heads: still no new loops.
	for _, record := range created {
		record.Status = "completed"
		if err := f.repos.Loops.Upsert(ctx, record); err != nil {
			t.Fatalf("Upsert(settled loop) error = %v", err)
		}
	}
	createdSettled, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("settled discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(createdSettled) != 0 {
		t.Errorf("settled same-head discovery created %d loops, want 0", len(createdSettled))
	}

	// A new head on PR 30 starts a fresh flow.
	lister.prs[0].HeadSHA = "abc999"
	createdNewHead, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("new-head discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(createdNewHead) != 1 {
		t.Fatalf("new-head discovery created %d loops, want 1", len(createdNewHead))
	}
	newWrapper := flow.Wrapper{}
	if err := json.Unmarshal([]byte(*createdNewHead[0].ConfigJSON), &newWrapper); err != nil {
		t.Fatalf("json.Unmarshal(new wrapper) error = %v", err)
	}
	if newWrapper.PRNumber != 30 || newWrapper.HeadSHA != "abc999" {
		t.Errorf("new-head wrapper = {pr:%d head:%q}, want {pr:30 head:abc999}", newWrapper.PRNumber, newWrapper.HeadSHA)
	}
}

// TestTrustedPRFlowSkipsReviewerLanePR pins cross-lane dedupe: a PR already
// owned by the label-driven reviewer lane (any status) must never receive a
// trusted flow loop, so enabling the trusted flow repo-wide cannot double-
// review labeled PRs.
func TestTrustedPRFlowSkipsReviewerLanePR(t *testing.T) {
	ctx := context.Background()
	f := newFlowLaneFixture(t)
	doc := flow.Flow{
		Name:    "trusted-review",
		Trigger: flow.Trigger{PRAuthor: []string{"WhollyMindless"}, Repo: "acme/scratch"},
		Dir:     f.dir,
		Steps: []flow.Step{
			{ID: "review", Role: "reviewer", Prompt: "prompts/reviewer.md", Model: "evo/nemochonk#low"},
		},
	}
	lister := &fakeFlowPRLister{prs: []githubinfra.PullRequestSummary{
		{Number: 40, Title: "feat: claimed", Author: "WhollyMindless", State: "OPEN", HeadSHA: "aaa111"},
	}}
	input := defaultSchedulerTickInput{
		Repos: f.repos,
		Now:   func() time.Time { return time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC) },
	}

	reviewerLoop := storage.LoopRecord{
		ID:         "loop_reviewer_40",
		ProjectID:  f.project.ID,
		Type:       "reviewer",
		TargetType: "pull_request",
		Status:     "queued",
		Repo:       stringPtr("acme/scratch"),
		PRNumber:   int64Ptr(40),
		TargetID:   stringPtr("pr:acme/scratch:40"),
	}
	if err := f.repos.Loops.Upsert(ctx, reviewerLoop); err != nil {
		t.Fatalf("Upsert(reviewer loop) error = %v", err)
	}
	created, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(created) != 0 {
		t.Fatalf("created %d loops, want 0 (reviewer lane already owns PR 40)", len(created))
	}

	// A settled reviewer loop also blocks: an already-reviewed PR is not
	// re-reviewed by the trusted flow.
	reviewerLoop.Status = "completed"
	if err := f.repos.Loops.Upsert(ctx, reviewerLoop); err != nil {
		t.Fatalf("Upsert(settled reviewer loop) error = %v", err)
	}
	createdSettled, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("settled discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(createdSettled) != 0 {
		t.Fatalf("settled reviewer loop created %d loops, want 0", len(createdSettled))
	}
}

// TestTrustedPRFlowReReviewsWhenHeadAdvanced pins that the flow's own step
// child does not count as cross-lane ownership once its published review no
// longer covers the current head: after a new author push the trusted flow
// must review again instead of staying blocked forever by the stale child.
func TestTrustedPRFlowReReviewsWhenHeadAdvanced(t *testing.T) {
	ctx := context.Background()
	f := newFlowLaneFixture(t)
	doc := flow.Flow{
		Name:    "trusted-review",
		Trigger: flow.Trigger{PRAuthor: []string{"WhollyMindless"}, Repo: "acme/scratch"},
		Dir:     f.dir,
		Steps: []flow.Step{
			{ID: "review", Role: "reviewer", Prompt: "prompts/reviewer.md", Model: "evo/nemochonk#low"},
		},
	}
	lister := &fakeFlowPRLister{prs: []githubinfra.PullRequestSummary{
		{Number: 41, Title: "feat: advanced", Author: "WhollyMindless", State: "OPEN", HeadSHA: "bbb222"},
	}}
	input := defaultSchedulerTickInput{
		Repos: f.repos,
		Now:   func() time.Time { return time.Date(2026, time.December, 26, 1, 0, 0, 0, time.UTC) },
	}
	flowLoop := storage.LoopRecord{
		ID:           "loop_flow_41",
		Seq:          1,
		ProjectID:    f.project.ID,
		Type:         "flow",
		TargetType:   "pull_request",
		Status:       "completed",
		Repo:         stringPtr("acme/scratch"),
		PRNumber:     int64Ptr(41),
		TargetID:     stringPtr("pr:acme/scratch:41"),
		MetadataJSON: stringPtr(`{"headSha":"aaa111","flow":"trusted-review","flowOutcome":"approved"}`),
	}
	childLoop := storage.LoopRecord{
		ID:           "loop_child_41",
		Seq:          2,
		ProjectID:    f.project.ID,
		Type:         "reviewer",
		TargetType:   "pull_request",
		Status:       "completed",
		Repo:         stringPtr("acme/scratch"),
		PRNumber:     int64Ptr(41),
		TargetID:     stringPtr("pr:acme/scratch:41"),
		MetadataJSON: stringPtr(`{"flowStep":"review","seat":"reviewer","lastPublishedHeadSha":"aaa111"}`),
	}
	for _, loop := range []storage.LoopRecord{flowLoop, childLoop} {
		if err := f.repos.Loops.Upsert(ctx, loop); err != nil {
			t.Fatalf("Upsert(%s) error = %v", loop.ID, err)
		}
	}
	created, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(created) != 1 {
		t.Fatalf("created %d loops, want 1 (head advanced past the child's published head)", len(created))
	}
}

// TestTrustedPRFlowSkipsWhenChildPublishedCurrentHead pins the precedence:
// the step child's published head is the review authority, so when the flow
// loop settled on an older head but the child published the current head, the
// PR is already reviewed and must not be re-reviewed.
func TestTrustedPRFlowSkipsWhenChildPublishedCurrentHead(t *testing.T) {
	ctx := context.Background()
	f := newFlowLaneFixture(t)
	doc := flow.Flow{
		Name:    "trusted-review",
		Trigger: flow.Trigger{PRAuthor: []string{"WhollyMindless"}, Repo: "acme/scratch"},
		Dir:     f.dir,
		Steps: []flow.Step{
			{ID: "review", Role: "reviewer", Prompt: "prompts/reviewer.md", Model: "evo/nemochonk#low"},
		},
	}
	lister := &fakeFlowPRLister{prs: []githubinfra.PullRequestSummary{
		{Number: 42, Title: "feat: reviewed", Author: "WhollyMindless", State: "OPEN", HeadSHA: "bbb222"},
	}}
	input := defaultSchedulerTickInput{
		Repos: f.repos,
		Now:   func() time.Time { return time.Date(2026, time.December, 26, 1, 0, 0, 0, time.UTC) },
	}
	flowLoop := storage.LoopRecord{
		ID:           "loop_flow_42",
		Seq:          1,
		ProjectID:    f.project.ID,
		Type:         "flow",
		TargetType:   "pull_request",
		Status:       "completed",
		Repo:         stringPtr("acme/scratch"),
		PRNumber:     int64Ptr(42),
		TargetID:     stringPtr("pr:acme/scratch:42"),
		MetadataJSON: stringPtr(`{"headSha":"aaa111","flow":"trusted-review","flowOutcome":"approved"}`),
	}
	childLoop := storage.LoopRecord{
		ID:           "loop_child_42",
		Seq:          2,
		ProjectID:    f.project.ID,
		Type:         "reviewer",
		TargetType:   "pull_request",
		Status:       "completed",
		Repo:         stringPtr("acme/scratch"),
		PRNumber:     int64Ptr(42),
		TargetID:     stringPtr("pr:acme/scratch:42"),
		MetadataJSON: stringPtr(`{"flowStep":"review","seat":"reviewer","lastPublishedHeadSha":"bbb222"}`),
	}
	for _, loop := range []storage.LoopRecord{flowLoop, childLoop} {
		if err := f.repos.Loops.Upsert(ctx, loop); err != nil {
			t.Fatalf("Upsert(%s) error = %v", loop.ID, err)
		}
	}
	created, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(created) != 0 {
		t.Fatalf("created %d loops, want 0 (child published the current head)", len(created))
	}
}

// TestExternalChangesRequestedAfter pins the mid-review external-review
// override: an outside CHANGES_REQUESTED submitted after our reviewer
// started routes the flow to the fixer; stale, bot, and approve reviews
// do not.
func TestExternalChangesRequestedAfter(t *testing.T) {
	cutoff := time.Date(2026, time.December, 23, 20, 0, 0, 0, time.UTC)
	review := func(author any, state, at string) map[string]any {
		return map[string]any{"author": author, "state": state, "submittedAt": at}
	}
	cases := []struct {
		name    string
		reviews []map[string]any
		want    string
	}{
		{name: "outside changes after cutoff", reviews: []map[string]any{review(map[string]any{"login": "WhollyMindless"}, "CHANGES_REQUESTED", "2026-12-23T20:05:00Z")}, want: "WhollyMindless"},
		{name: "outside changes before cutoff ignored", reviews: []map[string]any{review(map[string]any{"login": "WhollyMindless"}, "CHANGES_REQUESTED", "2026-12-23T19:55:00Z")}, want: ""},
		{name: "looper bot changes ignored", reviews: []map[string]any{review(map[string]any{"login": "ocsi-reviewer"}, "CHANGES_REQUESTED", "2026-12-23T20:05:00Z")}, want: ""},
		{name: "outside approve ignored", reviews: []map[string]any{review(map[string]any{"login": "WhollyMindless"}, "APPROVED", "2026-12-23T20:05:00Z")}, want: ""},
		{name: "string author shape", reviews: []map[string]any{review("WhollyMindless", "CHANGES_REQUESTED", "2026-12-23T20:05:00Z")}, want: "WhollyMindless"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, found := externalChangesRequestedAfter(tc.reviews, cutoff)
			wantFound := tc.want != ""
			if found != wantFound || got != tc.want {
				t.Errorf("externalChangesRequestedAfter() = (%q, %v), want (%q, %v)", got, found, tc.want, wantFound)
			}
		})
	}
}

func TestDeriveFlowStepOutcomeReviewerMapsGitHubEvents(t *testing.T) {
	t.Parallel()
	step := flow.Step{Role: "reviewer"}
	if got := step.ExecutionRole(); got != "reviewer" {
		t.Fatalf("ExecutionRole() = %q, want reviewer", got)
	}
	childWithEvent := func(event string) storage.LoopRecord {
		meta := `{"lastReviewEvent":"` + event + `"}`
		return storage.LoopRecord{MetadataJSON: &meta}
	}
	for _, tc := range []struct {
		event string
		want  string
	}{
		{"REQUEST_CHANGES", flow.OutcomeChangesRequested},
		{"APPROVE", flow.OutcomeApproved},
		{"COMMENT", flow.OutcomeCompleted},
		{"AGENT_NATIVE", flow.OutcomeCompleted},
	} {
		if got := deriveFlowStepOutcome(childWithEvent(tc.event), step, nil); got != tc.want {
			t.Fatalf("deriveFlowStepOutcome(lastReviewEvent=%q) = %q, want %q", tc.event, got, tc.want)
		}
	}
}

func TestTrustedPRFlowSkipsMergeLabeledPR(t *testing.T) {
	ctx := context.Background()
	f := newFlowLaneFixture(t)
	doc := flow.Flow{
		Name:    "trusted-review",
		Trigger: flow.Trigger{PRAuthor: []string{"WhollyMindless"}, Repo: "acme/scratch"},
		Dir:     f.dir,
		Steps: []flow.Step{
			{ID: "review", Role: "reviewer", Prompt: "prompts/reviewer.md", Model: "evo/nemochonk#low"},
		},
	}
	lister := &fakeFlowPRLister{prs: []githubinfra.PullRequestSummary{
		{Number: 41, Title: "feat: merge-bound", Author: "WhollyMindless", State: "OPEN", HeadSHA: "bbb222", Labels: []string{"looper:merge"}},
	}}
	input := defaultSchedulerTickInput{
		Repos: f.repos,
		Now:   func() time.Time { return time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC) },
	}
	input.Config = &config.Config{}
	input.Config.Roles.Coordinator.MergeQueue.Label = "looper:merge"
	created, err := discoverTrustedPRFlowsForDocument(ctx, input, f.project, "acme/scratch", doc, f.dir, lister)
	if err != nil {
		t.Fatalf("discoverTrustedPRFlowsForDocument() error = %v", err)
	}
	if len(created) != 0 {
		t.Fatalf("created %d loops, want 0 (merge-bound PR 41)", len(created))
	}
}
