package coordinator

import (
	"context"
	"strings"
	"testing"
	"time"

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
// The kick-back on an app-authored PR arms a manual fixer loop: the fixer
// lane treats a manual loop with followUpdates as standing work on that
// PR, so the conflict resolution starts with no human re-labeling. Human
// authors get the review alone.
func TestMergeQueueKickbackWakesFixerForAppAuthor(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	head := "6f55d655b2dbc34d1818f77d337b9cdeb05dd9b9"
	fixture.github.pullRequests[44] = githubinfra.PullRequestDetail{
		Number: 44, State: "OPEN", HeadSHA: head, HasConflicts: true,
		Labels: []string{"looper:merge"}, Author: "app/ocsi-fixer",
	}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	if len(fixture.github.submittedReviews) != 1 || fixture.github.submittedReviews[0].Event != "REQUEST_CHANGES" {
		t.Fatalf("kick-back review not submitted: %+v", fixture.github.submittedReviews)
	}
	var status, targetID, meta string
	err := fixture.coord.DB().QueryRow("SELECT status, target_id, metadata_json FROM loops WHERE type='fixer' AND pr_number=44").Scan(&status, &targetID, &meta)
	if err != nil {
		t.Fatalf("wake loop missing: %v", err)
	}
	if status != "queued" || targetID != "pr:acme/looper:44" {
		t.Fatalf("wake loop = status %q target %q", status, targetID)
	}
	if !strings.Contains(meta, "\"manual\":true") || !strings.Contains(meta, "\"followUpdates\":true") {
		t.Fatalf("wake loop metadata lacks manual/followUpdates: %s", meta)
	}
}

func TestMergeQueueKickbackSkipsWakeForHumanAuthor(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	head := "6f55d655b2dbc34d1818f77d337b9cdeb05dd9b9"
	fixture.github.pullRequests[45] = githubinfra.PullRequestDetail{
		Number: 45, State: "OPEN", HeadSHA: head, HasConflicts: true,
		Labels: []string{"looper:merge"}, Author: "abogartz",
	}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	if len(fixture.github.submittedReviews) != 1 {
		t.Fatalf("kick-back review not submitted for human author: %+v", fixture.github.submittedReviews)
	}
	var count int
	if err := fixture.coord.DB().QueryRow("SELECT COUNT(*) FROM loops WHERE type='fixer' AND pr_number=45").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("human-authored PR woke %d fixer loops", count)
	}
}

// A second wake for a PR that already has an active fixer loop is a no-op,
// so a re-kick on a new head never stacks a duplicate fixer.
func TestWakeFixerForKickbackIdempotent(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	item := mergeQueueItem{detail: githubinfra.PullRequestDetail{Number: 46, Author: "ocsi-fixer[bot]"}}
	for i := 0; i < 2; i++ {
		if err := fixture.runner.wakeFixerForKickback(context.Background(), fixture.projectID, "acme/looper", item); err != nil {
			t.Fatalf("wake %d: %v", i, err)
		}
	}
	var count int
	if err := fixture.coord.DB().QueryRow("SELECT COUNT(*) FROM loops WHERE type='fixer' AND pr_number=46").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("wake created %d loops, want 1 (idempotent on active loop)", count)
	}
}

// An approved, conflict-free, non-draft PR with green checks gets the queue
// label automatically. The approval signal is the latest non-comment review,
// not reviewDecision: reviewer-lane app approvals do not count in
// reviewDecision (REVIEW_REQUIRED here mirrors live data), and a sweep keyed
// on reviewDecision left eight hours of approved green PRs unlabeled.
func TestMergeQueueLabelsApprovedGreenPRs(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	head := "7a65e655b2dbc34d1818f77d337b9cdeb05dd9b9"
	fixture.github.pullRequests[50] = githubinfra.PullRequestDetail{
		Number: 50, State: "OPEN", HeadSHA: head,
		Labels: []string{"looper:ready"}, ReviewDecision: "REVIEW_REQUIRED",
		Reviews: []map[string]any{{"state": "APPROVED"}},
	}
	fixture.github.prCheckRuns[head] = githubinfra.PullRequestCheckRuns{
		CheckRuns: []githubinfra.PullRequestCheckRun{{Name: "ci", Status: "completed", Conclusion: "success"}},
	}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	if len(fixture.github.addedPRLabels) != 1 || fixture.github.addedPRLabels[0].PRNumber != 50 || len(fixture.github.addedPRLabels[0].Labels) != 1 || fixture.github.addedPRLabels[0].Labels[0] != "looper:merge" {
		t.Fatalf("addedPRLabels = %+v, want one looper:merge on 50", fixture.github.addedPRLabels)
	}
}

// Drafts, conflicts, non-approved reviews, and already-labeled PRs must not
// be labeled. A red-check approved PR IS labeled (PR 54): the queue reruns
// flaky reds with a bounded budget instead of letting approved PRs sit
// without an actor (#835/#833).
func TestMergeQueueLabelingSkipsIneligiblePRs(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	greenHead := "8b76f766c3ecd45e2929088e448cdeef16eea1c0"
	redHead := "9c870877d4fde56f3a3a199f559def027ffcb1d1"
	approved := []map[string]any{{"state": "APPROVED"}}
	fixture.github.pullRequests[51] = githubinfra.PullRequestDetail{Number: 51, State: "OPEN", HeadSHA: greenHead, IsDraft: true, Reviews: approved}
	fixture.github.pullRequests[52] = githubinfra.PullRequestDetail{Number: 52, State: "OPEN", HeadSHA: greenHead, HasConflicts: true, Reviews: approved}
	fixture.github.pullRequests[53] = githubinfra.PullRequestDetail{Number: 53, State: "OPEN", HeadSHA: greenHead, ReviewDecision: "REVIEW_REQUIRED"}
	fixture.github.pullRequests[54] = githubinfra.PullRequestDetail{Number: 54, State: "OPEN", HeadSHA: redHead, Reviews: approved}
	fixture.github.pullRequests[55] = githubinfra.PullRequestDetail{Number: 55, State: "OPEN", HeadSHA: greenHead, Labels: []string{"looper:merge"}, Reviews: approved}
	// A stale reviewDecision=APPROVED with a later CHANGES_REQUESTED review,
	// and a comment-only review: neither is an approval.
	fixture.github.pullRequests[56] = githubinfra.PullRequestDetail{Number: 56, State: "OPEN", HeadSHA: greenHead, ReviewDecision: "APPROVED", Reviews: []map[string]any{{"state": "APPROVED"}, {"state": "CHANGES_REQUESTED"}}}
	fixture.github.pullRequests[57] = githubinfra.PullRequestDetail{Number: 57, State: "OPEN", HeadSHA: greenHead, Reviews: []map[string]any{{"state": "COMMENTED"}}}
	fixture.github.prCheckRuns[greenHead] = githubinfra.PullRequestCheckRuns{
		CheckRuns: []githubinfra.PullRequestCheckRun{{Name: "ci", Status: "completed", Conclusion: "success"}},
	}
	fixture.github.prCheckRuns[redHead] = githubinfra.PullRequestCheckRuns{
		CheckRuns: []githubinfra.PullRequestCheckRun{{Name: "ci", Status: "completed", Conclusion: "failure"}},
	}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	if len(fixture.github.addedPRLabels) != 1 || fixture.github.addedPRLabels[0].PRNumber != 54 {
		t.Fatalf("addedPRLabels = %+v, want exactly the red approved PR 54 (queue reruns it)", fixture.github.addedPRLabels)
	}
}

// A kick-back dismisses open approvals so the PR's formal review state is
// the conflict request, and its marker comment carries visible text instead
// of rendering blank in the author's view.
func TestMergeQueueKickbackDismissesApprovalsAndVisibleMarker(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	head := "ad981988e5aef6704b4b299f669ef033809dd2e2"
	fixture.github.pullRequests[58] = githubinfra.PullRequestDetail{
		Number: 58, State: "OPEN", HeadSHA: head, HasConflicts: true,
		Labels: []string{"looper:merge"}, Author: "abogartz",
	}
	fixture.github.reviews = []githubinfra.ReviewSummary{{ID: 7, State: "APPROVED", Body: "lgtm"}}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	if len(fixture.github.dismissedReviews) != 1 || fixture.github.dismissedReviews[0].ReviewID != 7 {
		t.Fatalf("dismissedReviews = %+v, want approval 7 dismissed", fixture.github.dismissedReviews)
	}
	found := false
	for _, body := range fixture.github.createdBodies {
		if strings.Contains(body, "Merge queue: kicked back") {
			if _, ok := mergequeue.ParseMarkerBody(body); !ok {
				t.Fatalf("visible marker body lost its stamp: %s", body)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("createdBodies lacks visible marker text: %v", fixture.github.createdBodies)
	}
}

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

// Live bug: PR 795 merged, the post-merge CI on main failed on a flaky
// 10s-timeout test, and the serial queue re-halted on it every sweep for
// 35 minutes — 16 queued PRs blocked, nothing in flight. A PR whose head
// carried latest main and passed CI stays passable after merging (the
// merge tree is the tested tree), so a red post-merge run must rerun the
// failed jobs before giving up.
func TestMergeQueueSettleRerunsFailedMainRun(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	cfg := mergeQueueTestConfig()
	fixture.github.workflowRuns = []githubinfra.WorkflowRunInfo{
		{ID: 51, Name: "ci", Status: "completed", Conclusion: "failure", CreatedAt: "2026-05-14T11:58:00Z"},
	}
	item := mergeQueueItem{
		detail: githubinfra.PullRequestDetail{Number: 795, HeadSHA: "merged-tree"},
		marker: &mergequeue.Marker{PRNumber: 795, Phase: mergequeue.PhaseSettling, HeadSHA: "merged-tree", Reruns: 0, SettlingAt: "2026-05-14T11:57:00Z"},
	}
	if err := fixture.runner.mergeQueueSettle(context.Background(), fixture.projectID, "acme/looper", t.TempDir(), cfg, item, 20*time.Minute); err != nil {
		t.Fatalf("mergeQueueSettle() error = %v", err)
	}
	if len(fixture.github.rerunCalls) != 1 || fixture.github.rerunCalls[0].RunID != 51 {
		t.Fatalf("rerunCalls = %+v, want one rerun of run 51", fixture.github.rerunCalls)
	}
	if len(fixture.github.removedPRLabels) != 0 {
		t.Fatalf("rerun path removed labels: %+v", fixture.github.removedPRLabels)
	}
	if len(fixture.github.createdBodies) != 1 {
		t.Fatalf("created %d comments, want 1 marker (no halt comment on the rerun path)", len(fixture.github.createdBodies))
	}
	marker, ok := mergequeue.ParseMarkerBody(fixture.github.createdBodies[0])
	if !ok || marker.Phase != mergequeue.PhaseSettling || marker.Reruns != 1 {
		t.Fatalf("marker = %+v ok=%v, want settling with reruns=1", marker, ok)
	}
}

// Past the rerun budget and the settle timeout, a red post-merge pipeline
// must drop (label off, serial gate released) instead of holding every
// queued PR behind it forever.
func TestMergeQueueSettleDropsAfterRerunsAndTimeout(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	cfg := mergeQueueTestConfig() // MaxReruns 2, SettleTimeout 20m
	fixture.github.workflowRuns = []githubinfra.WorkflowRunInfo{
		{ID: 51, Name: "ci", Status: "completed", Conclusion: "failure", CreatedAt: "2026-05-14T11:35:00Z"},
	}
	item := mergeQueueItem{
		detail: githubinfra.PullRequestDetail{Number: 795, HeadSHA: "merged-tree"},
		marker: &mergequeue.Marker{PRNumber: 795, Phase: mergequeue.PhaseSettling, HeadSHA: "merged-tree", Reruns: 2, SettlingAt: "2026-05-14T11:30:00Z"},
	}
	// fixture now = 12:00 UTC; 11:30 + 20m = 11:50 is past.
	if err := fixture.runner.mergeQueueSettle(context.Background(), fixture.projectID, "acme/looper", t.TempDir(), cfg, item, 20*time.Minute); err != nil {
		t.Fatalf("mergeQueueSettle() error = %v", err)
	}
	if len(fixture.github.rerunCalls) != 0 {
		t.Fatalf("rerunCalls = %+v, want none (budget spent)", fixture.github.rerunCalls)
	}
	if len(fixture.github.removedPRLabels) != 1 {
		t.Fatalf("removedPRLabels = %+v, want the label removed", fixture.github.removedPRLabels)
	}
	if len(fixture.github.createdBodies) != 2 {
		t.Fatalf("created %d comments, want 2 (drop comment + dropped marker)", len(fixture.github.createdBodies))
	}
	marker, ok := mergequeue.ParseMarkerBody(fixture.github.createdBodies[1])
	if !ok || marker.Phase != mergequeue.PhaseDropped {
		t.Fatalf("marker = %+v ok=%v, want dropped", marker, ok)
	}
}

// An approved PR with red required checks had no actor to rerun them: the
// sweep skipped non-green PRs and the queue's rerun path only saw labeled
// PRs, so #835/#833 sat 21-35h with approvals on their heads and a flaky
// red test-windows. The sweep now labels red approved PRs too; the queue's
// checking phase reruns them with the bounded budget.
func TestLabelEligibleLabelsRedApprovedPRs(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.cfg.Roles.Coordinator.PollInterval = "0s"
	fixture.cfg.Roles.Coordinator.MergeQueue = mergeQueueTestConfig()
	fixture.github.pullRequests[7] = githubinfra.PullRequestDetail{
		Number: 7, State: "OPEN", HeadSHA: "head-red",
		Labels:  []string{"severity:medium"},
		Reviews: []map[string]any{{"state": "APPROVED"}},
	}
	fixture.github.prCheckRuns["head-red"] = githubinfra.PullRequestCheckRuns{
		CheckRuns: []githubinfra.PullRequestCheckRun{
			{Name: "lint", Status: "completed", Conclusion: "success"},
			{Name: "test-windows", Status: "completed", Conclusion: "failure"},
		},
	}
	if _, err := fixture.runner.DiscoverIssues(context.Background(), DiscoveryInput{ProjectID: fixture.projectID, Repo: "acme/looper"}); err != nil {
		t.Fatalf("DiscoverIssues() error = %v", err)
	}
	var labeled bool
	for _, in := range fixture.github.addedPRLabels {
		if in.PRNumber == 7 {
			labeled = true
		}
	}
	if !labeled {
		t.Fatalf("red approved PR not labeled: %+v", fixture.github.addedPRLabels)
	}
}

// The red-after-reruns drop must dismiss the PR's approvals: otherwise the
// eligibility sweep re-labels the still-approved PR next tick and burns the
// rerun budget in a loop. Human re-labeling and author pushes still retry.
func TestMergeQueueRedDropDismissesApprovals(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.github.reviews = []githubinfra.ReviewSummary{
		{ID: 11, State: "APPROVED"},
		{ID: 12, State: "COMMENTED"},
	}
	item := mergeQueueItem{detail: githubinfra.PullRequestDetail{Number: 7, HeadSHA: "head-red"}}
	dec := mergequeue.Decision{
		Action:     mergequeue.ActionDrop,
		Reason:     mergequeue.ChecksRedAfterReruns,
		NextMarker: mergequeue.Marker{PRNumber: 7, Phase: mergequeue.PhaseDropped, HeadSHA: "head-red", Reason: mergequeue.ChecksRedAfterReruns},
	}
	if err := fixture.runner.mergeQueueDrop(context.Background(), fixture.projectID, "acme/looper", t.TempDir(), mergeQueueTestConfig(), item, dec); err != nil {
		t.Fatalf("mergeQueueDrop() error = %v", err)
	}
	if len(fixture.github.dismissedReviews) != 1 || fixture.github.dismissedReviews[0].ReviewID != 11 {
		t.Fatalf("dismissedReviews = %+v, want exactly the approval (id 11)", fixture.github.dismissedReviews)
	}
}

// A post-merge pipeline that never completes cannot self-heal, and a halted
// settle on a merged PR stays in-flight forever — the timeout must drop and
// release the serial gate instead.
func TestMergeQueueSettlePendingTimeoutDrops(t *testing.T) {
	t.Parallel()
	fixture := newCoordinatorFixture(t)
	fixture.github.workflowRuns = []githubinfra.WorkflowRunInfo{
		{ID: 61, Name: "ci", Status: "in_progress", CreatedAt: "2026-05-14T11:35:00Z"},
	}
	item := mergeQueueItem{
		detail: githubinfra.PullRequestDetail{Number: 795, HeadSHA: "merged-tree"},
		marker: &mergequeue.Marker{PRNumber: 795, Phase: mergequeue.PhaseSettling, HeadSHA: "merged-tree", SettlingAt: "2026-05-14T11:30:00Z"},
	}
	if err := fixture.runner.mergeQueueSettle(context.Background(), fixture.projectID, "acme/looper", t.TempDir(), mergeQueueTestConfig(), item, 20*time.Minute); err != nil {
		t.Fatalf("mergeQueueSettle() error = %v", err)
	}
	if len(fixture.github.removedPRLabels) != 1 {
		t.Fatalf("removedPRLabels = %+v, want the label removed (gate released)", fixture.github.removedPRLabels)
	}
	if len(fixture.github.rerunCalls) != 0 {
		t.Fatalf("rerunCalls = %+v, want none (nothing completed to rerun)", fixture.github.rerunCalls)
	}
	marker, ok := mergequeue.ParseMarkerBody(fixture.github.createdBodies[len(fixture.github.createdBodies)-1])
	if !ok || marker.Phase != mergequeue.PhaseDropped {
		t.Fatalf("marker = %+v ok=%v, want dropped", marker, ok)
	}
}
