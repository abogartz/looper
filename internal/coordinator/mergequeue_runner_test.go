package coordinator

import (
	"context"
	"strings"
	"testing"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/coordinator/mergequeue"
	"github.com/nexu-io/looper/internal/diffanchor"
	githubinfra "github.com/nexu-io/looper/internal/infra/github"
)

// The review quality gate rejects top-level review bodies without an exact
// location (file, heading, line). The queue's machine-user approval must
// carry a location or SubmitReview fails and the queue stalls.
func TestMergeQueueApprovalBodyPassesLocationGate(t *testing.T) {
	t.Parallel()
	body := mergeQueueApprovalBody("6f55d655b2dbc34d1818f77d337b9cdeb05dd9b9")
	if !strings.HasPrefix(body, "## ") {
		t.Fatalf("body lost its heading: %q", body)
	}
	result := diffanchor.ValidateTopLevelLocation(body)
	if !result.Valid {
		t.Fatalf("ValidateTopLevelLocation() = %+v, want valid", result)
	}
}

// Live bug: two settling PRs, the later-merged one has the lower number.
// Picking in-flight by number starved the older settling PR forever (#829
// never completed while #790 swept). Settling PRs must go first, oldest
// SettlingAt first.
func TestPickMergeQueueTargetSettlingOldestFirst(t *testing.T) {
	t.Parallel()
	item := func(n int64, phase mergequeue.Phase, settlingAt string) mergeQueueItem {
		it := mergeQueueItem{detail: githubinfra.PullRequestDetail{Number: n}}
		if phase != "" {
			it.marker = &mergequeue.Marker{PRNumber: n, Phase: phase, SettlingAt: settlingAt}
		}
		return it
	}
	// Number order, as the sweep supplies it.
	items := []mergeQueueItem{
		item(790, mergequeue.PhaseSettling, "2026-12-25T02:21:43Z"),
		item(829, mergequeue.PhaseSettling, "2026-12-25T02:07:29Z"),
	}
	got := pickMergeQueueTarget(items)
	if got == nil || got.detail.Number != 829 {
		t.Fatalf("pickMergeQueueTarget() = %v, want 829 (older settling)", got)
	}
	// A checking PR must not jump ahead of a settling one.
	items = []mergeQueueItem{
		item(100, mergequeue.PhaseChecking, ""),
		item(200, mergequeue.PhaseSettling, "2026-12-25T02:07:29Z"),
	}
	if got := pickMergeQueueTarget(items); got == nil || got.detail.Number != 200 {
		t.Fatalf("checking jumped ahead of settling: got %v, want 200", got)
	}
	// Nothing in flight: lowest number queued starts.
	items = []mergeQueueItem{
		item(300, mergequeue.PhaseQueued, ""),
		item(250, "", ""),
	}
	if got := pickMergeQueueTarget(items); got == nil || got.detail.Number != 250 {
		t.Fatalf("queued pick = %v, want 250", got)
	}
	// Done PRs are neither in flight nor queued; a dropped marker with the
	// label back re-enters the queue (retry-on-relabel, #821).
	items = []mergeQueueItem{item(10, mergequeue.PhaseDone, ""), item(11, mergequeue.PhaseDropped, "")}
	if got := pickMergeQueueTarget(items); got == nil || got.detail.Number != 11 {
		t.Fatalf("done/dropped pick = %v, want 11 (dropped re-queued)", got)
	}
}

// A plain drop removed the label and promised retry-on-relabel, so the
// label coming back re-queues it on any head (#821 sat untargeted for
// hours). A conflict kick-back keeps the label and re-enters only on a new
// head; parked on the unchanged head it must not spend the serial slot on
// a guaranteed ActionNone.
func TestPickMergeQueueTargetDroppedRescan(t *testing.T) {
	t.Parallel()
	dropped := func(n int64, reason, markerHead, detailHead string) mergeQueueItem {
		return mergeQueueItem{
			detail: githubinfra.PullRequestDetail{Number: n, HeadSHA: detailHead},
			marker: &mergequeue.Marker{PRNumber: n, Phase: mergequeue.PhaseDropped, Reason: reason, HeadSHA: markerHead},
		}
	}
	items := []mergeQueueItem{dropped(821, "checks red after reruns", "a", "a")}
	if got := pickMergeQueueTarget(items); got == nil || got.detail.Number != 821 {
		t.Fatalf("plain drop not re-queued: %v", got)
	}
	items = []mergeQueueItem{dropped(848, mergequeue.ConflictKickbackReason, "a", "a")}
	if got := pickMergeQueueTarget(items); got != nil {
		t.Fatalf("parked kick-back picked: %v", got)
	}
	items = []mergeQueueItem{dropped(848, mergequeue.ConflictKickbackReason, "a", "b")}
	if got := pickMergeQueueTarget(items); got == nil || got.detail.Number != 848 {
		t.Fatalf("kick-back on new head not re-queued: %v", got)
	}
	items = []mergeQueueItem{
		dropped(848, mergequeue.ConflictKickbackReason, "a", "a"),
		{detail: githubinfra.PullRequestDetail{Number: 849}},
	}
	if got := pickMergeQueueTarget(items); got == nil || got.detail.Number != 849 {
		t.Fatalf("parked kick-back blocked the queue: got %v, want 849", got)
	}
}

func TestFindMergeQueueMarkerReadsInlineAndLegacyBodies(t *testing.T) {
	t.Parallel()
	payload := []byte(`{"prNumber":42,"headSha":"abc","phase":"checking"}`)
	comments := []githubinfra.CommentInfo{
		{ID: 1, Body: "unrelated"},
		{ID: 2, Body: mergequeue.MarkerStamp + "\n" + string(payload)},
		{ID: 3, Body: mergequeue.FormatMarkerBody(payload)},
	}
	m, c := findMergeQueueMarker(comments)
	if m == nil || c == nil || c.ID != 3 || m.PRNumber != 42 {
		t.Fatalf("findMergeQueueMarker = (%v, %v), want the newest inline marker", m, c)
	}
	legacyOnly := []githubinfra.CommentInfo{{ID: 7, Body: mergequeue.MarkerStamp + "\n" + `{"prNumber":7,"phase":"queued"}`}}
	m2, c2 := findMergeQueueMarker(legacyOnly)
	if m2 == nil || c2 == nil || c2.ID != 7 || m2.PRNumber != 7 {
		t.Fatalf("findMergeQueueMarker(legacy) = (%v, %v), want legacy marker", m2, c2)
	}
}

func mergeQueueTestConfig() config.CoordinatorMergeQueueConfig {
	return config.CoordinatorMergeQueueConfig{
		Enabled:        true,
		Label:          "looper:merge",
		Strategy:       "merge",
		MaxReruns:      2,
		SettleTimeout:  "20m",
		MergeIdentity:  "fixer",
		NotifyIdentity: "triager",
	}
}

// A conflicting labeled PR goes back to its author as a formal
// REQUEST_CHANGES review; the label stays so the queue keeps ownership and
// the author's push re-enters the queue automatically. Re-sweeps on the
// same head must not post a second review.
func TestMergeQueueConflictKickback(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	if !diffanchor.ValidateTopLevelLocation(mergeQueueKickbackBody("head-a")).Valid {
		t.Fatal("kick-back body lost its location heading")
	}
	head := "6f55d655b2dbc34d1818f77d337b9cdeb05dd9b9"
	fixture.github.pullRequests[42] = githubinfra.PullRequestDetail{
		Number: 42, State: "OPEN", HeadSHA: head, HasConflicts: true,
		Labels: []string{"looper:merge"}, ReviewDecision: "REVIEW_REQUIRED",
	}
	sweep := func() {
		t.Helper()
		if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
			t.Fatalf("DiscoverIssues() error = %v", err)
		}
	}
	sweep()
	if len(fixture.github.submittedReviews) != 1 {
		t.Fatalf("submitted %d reviews, want 1 kick-back", len(fixture.github.submittedReviews))
	}
	review := fixture.github.submittedReviews[0]
	if review.Event != "REQUEST_CHANGES" || review.CommitID != head {
		t.Fatalf("kick-back review = event %q commit %q, want REQUEST_CHANGES on %q", review.Event, review.CommitID, head)
	}
	if !strings.Contains(review.Body, mergeQueueKickbackMarker) || !strings.Contains(review.Body, head) {
		t.Fatalf("kick-back body lost marker or head: %q", review.Body)
	}
	if len(fixture.github.removedPRLabels) != 0 {
		t.Fatalf("kick-back removed labels: %+v (the queue must keep ownership)", fixture.github.removedPRLabels)
	}
	if len(fixture.github.createdBodies) != 1 {
		t.Fatalf("created %d comments, want 1 marker", len(fixture.github.createdBodies))
	}
	marker, ok := mergequeue.ParseMarkerBody(fixture.github.createdBodies[0])
	if !ok || marker.Phase != mergequeue.PhaseDropped || marker.Reason != mergequeue.ConflictKickbackReason || marker.HeadSHA != head {
		t.Fatalf("kick-back marker = %+v ok=%v", marker, ok)
	}
	// Same head, still conflicting: the marker guard holds, no second review.
	kicked := fixture.github.pullRequests[42]
	kicked.IssueComments = []githubinfra.CommentInfo{{ID: 1, Body: fixture.github.createdBodies[0]}}
	fixture.github.pullRequests[42] = kicked
	sweep()
	if len(fixture.github.submittedReviews) != 1 {
		t.Fatalf("re-sweep re-sent the kick-back: %d reviews", len(fixture.github.submittedReviews))
	}
}

// A pushed conflict fix re-enters the queue: the merge path dismisses the
// queue's own REQUEST_CHANGES kick-back first (an undismissed
// CHANGES_REQUESTED keeps reviewDecision blocked no matter who approves),
// then the owner-session approval proceeds as usual.
func TestMergeQueueMergeDismissesOwnKickback(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	head := "6f55d655b2dbc34d1818f77d337b9cdeb05dd9b9"
	markerBody := mergequeue.FormatMarkerBody([]byte(`{"prNumber":43,"headSha":"` + head + `","phase":"checking"}`))
	fixture.github.pullRequests[43] = githubinfra.PullRequestDetail{
		Number: 43, State: "OPEN", HeadSHA: head,
		Labels: []string{"looper:merge"}, ReviewDecision: "CHANGES_REQUESTED",
		IssueComments: []githubinfra.CommentInfo{{ID: 7, Body: markerBody}},
	}
	fixture.github.prCheckRuns[head] = githubinfra.PullRequestCheckRuns{CheckRuns: []githubinfra.PullRequestCheckRun{
		{Name: "lint", Status: "completed", Conclusion: "success"},
		{Name: "test", Status: "completed", Conclusion: "success"},
	}}
	fixture.github.reviews = []githubinfra.ReviewSummary{
		{ID: 99, Author: "triager", State: "CHANGES_REQUESTED", Body: mergeQueueKickbackBody(head)},
		{ID: 100, Author: "someone", State: "COMMENTED", Body: "unrelated"},
	}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	if len(fixture.github.dismissedReviews) != 1 || fixture.github.dismissedReviews[0].ReviewID != 99 {
		t.Fatalf("dismissed = %+v, want only the kick-back review 99", fixture.github.dismissedReviews)
	}
	if len(fixture.github.submittedReviews) != 1 || fixture.github.submittedReviews[0].Event != "APPROVE" {
		t.Fatalf("submitted = %+v, want the owner-session APPROVE after dismissal", fixture.github.submittedReviews)
	}
}
