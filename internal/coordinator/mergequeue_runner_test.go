package coordinator

import (
	"strings"
	"testing"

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
	// Done/dropped PRs are neither in flight nor queued.
	items = []mergeQueueItem{item(10, mergequeue.PhaseDone, ""), item(11, mergequeue.PhaseDropped, "")}
	if got := pickMergeQueueTarget(items); got != nil {
		t.Fatalf("done/dropped picked: %v", got)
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
