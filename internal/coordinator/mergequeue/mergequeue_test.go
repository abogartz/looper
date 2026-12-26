package mergequeue

import (
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, time.December, 25, 0, 0, 0, 0, time.UTC)

func openSnapshot(head string) PRSnapshot {
	return PRSnapshot{Number: 1, State: "OPEN", HeadSHA: head, HasLabel: true, HasConflicts: false}
}

func greenRuns() []CheckRun {
	return []CheckRun{{Name: "lint", Status: "completed", Conclusion: "success"}, {Name: "test", Status: "completed", Conclusion: "success"}}
}

func TestClassify(t *testing.T) {
	t.Parallel()
	cfg := Config{MaxReruns: 2, RequiredChecks: []string{"lint", "test"}}
	for _, tc := range []struct {
		name   string
		snap   PRSnapshot
		prior  *Marker
		action Action
		phase  Phase
	}{
		{"no label stops", PRSnapshot{Number: 1, State: "OPEN", HasLabel: false}, nil, ActionNone, ""},
		{"halted marker stays put", openSnapshot("a"), &Marker{PRNumber: 1, Phase: PhaseChecking, Reason: "settled red"}, ActionNone, PhaseChecking},
		{"already merged", PRSnapshot{Number: 1, State: "MERGED", HeadSHA: "a", HasLabel: true}, nil, ActionNone, PhaseDone},
		{"merged with in-flight marker settles", PRSnapshot{Number: 1, State: "MERGED", HeadSHA: "a", HasLabel: true}, &Marker{PRNumber: 1, Phase: PhaseSettling, HeadSHA: "a", SettlingAt: now.Format(time.RFC3339)}, ActionWaitSettle, PhaseSettling},
		{"merged halted re-evaluates", PRSnapshot{Number: 1, State: "MERGED", HeadSHA: "a", HasLabel: true}, &Marker{PRNumber: 1, Phase: PhaseSettling, Reason: "settle timed out"}, ActionWaitSettle, PhaseSettling},
		{"open halted settle stays put", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true}, &Marker{PRNumber: 1, Phase: PhaseSettling, Reason: "ci run concluded failure"}, ActionNone, PhaseSettling},
		{"closed drops", PRSnapshot{Number: 1, State: "CLOSED", HeadSHA: "a", HasLabel: true}, nil, ActionDrop, PhaseDropped},
		{"draft waits", PRSnapshot{Number: 1, State: "OPEN", IsDraft: true, HeadSHA: "a", HasLabel: true}, nil, ActionWait, PhaseQueued},
		{"new pr updates branch", openSnapshot("a"), nil, ActionUpdateBranch, PhaseChecking},
		{"new pr with conflicts kicks back", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, HasConflicts: true}, nil, ActionRequestChanges, PhaseDropped},
		{"drifted head re-updates", openSnapshot("b"), &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a"}, ActionUpdateBranch, PhaseChecking},
		{"checking conflicts kick back", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, HasConflicts: true}, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a"}, ActionRequestChanges, PhaseDropped},
		{"kick-back not re-sent on same head", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, HasConflicts: true}, &Marker{PRNumber: 1, Phase: PhaseDropped, HeadSHA: "a", Reason: ConflictKickbackReason}, ActionNone, PhaseDropped},
		{"kick-back re-sent on new head", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "b", HasLabel: true, HasConflicts: true}, &Marker{PRNumber: 1, Phase: PhaseDropped, HeadSHA: "a", Reason: ConflictKickbackReason}, ActionRequestChanges, PhaseDropped},
		{"fixed head after kick-back continues", openSnapshot("b"), &Marker{PRNumber: 1, Phase: PhaseDropped, HeadSHA: "a", Reason: ConflictKickbackReason}, ActionUpdateBranch, PhaseChecking},
		{"pending checks wait", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, CheckRuns: []CheckRun{{Name: "lint", Status: "in_progress"}}}, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a"}, ActionWait, PhaseChecking},
		{"no runs yet waits", openSnapshot("a"), &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a"}, ActionWait, PhaseChecking},
		{"green merges", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, CheckRuns: greenRuns()}, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a"}, ActionMerge, PhaseSettling},
		{"red reruns within budget", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, CheckRuns: []CheckRun{{Name: "lint", Status: "completed", Conclusion: "failure"}}}, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a"}, ActionRerun, PhaseChecking},
		{"red drops at budget", PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, CheckRuns: []CheckRun{{Name: "lint", Status: "completed", Conclusion: "failure"}}}, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a", Reruns: 2}, ActionDrop, PhaseDropped},
		{"settling waits", openSnapshot("a"), &Marker{PRNumber: 1, Phase: PhaseSettling, HeadSHA: "a", SettlingAt: now.Format(time.RFC3339)}, ActionWaitSettle, PhaseSettling},
		// Drop removes the label; the label coming back means "retry", so a
		// dropped marker with a reason must restart, not ActionNone forever
		// (the #821 dead marker starved the whole queue).
		{"relabel after drop restarts", openSnapshot("a"), &Marker{PRNumber: 1, Phase: PhaseDropped, HeadSHA: "a", Reruns: 2, Reason: "checks red after reruns"}, ActionUpdateBranch, PhaseChecking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dec := Classify(tc.snap, tc.prior, cfg, now)
			if dec.Action != tc.action {
				t.Fatalf("action = %q, want %q (reason %q)", dec.Action, tc.action, dec.Reason)
			}
			if tc.phase != "" && dec.NextMarker.Phase != tc.phase {
				t.Fatalf("phase = %q, want %q", dec.NextMarker.Phase, tc.phase)
			}
		})
	}
}

func TestClassifyRelabelResetsRerunBudget(t *testing.T) {
	t.Parallel()
	cfg := Config{MaxReruns: 2, RequiredChecks: []string{"lint", "test"}}
	dec := Classify(openSnapshot("a"), &Marker{PRNumber: 1, Phase: PhaseDropped, HeadSHA: "a", Reruns: 2, Reason: "checks red after reruns"}, cfg, now)
	if dec.Action != ActionUpdateBranch {
		t.Fatalf("action = %q, want %q", dec.Action, ActionUpdateBranch)
	}
	if dec.NextMarker.Reruns != 0 {
		t.Fatalf("restarted marker keeps reruns = %d, want 0 (fresh budget)", dec.NextMarker.Reruns)
	}
	if dec.NextMarker.Reason != "" {
		t.Fatalf("restarted marker keeps reason %q, want empty", dec.NextMarker.Reason)
	}
}

func TestClassifyRerunIncrementsBudget(t *testing.T) {
	t.Parallel()
	cfg := Config{MaxReruns: 2, RequiredChecks: []string{"lint"}}
	snap := PRSnapshot{Number: 1, State: "OPEN", HeadSHA: "a", HasLabel: true, CheckRuns: []CheckRun{{Name: "lint", Status: "completed", Conclusion: "failure"}}}
	dec := Classify(snap, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a", Reruns: 1}, cfg, now)
	if dec.Action != ActionRerun || dec.NextMarker.Reruns != 2 {
		t.Fatalf("got %q reruns=%d, want rerun with budget 2", dec.Action, dec.NextMarker.Reruns)
	}
}

func TestCheckStatusRequiredSubset(t *testing.T) {
	t.Parallel()
	runs := []CheckRun{{Name: "lint", Status: "completed", Conclusion: "success"}, {Name: "smoke", Status: "in_progress"}}
	if got := checkStatus(runs, []string{"lint", "test"}); got != "green" {
		t.Fatalf("subset green: got %q", got)
	}
	if got := checkStatus(runs, []string{"lint", "smoke"}); got != "pending" {
		t.Fatalf("subset pending: got %q", got)
	}
	if got := checkStatus(nil, []string{"lint"}); got != "pending" {
		t.Fatalf("missing required: got %q", got)
	}
}

func TestParseMarkerBodyAcceptsInlineAndLegacyFormats(t *testing.T) {
	t.Parallel()
	payload := []byte(`{"prNumber":806,"headSha":"abc","phase":"checking","reruns":0}`)
	inline := FormatMarkerBody(payload)
	if !strings.HasPrefix(inline, markerStampPrefix) || !strings.HasSuffix(inline, markerStampSuffix) {
		t.Fatalf("inline body not wrapped in the stamp: %q", inline)
	}
	m, ok := ParseMarkerBody(inline)
	if !ok || m.PRNumber != 806 || m.Phase != PhaseChecking {
		t.Fatalf("ParseMarkerBody(inline) = (%#v, %v), want marker 806 checking", m, ok)
	}
	legacy := MarkerStamp + "\n" + string(payload)
	m2, ok2 := ParseMarkerBody(legacy)
	if !ok2 || m2.PRNumber != 806 || m2.Phase != PhaseChecking {
		t.Fatalf("ParseMarkerBody(legacy) = (%#v, %v), want marker 806 checking", m2, ok2)
	}
	if _, ok3 := ParseMarkerBody("no marker here"); ok3 {
		t.Fatal("ParseMarkerBody accepted a body without a stamp")
	}
	if _, ok4 := ParseMarkerBody(FormatMarkerBody([]byte("not json"))); ok4 {
		t.Fatal("ParseMarkerBody accepted a non-JSON payload")
	}
}

// The settle rerun budget is per-phase: the merge transition resets the
// checking phase's rerun count so a PR that spent retries pre-merge still
// gets the full rerun budget for a flaky post-merge pipeline.
func TestClassifyMergeResetsRerunBudget(t *testing.T) {
	t.Parallel()
	cfg := Config{MaxReruns: 2, RequiredChecks: []string{"lint", "test"}}
	now := time.Date(2026, time.May, 14, 12, 0, 0, 0, time.UTC)
	snap := openSnapshot("a")
	snap.CheckRuns = greenRuns()
	dec := Classify(snap, &Marker{PRNumber: 1, Phase: PhaseChecking, HeadSHA: "a", Reruns: 2}, cfg, now)
	if dec.Action != ActionMerge {
		t.Fatalf("action = %v, want merge", dec.Action)
	}
	if dec.NextMarker.Reruns != 0 {
		t.Fatalf("merge marker keeps reruns = %d, want 0 (settle budget is per-phase)", dec.NextMarker.Reruns)
	}
}
