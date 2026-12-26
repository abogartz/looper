// Package mergequeue decides the next action for pull requests labeled for
// daemon-side merging. The state machine is pure: Classify reads a snapshot
// and a prior marker and returns one action plus the marker to persist after
// it succeeds. It never calls GitHub. The runner executes actions and owns
// settle-chain evaluation, which needs live workflow-run state.
package mergequeue

import (
	"encoding/json"
	"strings"
	"time"
)

// MarkerStamp is the HTML comment that identifies a queue marker on a PR.
const MarkerStamp = "<!-- looper:mergequeue -->"

// Marker bodies keep the JSON payload inside the HTML comment so the marker
// renders as nothing on the PR. Legacy markers placed the payload on the
// line after the stamp; ParseMarkerBody accepts both.
const (
	markerStampPrefix = "<!-- looper:mergequeue "
	markerStampSuffix = " -->"
)

// MarkerVisibleLine returns the human-readable line that accompanies the
// machine marker in a queue comment. The comment is edited in place, so this
// stays one comment per PR; without it the marker rendered as a blank comment
// and the author could not see what the queue was waiting for.
func MarkerVisibleLine(m Marker) string {
	switch m.Phase {
	case PhaseDropped:
		if m.Reason == ConflictKickbackReason {
			return "Merge queue: kicked back — this PR conflicts with the base branch. Merge or rebase the base branch into your branch and push; the queue picks the PR up again automatically."
		}
		if m.Reason != "" {
			return "Merge queue: taken out of the queue (" + m.Reason + "). Re-label the PR to retry."
		}
		return "Merge queue: taken out of the queue."
	case PhaseSettling:
		return "Merge queue: merged; waiting for the post-merge pipeline to settle."
	case PhaseChecking:
		return "Merge queue: checking — CI, approval, then merge."
	case PhaseQueued:
		return "Merge queue: queued for merge."
	case PhaseDone:
		return "Merge queue: done."
	}
	return "Merge queue: tracking."
}

// FormatMarkerBody renders a marker payload as the machine stamp comment.
// Callers may prefix a visible line (MarkerVisibleLine); ParseMarkerBody
// locates the stamp anywhere in the body.
func FormatMarkerBody(payload []byte) string {
	return markerStampPrefix + string(payload) + markerStampSuffix
}

// ParseMarkerBody extracts a marker from a comment body, accepting both the
// current inline format and the legacy stamp-then-JSON format.
func ParseMarkerBody(body string) (Marker, bool) {
	if idx := strings.Index(body, markerStampPrefix); idx >= 0 {
		rest := body[idx+len(markerStampPrefix):]
		if end := strings.Index(rest, markerStampSuffix); end >= 0 {
			rest = rest[:end]
		}
		var m Marker
		if json.Unmarshal([]byte(strings.TrimSpace(rest)), &m) == nil {
			return m, true
		}
	}
	if idx := strings.Index(body, MarkerStamp); idx >= 0 {
		var m Marker
		if json.Unmarshal([]byte(strings.TrimSpace(body[idx+len(MarkerStamp):])), &m) == nil {
			return m, true
		}
	}
	return Marker{}, false
}

type Phase string

const (
	PhaseQueued   Phase = "queued"
	PhaseChecking Phase = "checking"
	PhaseSettling Phase = "settling"
	PhaseDone     Phase = "done"
	PhaseDropped  Phase = "dropped"
)

type Action string

const (
	ActionNone           Action = "none"
	ActionUpdateBranch   Action = "update-branch"
	ActionWait           Action = "wait"
	ActionRerun          Action = "rerun"
	ActionMerge          Action = "merge"
	ActionWaitSettle     Action = "wait-settle"
	ActionDrop           Action = "drop"
	ActionRequestChanges Action = "request-changes"
)

// ConflictKickbackReason is the halted-marker reason for a conflict
// kick-back. The runner turns it into a REQUEST_CHANGES review; Classify
// uses the same string to recognize an already-sent kick-back on the same
// head so re-sweeps never post a second review.
const ConflictKickbackReason = "merge conflicts"

// ChecksRedAfterReruns is the terminal reason when the checking phase spent
// its rerun budget and the required checks are still red.
const ChecksRedAfterReruns = "checks red after reruns"

type CheckRun struct {
	Name       string
	Status     string
	Conclusion string
}

type PRSnapshot struct {
	Number         int64
	State          string
	IsDraft        bool
	HeadSHA        string
	HasConflicts   bool
	HasLabel       bool
	ReviewDecision string
	CheckRuns      []CheckRun
}

type Config struct {
	Label          string
	Strategy       string
	RequiredChecks []string
	MaxReruns      int
}

// Marker is the queue state persisted in a stamped PR comment. Reason set
// means halted: the runner notifies once (Notified) and then leaves the PR
// alone until a human clears it.
type Marker struct {
	PRNumber   int64  `json:"prNumber"`
	HeadSHA    string `json:"headSha"`
	Phase      Phase  `json:"phase"`
	Reruns     int    `json:"reruns"`
	MergedSHA  string `json:"mergedSha,omitempty"`
	SettlingAt string `json:"settlingAt,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Notified   bool   `json:"notified,omitempty"`
}

type Decision struct {
	Action     Action
	Reason     string
	NextMarker Marker
}

func Classify(snap PRSnapshot, prior *Marker, cfg Config, now time.Time) Decision {
	if !snap.HasLabel {
		return Decision{Action: ActionNone, Reason: "label removed"}
	}
	// A settled marker with a reason is terminal — with two exceptions.
	// PhaseDropped: a plain drop removes the label, so a dropped marker
	// with the label back means the PR was re-labeled to retry (the drop
	// comment promises exactly this); a conflict kick-back keeps the
	// label, and the kick-back guard in the conflict branch leaves it
	// alone on the same head. Either way a new head restarts with a
	// fresh rerun budget.
	// PhaseSettling on a MERGED PR: the halt re-evaluates the post-merge
	// pipeline every sweep, so a flaky failure self-heals when the
	// pipeline recovers (settle completes and cleans the label) instead
	// of a dead marker starving every queued PR behind it — target
	// selection keeps halted settling markers in-flight.
	if prior != nil && prior.Reason != "" &&
		!(prior.Phase == PhaseDropped || (prior.Phase == PhaseSettling && snap.State == "MERGED")) {
		return Decision{Action: ActionNone, Reason: prior.Reason, NextMarker: *prior}
	}
	if snap.State == "MERGED" {
		// A merged PR with an in-flight marker must still have its settle
		// chain evaluated: ActionNone here would skip settle forever and
		// leave the label and marker stuck.
		if prior != nil && (prior.Phase == PhaseChecking || prior.Phase == PhaseSettling) {
			return Decision{Action: ActionWaitSettle, Reason: "merged, awaiting settle", NextMarker: *prior}
		}
		return Decision{Action: ActionNone, Reason: "already merged", NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseDone, HeadSHA: snap.HeadSHA}}
	}
	if snap.State != "OPEN" {
		return Decision{Action: ActionDrop, Reason: "pr closed", NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseDropped, HeadSHA: snap.HeadSHA}}
	}
	if snap.IsDraft {
		return Decision{Action: ActionWait, Reason: "draft", NextMarker: baseMarker(snap, prior, PhaseQueued)}
	}
	if snap.HeadSHA == "" {
		return Decision{Action: ActionWait, Reason: "no head", NextMarker: baseMarker(snap, prior, PhaseQueued)}
	}
	phase, reruns := PhaseQueued, 0
	if prior != nil {
		phase, reruns = prior.Phase, prior.Reruns
	}
	switch phase {
	case PhaseSettling:
		return Decision{Action: ActionWaitSettle, Reason: "settling", NextMarker: *prior}
	case PhaseChecking:
		if snap.HeadSHA != prior.HeadSHA {
			return Decision{Action: ActionUpdateBranch, Reason: "head drifted", NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseChecking, HeadSHA: snap.HeadSHA, Reruns: reruns}}
		}
		if snap.HasConflicts {
			return Decision{Action: ActionRequestChanges, Reason: ConflictKickbackReason, NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseDropped, HeadSHA: snap.HeadSHA, Reruns: reruns, Reason: ConflictKickbackReason}}
		}
		switch CheckStatus(snap.CheckRuns, cfg.RequiredChecks) {
		case "red":
			if reruns < cfg.MaxReruns {
				return Decision{Action: ActionRerun, Reason: "failed checks", NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseChecking, HeadSHA: snap.HeadSHA, Reruns: reruns + 1}}
			}
			return Decision{Action: ActionDrop, Reason: ChecksRedAfterReruns, NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseDropped, HeadSHA: snap.HeadSHA, Reruns: reruns}}
		case "green":
			// Reruns are per-phase: the settle budget counts reruns of
			// main's post-merge pipeline, not the PR's check reruns, so
			// the merge transition resets the count.
			return Decision{Action: ActionMerge, Reason: "checks green", NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseSettling, HeadSHA: snap.HeadSHA, Reruns: 0, SettlingAt: now.UTC().Format(time.RFC3339)}}
		default:
			return Decision{Action: ActionWait, Reason: "checks pending", NextMarker: baseMarker(snap, prior, PhaseChecking)}
		}
	}
	if snap.HasConflicts {
		// A kick-back already sent on this exact head: leave the PR alone
		// until the author pushes (new head re-enters the branches below —
		// still conflicting re-kicks on the new head, resolved continues
		// to update-branch with a fresh rerun budget).
		if prior != nil && prior.Phase == PhaseDropped && prior.HeadSHA == snap.HeadSHA && prior.Reason == ConflictKickbackReason {
			return Decision{Action: ActionNone, Reason: "conflict kick-back sent", NextMarker: *prior}
		}
		return Decision{Action: ActionRequestChanges, Reason: ConflictKickbackReason, NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseDropped, HeadSHA: snap.HeadSHA, Reason: ConflictKickbackReason}}
	}
	return Decision{Action: ActionUpdateBranch, Reason: "queued", NextMarker: Marker{PRNumber: snap.Number, Phase: PhaseChecking, HeadSHA: snap.HeadSHA}}
}

func baseMarker(snap PRSnapshot, prior *Marker, phase Phase) Marker {
	m := Marker{PRNumber: snap.Number, Phase: phase, HeadSHA: snap.HeadSHA}
	if prior != nil {
		m.Reruns = prior.Reruns
	}
	return m
}

// ChecksGreen reports whether the required checks (every check run when none
// are named) are completed and passing. The coordinator's eligibility sweep
// uses this to decide whether an approved PR deserves the queue label; the
// merge decision itself stays with Classify.
func ChecksGreen(runs []CheckRun, required []string) bool {
	return CheckStatus(runs, required) == "green"
}

// CheckStatus returns "red", "green", or "pending" over the required checks.
// Empty RequiredChecks means every check run on the head counts. Classify and
// the eligibility sweep share this view.
func CheckStatus(runs []CheckRun, required []string) string {
	selected := runs
	if len(required) > 0 {
		want := make(map[string]bool, len(required))
		for _, name := range required {
			want[strings.ToLower(strings.TrimSpace(name))] = true
		}
		selected = nil
		for _, run := range runs {
			if want[strings.ToLower(strings.TrimSpace(run.Name))] {
				selected = append(selected, run)
			}
		}
		if len(selected) == 0 {
			return "pending"
		}
	}
	if len(selected) == 0 {
		return "pending"
	}
	seen := 0
	for _, run := range selected {
		if !strings.EqualFold(run.Status, "completed") {
			return "pending"
		}
		seen++
		switch strings.ToLower(run.Conclusion) {
		case "success", "neutral", "skipped":
		default:
			return "red"
		}
	}
	if seen == 0 {
		return "pending"
	}
	return "green"
}
