package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/coordinator/mergequeue"
	githubinfra "github.com/nexu-io/looper/internal/infra/github"
	looperdruntime "github.com/nexu-io/looper/internal/runtime"
	"github.com/nexu-io/looper/internal/storage"
)

func seedDashboardTimeseriesData(t *testing.T, fixture testFixture) {
	t.Helper()
	ctx := context.Background()
	repos := fixture.runtime.Services().Repositories
	nowISO := "2026-04-11T12:00:00.000Z"
	projectID := "project_1"

	if err := repos.Projects.Upsert(ctx, storage.ProjectRecord{
		ID: projectID, Name: "Looper", RepoPath: "/tmp/repos/looper",
		CreatedAt: nowISO, UpdatedAt: nowISO,
	}); err != nil {
		t.Fatalf("Projects.Upsert() error = %v", err)
	}

	triageMeta := `{"seat":"triager","flowStep":"triage"}`
	loops := []storage.LoopRecord{
		{ID: "loop_reviewer", Seq: 1, ProjectID: projectID, Type: "reviewer", TargetType: "pull_request", Repo: stringPtr("acme/looper"), PRNumber: int64Ptr(42), Status: "completed", CreatedAt: nowISO, UpdatedAt: nowISO},
		{ID: "loop_planner", Seq: 2, ProjectID: projectID, Type: "planner", TargetType: "pull_request", Repo: stringPtr("acme/looper"), PRNumber: int64Ptr(43), Status: "completed", MetadataJSON: &triageMeta, CreatedAt: nowISO, UpdatedAt: nowISO},
		{ID: "loop_other", Seq: 3, ProjectID: "project_2", Type: "fixer", TargetType: "pull_request", Repo: stringPtr("acme/looper"), PRNumber: int64Ptr(44), Status: "completed", CreatedAt: nowISO, UpdatedAt: nowISO},
	}
	// project_2 loop needs its project row for the FK on loops.project_id.
	if err := repos.Projects.Upsert(ctx, storage.ProjectRecord{
		ID: "project_2", Name: "Other", RepoPath: "/tmp/repos/other",
		CreatedAt: nowISO, UpdatedAt: nowISO,
	}); err != nil {
		t.Fatalf("Projects.Upsert(project_2) error = %v", err)
	}
	for _, loop := range loops {
		if err := repos.Loops.Upsert(ctx, loop); err != nil {
			t.Fatalf("Loops.Upsert(%s) error = %v", loop.ID, err)
		}
	}

	runs := []storage.RunRecord{
		// 30 busy minutes, finished inside the 1h window.
		{ID: "run_reviewer_done", LoopID: "loop_reviewer", Status: "success", StartedAt: "2026-04-11T11:10:00.000Z", EndedAt: stringPtr("2026-04-11T11:40:00.000Z"), CreatedAt: nowISO, UpdatedAt: nowISO},
		// Still running at fixture now (12:00): contributes 10 busy minutes.
		{ID: "run_reviewer_live", LoopID: "loop_reviewer", Status: "running", StartedAt: "2026-04-11T11:50:00.000Z", CreatedAt: nowISO, UpdatedAt: nowISO},
		// 15 busy minutes under the triager seat, not the planner role.
		{ID: "run_triager", LoopID: "loop_planner", Status: "success", StartedAt: "2026-04-11T11:30:00.000Z", EndedAt: stringPtr("2026-04-11T11:45:00.000Z"), CreatedAt: nowISO, UpdatedAt: nowISO},
		// Outside the 1h window: excluded.
		{ID: "run_old", LoopID: "loop_reviewer", Status: "success", StartedAt: "2026-04-11T09:00:00.000Z", EndedAt: stringPtr("2026-04-11T09:30:00.000Z"), CreatedAt: nowISO, UpdatedAt: nowISO},
		// Other project: excluded when projectId filters.
		{ID: "run_other_project", LoopID: "loop_other", Status: "success", StartedAt: "2026-04-11T11:00:00.000Z", EndedAt: stringPtr("2026-04-11T11:20:00.000Z"), CreatedAt: nowISO, UpdatedAt: nowISO},
	}
	for _, run := range runs {
		if err := repos.Runs.Upsert(ctx, run); err != nil {
			t.Fatalf("Runs.Upsert(%s) error = %v", run.ID, err)
		}
	}
}

func TestDashboardTimeseriesBucketsBusyMinutesBySeat(t *testing.T) {
	fixture := newTestFixture(t)
	seedDashboardTimeseriesData(t, fixture)
	h := NewHandler(Context{Config: fixture.config, Runtime: fixture.runtime, Now: func() time.Time { return fixture.now }})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/timeseries?window=1h&projectId=project_1", nil)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}

	body := parseJSONMap(t, recorder.Body.Bytes())
	data := body["data"].(map[string]any)
	assertEqual(t, data["window"], "1h")
	assertEqual(t, data["bucketSeconds"], float64(180))

	seriesRaw := data["series"].([]any)
	totals := map[string]float64{}
	roles := map[string]any{}
	for _, entry := range seriesRaw {
		series := entry.(map[string]any)
		label := series["label"].(string)
		totals[label] = series["totalMinutes"].(float64)
		roles[label] = series["role"]
		points := series["points"].([]any)
		if len(points) != 20 {
			t.Fatalf("series %s points = %d, want 20", label, len(points))
		}
	}
	// 30m finished + 10m still running.
	assertEqual(t, totals["reviewer"], float64(40))
	assertEqual(t, totals["triager"], float64(15))
	assertEqual(t, roles["triager"], "planner")
	// Roles idle in this window still appear as zero series (project filter
	// excludes the fixer run in project_2, others simply did not run).
	assertEqual(t, totals["fixer"], float64(0))
	assertEqual(t, totals["architect"], float64(0))
	assertEqual(t, totals["worker"], float64(0))
	assertEqual(t, totals["planner"], float64(0))
}

func TestDashboardTimeseriesRejectsUnknownWindow(t *testing.T) {
	fixture := newTestFixture(t)
	h := NewHandler(Context{Config: fixture.config, Runtime: fixture.runtime})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/timeseries?window=7d", nil)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", recorder.Code, recorder.Body.String())
	}
}

type fakeMergeQueueGateway struct {
	mu        sync.Mutex
	listCalls int
	details   map[int64]githubinfra.PullRequestDetail
	comments  map[int64][]githubinfra.CommentInfo
	checkRuns map[string]githubinfra.PullRequestCheckRuns
	listErr   error
	summaries []githubinfra.PullRequestSummary
}

func (f *fakeMergeQueueGateway) ListLabeledPullRequests(_ context.Context, _ githubinfra.ListOpenPullRequestsInput) ([]githubinfra.PullRequestSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.summaries, nil
}

func (f *fakeMergeQueueGateway) ViewPullRequest(_ context.Context, input githubinfra.ViewPullRequestInput) (githubinfra.PullRequestDetail, error) {
	return f.details[input.PRNumber], nil
}

func (f *fakeMergeQueueGateway) ListIssueComments(_ context.Context, input githubinfra.ViewIssueInput) ([]githubinfra.CommentInfo, error) {
	return f.comments[input.IssueNumber], nil
}

func (f *fakeMergeQueueGateway) ListPullRequestCheckRuns(_ context.Context, input githubinfra.PullRequestCheckRunsInput) (githubinfra.PullRequestCheckRuns, error) {
	return f.checkRuns[input.Ref], nil
}

func (f *fakeMergeQueueGateway) listCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

func mergeQueueTestHandler(t *testing.T, gateway mergeQueueGitHubGateway) (*Handler, testFixture) {
	t.Helper()
	// ServeHTTP replaces the handler config with the runtime config, so the
	// merge-queue settings must land on the runtime's own config.
	fixture := newTestFixture(t, func(options *looperdruntime.Options) {
		options.Config.Projects = []config.ProjectRefConfig{
			{ID: "project_1", Name: "Looper", Repo: "acme/looper", RepoPath: options.Config.Daemon.WorkingDirectory},
		}
		options.Config.Roles.Coordinator.MergeQueue.Enabled = true
		options.Config.Roles.Coordinator.MergeQueue.Label = "looper:merge"
		options.Config.Roles.Coordinator.MergeQueue.RequiredChecks = []string{"test"}
	})

	h := NewHandler(Context{Config: fixture.config, Runtime: fixture.runtime, Now: func() time.Time { return fixture.now }})
	h.mergeQueueGitHub = gateway
	return h, fixture
}

func TestDashboardMergeQueueReadsLabelMarkerAndChecks(t *testing.T) {
	markerPayload, err := json.Marshal(mergequeue.Marker{PRNumber: 7, HeadSHA: "abc", Phase: mergequeue.PhaseChecking, Reruns: 1})
	if err != nil {
		t.Fatalf("Marshal marker error = %v", err)
	}
	gateway := &fakeMergeQueueGateway{
		summaries: []githubinfra.PullRequestSummary{{Number: 9}, {Number: 7}},
		details: map[int64]githubinfra.PullRequestDetail{
			7: {Number: 7, Title: "Checking PR", State: "OPEN", HeadSHA: "abc", ReviewDecision: "APPROVED", URL: "https://github.com/acme/looper/pull/7"},
			9: {Number: 9, Title: "Queued PR", State: "OPEN", HeadSHA: "def", ReviewDecision: "REVIEW_REQUIRED", URL: "https://github.com/acme/looper/pull/9"},
		},
		comments: map[int64][]githubinfra.CommentInfo{
			7: {{ID: 1, Body: mergequeue.FormatMarkerBody(markerPayload)}},
		},
		checkRuns: map[string]githubinfra.PullRequestCheckRuns{
			"abc": {CheckRuns: []githubinfra.PullRequestCheckRun{
				{Name: "test", Status: "completed", Conclusion: "success"},
				{Name: "lint", Status: "completed", Conclusion: "success"},
			}},
			"def": {CheckRuns: []githubinfra.PullRequestCheckRun{
				{Name: "test", Status: "in_progress", Conclusion: ""},
			}},
		},
	}
	h, _ := mergeQueueTestHandler(t, gateway)

	for call := 0; call < 2; call++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/merge-queue", nil)
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK {
			t.Fatalf("call %d status = %d, want 200; body=%s", call, recorder.Code, recorder.Body.String())
		}
		body := parseJSONMap(t, recorder.Body.Bytes())
		data := body["data"].(map[string]any)
		assertEqual(t, data["enabled"], true)
		items := data["items"].([]any)
		if len(items) != 2 {
			t.Fatalf("items = %d, want 2; items=%v", len(items), items)
		}
		first := items[0].(map[string]any)
		second := items[1].(map[string]any)
		// Serial order: in-flight checking PR before a fresh queued PR.
		assertEqual(t, first["prNumber"], float64(7))
		assertEqual(t, first["phase"], "checking")
		assertEqual(t, first["checksState"], "green")
		assertEqual(t, second["prNumber"], float64(9))
		assertEqual(t, second["phase"], "queued")
		assertEqual(t, second["checksState"], "pending")
	}

	// Second request must come from the 60s cache, not another gh list.
	assertEqual(t, float64(gateway.listCallCount()), float64(1))
}

func TestDashboardMergeQueueHidesContextCanceledErrors(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/merge-queue", nil)

	canceled := &fakeMergeQueueGateway{listErr: fmt.Errorf("start command: %w", context.Canceled)}
	h, _ := mergeQueueTestHandler(t, canceled)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	data := parseJSONMap(t, recorder.Body.Bytes())["data"].(map[string]any)
	if errs, ok := data["errors"].([]any); !ok || len(errs) != 0 {
		t.Fatalf("errors = %v, want empty for a canceled sweep", data["errors"])
	}

	broken := &fakeMergeQueueGateway{listErr: errors.New("gh exploded")}
	h2, _ := mergeQueueTestHandler(t, broken)
	recorder2 := httptest.NewRecorder()
	h2.ServeHTTP(recorder2, req)
	data2 := parseJSONMap(t, recorder2.Body.Bytes())["data"].(map[string]any)
	if errs, ok := data2["errors"].([]any); !ok || len(errs) != 1 {
		t.Fatalf("errors = %v, want 1 standing failure", data2["errors"])
	}
}

func TestDashboardMergeQueueDisabledSkipsGitHub(t *testing.T) {
	fixture := newTestFixture(t, func(options *looperdruntime.Options) {
		options.Config.Roles.Coordinator.MergeQueue.Enabled = false
	})
	gateway := &fakeMergeQueueGateway{}
	h := NewHandler(Context{Config: fixture.config, Runtime: fixture.runtime, Now: func() time.Time { return fixture.now }})
	h.mergeQueueGitHub = gateway

	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/merge-queue", nil)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	body := parseJSONMap(t, recorder.Body.Bytes())
	data := body["data"].(map[string]any)
	assertEqual(t, data["enabled"], false)
	if items, ok := data["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("items = %v, want empty", data["items"])
	}
	assertEqual(t, float64(gateway.listCallCount()), float64(0))
}
