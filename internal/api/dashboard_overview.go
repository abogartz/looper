package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/coordinator/mergequeue"
	"github.com/nexu-io/looper/internal/eventlog"
	githubinfra "github.com/nexu-io/looper/internal/infra/github"
	pkgapi "github.com/nexu-io/looper/pkg/api"
)

// --- Dashboard timeseries (busy minutes by role) ---

const timeseriesPoints = 20

// dashboardCanonicalRoles is the seat/role roster shown in the timeseries
// legend even when a role had no runs in the selected window.
var dashboardCanonicalRoles = []struct {
	label string
	role  string
}{
	{"reviewer", "reviewer"},
	{"fixer", "fixer"},
	{"triager", "planner"},
	{"architect", "planner"},
	{"worker", "worker"},
	{"planner", "planner"},
}

var timeseriesWindows = map[string]time.Duration{
	"30m": 30 * time.Minute,
	"1h":  time.Hour,
	"6h":  6 * time.Hour,
	"24h": 24 * time.Hour,
}

type timeseriesPoint struct {
	Ts          string  `json:"ts"`
	BusyMinutes float64 `json:"busyMinutes"`
	Runs        int64   `json:"runs"`
}

type timeseriesSeries struct {
	Key          string            `json:"key"`
	Label        string            `json:"label"`
	Role         string            `json:"role"`
	TotalMinutes float64           `json:"totalMinutes"`
	Points       []timeseriesPoint `json:"points"`
}

type timeseriesResponse struct {
	Window        string             `json:"window"`
	From          string             `json:"from"`
	To            string             `json:"to"`
	BucketSeconds int64              `json:"bucketSeconds"`
	Series        []timeseriesSeries `json:"series"`
}

// buildDashboardTimeseriesResponse buckets run durations into busy-minutes
// per role (loop seat when the loop metadata carries one, else loop type).
// A run contributes the overlap of [startedAt, endedAt] with each bucket;
// still-running runs contribute up to now. Failed/interrupted runs count:
// their time was still spent.
func (h *Handler) buildDashboardTimeseriesResponse(r *http.Request) (timeseriesResponse, error) {
	if r.Method != http.MethodGet {
		return timeseriesResponse{}, apiError{code: pkgapi.ErrorCodeMethodNotAllowed, status: http.StatusMethodNotAllowed, message: "Unsupported method for " + apiBasePath + "/dashboard/timeseries"}
	}
	window := strings.TrimSpace(r.URL.Query().Get("window"))
	if window == "" {
		window = "1h"
	}
	duration, ok := timeseriesWindows[window]
	if !ok {
		return timeseriesResponse{}, apiError{code: pkgapi.ErrorCodeValidationFailed, status: http.StatusBadRequest, message: "window must be one of 30m, 1h, 6h, 24h"}
	}
	projectID := strings.TrimSpace(r.URL.Query().Get("projectId"))

	if h.context.Runtime == nil {
		return timeseriesResponse{}, apiError{code: pkgapi.ErrorCodeInternalError, status: http.StatusInternalServerError, message: "Storage is not configured"}
	}
	services := h.context.Runtime.Services()
	if services.Repositories == nil || services.Repositories.Runs == nil {
		return timeseriesResponse{}, apiError{code: pkgapi.ErrorCodeInternalError, status: http.StatusInternalServerError, message: "Storage is not configured"}
	}

	now := h.now().UTC()
	from := now.Add(-duration)
	bucketDur := duration / timeseriesPoints
	// Look back a day past the window so runs that started before the
	// window but overlap it (long reviewer/fixer runs) are included.
	sinceISO := eventlog.FormatJavaScriptISOString(from.Add(-24 * time.Hour))
	records, err := services.Repositories.Runs.ListTimingsSince(r.Context(), sinceISO)
	if err != nil {
		return timeseriesResponse{}, apiError{code: pkgapi.ErrorCodeInternalError, status: http.StatusInternalServerError, message: err.Error()}
	}

	type accumulator struct {
		label   string
		role    string
		minutes []float64
		runs    []int64
	}
	byLabel := map[string]*accumulator{}
	order := []string{}

	for _, record := range records {
		if projectID != "" && record.ProjectID != projectID {
			continue
		}
		start, err := parseDashboardTime(record.StartedAt)
		if err != nil {
			continue
		}
		end := now
		if record.EndedAt != nil && strings.TrimSpace(*record.EndedAt) != "" {
			parsed, err := parseDashboardTime(*record.EndedAt)
			if err != nil {
				continue
			}
			end = parsed
		}
		if end.After(now) {
			end = now
		}
		segStart := maxDashboardTime(start, from)
		segEnd := minDashboardTime(end, now)
		if !segEnd.After(segStart) {
			continue
		}
		label := dashboardRunLabel(record.LoopType, record.MetadataJSON)
		acc, seen := byLabel[label]
		if !seen {
			acc = &accumulator{label: label, role: record.LoopType, minutes: make([]float64, timeseriesPoints), runs: make([]int64, timeseriesPoints)}
			byLabel[label] = acc
			order = append(order, label)
		}
		firstBucket := int(segStart.Sub(from) / bucketDur)
		lastBucket := int(segEnd.Sub(from) / bucketDur)
		if segEnd.Equal(from.Add(time.Duration(lastBucket+1)*bucketDur)) && lastBucket > firstBucket {
			// A run ending exactly on a boundary belongs to the earlier bucket only.
			lastBucket--
		}
		for b := firstBucket; b <= lastBucket && b < timeseriesPoints; b++ {
			if b < 0 {
				continue
			}
			bucketStart := from.Add(time.Duration(b) * bucketDur)
			bucketEnd := bucketStart.Add(bucketDur)
			overlapStart := maxDashboardTime(segStart, bucketStart)
			overlapEnd := minDashboardTime(segEnd, bucketEnd)
			if overlapEnd.After(overlapStart) {
				acc.minutes[b] += overlapEnd.Sub(overlapStart).Minutes()
				acc.runs[b]++
			}
		}
	}

	series := make([]timeseriesSeries, 0, len(byLabel))
	for _, label := range order {
		acc := byLabel[label]
		points := make([]timeseriesPoint, timeseriesPoints)
		total := 0.0
		for i := 0; i < timeseriesPoints; i++ {
			minutes := math.Round(acc.minutes[i]*10) / 10
			total += acc.minutes[i]
			points[i] = timeseriesPoint{
				Ts:          eventlog.FormatJavaScriptISOString(from.Add(time.Duration(i) * bucketDur)),
				BusyMinutes: minutes,
				Runs:        acc.runs[i],
			}
		}
		series = append(series, timeseriesSeries{
			Key:          label,
			Label:        label,
			Role:         acc.role,
			TotalMinutes: math.Round(total*10) / 10,
			Points:       points,
		})
	}
	sort.Slice(series, func(i, j int) bool {
		if series[i].TotalMinutes != series[j].TotalMinutes {
			return series[i].TotalMinutes > series[j].TotalMinutes
		}
		return series[i].Key < series[j].Key
	})

	// Roles with no runs in the window still appear as zero series so the
	// dashboard legend shows the full roster instead of only whichever
	// role happened to run recently (today that is usually reviewer only).
	for _, canonical := range dashboardCanonicalRoles {
		label := canonical.label
		found := false
		for _, existing := range series {
			if existing.Label == label {
				found = true
				break
			}
		}
		if found {
			continue
		}
		points := make([]timeseriesPoint, timeseriesPoints)
		for i := range points {
			points[i] = timeseriesPoint{
				Ts: eventlog.FormatJavaScriptISOString(from.Add(time.Duration(i) * bucketDur)),
			}
		}
		series = append(series, timeseriesSeries{
			Key:          label,
			Label:        label,
			Role:         canonical.role,
			TotalMinutes: 0,
			Points:       points,
		})
	}

	return timeseriesResponse{
		Window:        window,
		From:          eventlog.FormatJavaScriptISOString(from),
		To:            eventlog.FormatJavaScriptISOString(now),
		BucketSeconds: int64(bucketDur.Seconds()),
		Series:        series,
	}, nil
}

// dashboardRunLabel prefers the seat recorded on flow-child loops
// (triager/architect/fixer/reviewer) and falls back to the loop type.
func dashboardRunLabel(loopType string, metadataJSON *string) string {
	if metadataJSON != nil && strings.TrimSpace(*metadataJSON) != "" {
		meta := map[string]any{}
		if err := json.Unmarshal([]byte(*metadataJSON), &meta); err == nil {
			if v, ok := meta["seat"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	if strings.TrimSpace(loopType) != "" {
		return strings.TrimSpace(loopType)
	}
	return "unknown"
}

func parseDashboardTime(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed.UTC(), nil
	}
	return time.Parse(javaScriptISOString, value)
}

func maxDashboardTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minDashboardTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// --- Dashboard merge queue ---

// The authority for merge-queue state is GitHub itself: the configured
// label admits a PR and the looper:mergequeue marker comment carries the
// phase. This endpoint is read-only display of that state; it never runs
// Classify and never mutates GitHub. Results are cached for
// mergeQueueCacheTTL because a fresh read costs several gh calls per PR.
const mergeQueueCacheTTL = 60 * time.Second

type mergeQueueGitHubGateway interface {
	ListLabeledPullRequests(ctx context.Context, input githubinfra.ListOpenPullRequestsInput) ([]githubinfra.PullRequestSummary, error)
	ViewPullRequest(ctx context.Context, input githubinfra.ViewPullRequestInput) (githubinfra.PullRequestDetail, error)
	ListIssueComments(ctx context.Context, input githubinfra.ViewIssueInput) ([]githubinfra.CommentInfo, error)
	ListPullRequestCheckRuns(ctx context.Context, input githubinfra.PullRequestCheckRunsInput) (githubinfra.PullRequestCheckRuns, error)
}

type mergeQueueRequiredCheck struct {
	Name  string `json:"name"`
	State string `json:"state"` // success | failure | pending | missing
}

type mergeQueueItemView struct {
	ProjectID      string                    `json:"projectId"`
	Repo           string                    `json:"repo"`
	PRNumber       int64                     `json:"prNumber"`
	URL            string                    `json:"url,omitempty"`
	Title          string                    `json:"title"`
	State          string                    `json:"state"`
	Phase          string                    `json:"phase"`
	Halted         bool                      `json:"halted,omitempty"`
	Reason         string                    `json:"reason,omitempty"`
	Draft          bool                      `json:"draft,omitempty"`
	ReviewDecision string                    `json:"reviewDecision,omitempty"`
	HasConflicts   bool                      `json:"hasConflicts,omitempty"`
	ChecksState    string                    `json:"checksState"` // green | red | pending | unknown
	ChecksTotal    int                       `json:"checksTotal"`
	ChecksPassed   int                       `json:"checksPassed"`
	ChecksFailed   int                       `json:"checksFailed"`
	ChecksPending  int                       `json:"checksPending"`
	RequiredChecks []mergeQueueRequiredCheck `json:"requiredChecks,omitempty"`
	Reruns         int                       `json:"reruns"`
	HeadSHA        string                    `json:"headSha,omitempty"`
	MergedSHA      string                    `json:"mergedSha,omitempty"`
	SettlingAt     string                    `json:"settlingAt,omitempty"`
	UpdatedAt      string                    `json:"updatedAt,omitempty"`
}

type mergeQueueProjectError struct {
	ProjectID string `json:"projectId"`
	PRNumber  int64  `json:"prNumber,omitempty"`
	Message   string `json:"message"`
}

type mergeQueueResponse struct {
	Enabled         bool                     `json:"enabled"`
	FetchedAt       string                   `json:"fetchedAt"`
	CacheTTLSeconds int                      `json:"cacheTtlSeconds"`
	Stale           bool                     `json:"stale,omitempty"`
	Items           []mergeQueueItemView     `json:"items"`
	Errors          []mergeQueueProjectError `json:"errors"`
}

func (h *Handler) buildMergeQueueResponse(ctx context.Context) (mergeQueueResponse, error) {
	// ServeHTTP copies the Handler per request, so the cache state is a
	// shared pointer. Literal-constructed handlers get a throwaway state.
	cache := h.mergeQueueCache
	if cache == nil {
		cache = &mergeQueueCacheState{}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()

	now := h.now().UTC()
	if cached := cache.resp; cached != nil && now.Sub(cache.at) < mergeQueueCacheTTL {
		return *cached, nil
	}

	fetched, anySucceeded, err := h.fetchMergeQueue(ctx, now)
	if err != nil {
		return mergeQueueResponse{}, err
	}

	// If every project failed, keep serving the last good snapshot as
	// stale instead of replacing it with an empty error-only view.
	if !anySucceeded && cache.resp != nil && len(cache.resp.Items) > 0 {
		stale := *cache.resp
		stale.Stale = true
		stale.Errors = fetched.Errors
		return stale, nil
	}

	cache.resp = &fetched
	cache.at = now
	return fetched, nil
}

// isTransientCancelError reports whether err is a context cancellation —
// typically a daemon shutdown or sweep timeout cutting work short. The next
// sweep retries the same work, so such errors are transient noise rather
// than standing failures worth an operator's attention.
func isTransientCancelError(err error) bool {
	return errors.Is(err, context.Canceled)
}

func (h *Handler) mergeQueueGateway() mergeQueueGitHubGateway {
	if h.mergeQueueGitHub != nil {
		return h.mergeQueueGitHub
	}
	ghPath := ""
	if path := h.effectiveConfig().Tools.GHPath; path != nil {
		ghPath = *path
	}
	return githubinfra.New(githubinfra.Options{GHPath: ghPath, Now: h.now})
}

func (h *Handler) fetchMergeQueue(ctx context.Context, now time.Time) (mergeQueueResponse, bool, error) {
	cfg := h.effectiveConfig()
	gateway := h.mergeQueueGateway()
	response := mergeQueueResponse{
		Enabled:         false,
		FetchedAt:       eventlog.FormatJavaScriptISOString(now),
		CacheTTLSeconds: int(mergeQueueCacheTTL.Seconds()),
		Items:           []mergeQueueItemView{},
		Errors:          []mergeQueueProjectError{},
	}
	anySucceeded := false

	for _, project := range cfg.Projects {
		repo := strings.TrimSpace(project.Repo)
		if repo == "" {
			continue
		}
		roles := config.ProjectRoleConfigs(cfg, project.ID)
		mq := roles.Coordinator.MergeQueue
		if !mq.Enabled {
			continue
		}
		response.Enabled = true
		label := strings.TrimSpace(mq.Label)
		if label == "" {
			label = "looper:merge"
		}

		summaries, err := gateway.ListLabeledPullRequests(ctx, githubinfra.ListOpenPullRequestsInput{
			Repo: repo, CWD: project.RepoPath, Label: label, Limit: 50,
		})
		if err != nil {
			// Cancellation means the sweep was cut short (shutdown, timeout);
			// the next sweep retries the same work, so it is noise, not a
			// standing failure to show the operator.
			if !isTransientCancelError(err) {
				response.Errors = append(response.Errors, mergeQueueProjectError{ProjectID: project.ID, Message: err.Error()})
			}
			continue
		}
		anySucceeded = true

		items, itemErrors := h.fetchMergeQueueItems(ctx, gateway, project.ID, repo, project.RepoPath, mq, summaries)
		response.Items = append(response.Items, items...)
		response.Errors = append(response.Errors, itemErrors...)
	}

	sort.SliceStable(response.Items, func(i, j int) bool {
		ri, rj := mergeQueuePhaseRank(response.Items[i].Phase), mergeQueuePhaseRank(response.Items[j].Phase)
		if ri != rj {
			return ri < rj
		}
		if response.Items[i].ProjectID != response.Items[j].ProjectID {
			return response.Items[i].ProjectID < response.Items[j].ProjectID
		}
		return response.Items[i].PRNumber < response.Items[j].PRNumber
	})
	if !response.Enabled {
		anySucceeded = true // nothing to fetch; result is cacheable
	}
	return response, anySucceeded, nil
}

func mergeQueuePhaseRank(phase string) int {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "settling":
		return 0
	case "checking":
		return 1
	case "queued":
		return 2
	case "halted":
		return 3
	case "dropped":
		return 4
	case "done":
		return 5
	default:
		return 6
	}
}

func (h *Handler) fetchMergeQueueItems(
	ctx context.Context,
	gateway mergeQueueGitHubGateway,
	projectID, repo, cwd string,
	mq config.CoordinatorMergeQueueConfig,
	summaries []githubinfra.PullRequestSummary,
) ([]mergeQueueItemView, []mergeQueueProjectError) {
	var mu sync.Mutex
	items := make([]mergeQueueItemView, 0, len(summaries))
	errs := []mergeQueueProjectError{}

	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for _, summary := range summaries {
		wg.Add(1)
		go func(summary githubinfra.PullRequestSummary) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			detail, err := gateway.ViewPullRequest(ctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: summary.Number, CWD: cwd})
			if err != nil {
				if !isTransientCancelError(err) {
					mu.Lock()
					errs = append(errs, mergeQueueProjectError{ProjectID: projectID, PRNumber: summary.Number, Message: err.Error()})
					mu.Unlock()
				}
				return
			}

			phase := "queued"
			var marker *mergequeue.Marker
			if comments, err := gateway.ListIssueComments(ctx, githubinfra.ViewIssueInput{Repo: repo, IssueNumber: summary.Number, CWD: cwd}); err == nil {
				// Latest marker wins, mirroring the coordinator runner.
				for i := len(comments) - 1; i >= 0; i-- {
					if m, ok := mergequeue.ParseMarkerBody(comments[i].Body); ok {
						copied := m
						marker = &copied
						break
					}
				}
			}
			halted := false
			reason := ""
			reruns := 0
			settlingAt := ""
			mergedSHA := ""
			if marker != nil {
				phase = string(marker.Phase)
				if phase == "" {
					phase = "queued"
				}
				reruns = marker.Reruns
				settlingAt = marker.SettlingAt
				mergedSHA = marker.MergedSHA
				if strings.TrimSpace(marker.Reason) != "" {
					halted = true
					reason = marker.Reason
					phase = "halted"
				}
			}

			view := mergeQueueItemView{
				ProjectID:      projectID,
				Repo:           repo,
				PRNumber:       detail.Number,
				URL:            detail.URL,
				Title:          detail.Title,
				State:          detail.State,
				Phase:          phase,
				Halted:         halted,
				Reason:         reason,
				Draft:          detail.IsDraft,
				ReviewDecision: detail.ReviewDecision,
				HasConflicts:   detail.HasConflicts,
				ChecksState:    "unknown",
				Reruns:         reruns,
				HeadSHA:        detail.HeadSHA,
				MergedSHA:      mergedSHA,
				SettlingAt:     settlingAt,
				UpdatedAt:      detail.UpdatedAt,
			}

			if detail.HeadSHA != "" {
				if runs, err := gateway.ListPullRequestCheckRuns(ctx, githubinfra.PullRequestCheckRunsInput{Repo: repo, Ref: detail.HeadSHA, CWD: cwd}); err == nil {
					applyMergeQueueChecks(&view, runs, mq.RequiredChecks)
				}
			}

			mu.Lock()
			items = append(items, view)
			mu.Unlock()
		}(summary)
	}
	wg.Wait()
	return items, errs
}

// applyMergeQueueChecks summarizes check runs for display. State follows the
// same required-check semantics as mergequeue.Classify (green/red/pending
// over the required set; a missing required check is pending).
func applyMergeQueueChecks(view *mergeQueueItemView, runs githubinfra.PullRequestCheckRuns, required []string) {
	stateByName := map[string]string{}
	add := func(name, state string) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			return
		}
		if current, exists := stateByName[key]; exists && current == "failure" {
			// A failed run stays the headline state for that name.
			return
		}
		stateByName[key] = state
	}
	for _, run := range runs.CheckRuns {
		state := "pending"
		if strings.EqualFold(run.Status, "completed") {
			switch strings.ToLower(strings.TrimSpace(run.Conclusion)) {
			case "success", "neutral", "skipped":
				state = "success"
			default:
				state = "failure"
			}
		}
		add(run.Name, state)
	}
	for _, status := range runs.Statuses {
		state := "pending"
		switch strings.ToLower(strings.TrimSpace(status.State)) {
		case "success":
			state = "success"
		case "failure", "error":
			state = "failure"
		}
		add(status.Context, state)
	}

	view.ChecksTotal = len(stateByName)
	evaluate := func(names []string) string {
		if len(names) == 0 {
			return "pending"
		}
		state := "green"
		for _, name := range names {
			switch stateByName[strings.ToLower(strings.TrimSpace(name))] {
			case "success":
			case "failure":
				state = "red"
			default:
				state = "pending"
			}
		}
		return state
	}

	requiredNames := make([]string, 0, len(required))
	for _, name := range required {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		requiredNames = append(requiredNames, name)
		state, ok := stateByName[strings.ToLower(name)]
		if !ok {
			state = "missing"
		}
		view.RequiredChecks = append(view.RequiredChecks, mergeQueueRequiredCheck{Name: name, State: state})
	}

	if len(requiredNames) > 0 {
		view.ChecksState = evaluate(requiredNames)
	} else {
		allNames := make([]string, 0, len(stateByName))
		for name := range stateByName {
			allNames = append(allNames, name)
		}
		if len(allNames) == 0 {
			view.ChecksState = "pending"
		} else {
			view.ChecksState = evaluate(allNames)
		}
	}

	for _, state := range stateByName {
		switch state {
		case "success":
			view.ChecksPassed++
		case "failure":
			view.ChecksFailed++
		default:
			view.ChecksPending++
		}
	}
}
