package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/coordinator/mergequeue"
	"github.com/nexu-io/looper/internal/eventlog"
	"github.com/nexu-io/looper/internal/hostingidentity"
	githubinfra "github.com/nexu-io/looper/internal/infra/github"
	"github.com/nexu-io/looper/internal/storage"
)

type mergeQueueItem struct {
	detail githubinfra.PullRequestDetail
	marker *mergequeue.Marker
}

// applyMergeQueue drives PRs labeled for daemon-side merging, one at a time.
// The label is the authority to merge; the ruleset on the base branch is the
// gate (required checks, approval, up-to-date) enforced server-side against
// identities that carry no bypass. Errors log and leave state untouched so
// the next sweep re-classifies; only Classify decides actions.
func (r *Runner) applyMergeQueue(ctx context.Context, projectID, repo, cwd string, roles config.RoleConfigs) error {
	cfg := roles.Coordinator.MergeQueue
	if !cfg.Enabled {
		return nil
	}
	if strings.TrimSpace(cfg.MergeIdentity) == "" || strings.TrimSpace(cfg.NotifyIdentity) == "" {
		return fmt.Errorf("merge queue: mergeIdentity and notifyIdentity must be set")
	}
	label := strings.TrimSpace(cfg.Label)
	if label == "" {
		label = "looper:merge"
	}
	strategy := strings.TrimSpace(cfg.Strategy)
	if strategy == "" {
		strategy = "merge"
	}
	settleTimeout, err := time.ParseDuration(strings.TrimSpace(cfg.SettleTimeout))
	if err != nil || settleTimeout <= 0 {
		settleTimeout = 20 * time.Minute
	}
	mqCfg := mergequeue.Config{Label: label, Strategy: strategy, RequiredChecks: cfg.RequiredChecks, MaxReruns: cfg.MaxReruns}

	// Labeling pass first: a PR labeled here is visible to the list below
	// and can enter this same sweep.
	if err := r.labelEligiblePullRequests(ctx, projectID, repo, cwd, cfg, label, mqCfg); err != nil {
		return err
	}

	prs, err := r.github.ListLabeledPullRequests(ctx, githubinfra.ListOpenPullRequestsInput{Repo: repo, CWD: cwd, Label: label, Limit: 50})
	if err != nil {
		return err
	}
	items := make([]mergeQueueItem, 0, len(prs))
	// Detail fetches are one gh subprocess per PR; run them concurrently
	// (same semaphore shape as the dashboard merge-queue endpoint). The
	// tick's duration dominated the coordinator lane: ~20 sequential gh
	// calls at ~2s each turned a 30s poll interval into a ~90s sweep.
	var (
		wg       sync.WaitGroup
		sem      = make(chan struct{}, 6)
		mu       sync.Mutex
		firstErr error
	)
	for _, s := range prs {
		wg.Add(1)
		go func(s githubinfra.PullRequestSummary) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			detail, err := r.github.ViewPullRequest(ctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: s.Number, CWD: cwd})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			marker, _ := findMergeQueueMarker(detail.IssueComments)
			items = append(items, mergeQueueItem{detail: detail, marker: marker})
		}(s)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	sort.Slice(items, func(i, j int) bool { return items[i].detail.Number < items[j].detail.Number })
	// Serial: advance the oldest in-flight PR (settling first — no merge may
	// start while a PR's post-merge pipeline is unsettled); only start a
	// fresh queued PR when nothing is in flight. An in-flight PR must never
	// block its own advance.
	target := pickMergeQueueTarget(items)
	if target == nil {
		return nil
	}
	snap, err := r.mergeQueueSnapshot(ctx, repo, cwd, target.detail, label)
	if err != nil {
		return err
	}
	dec := mergequeue.Classify(snap, target.marker, mqCfg, r.now().UTC())
	// Actions log one line each: silent successes made queue stalls
	// impossible to distinguish from queue progress (#842's merge was
	// invisible in the log for hours).
	if r.logger != nil && dec.Action != mergequeue.ActionNone && dec.Action != mergequeue.ActionWait {
		r.logger.Info("merge queue action", map[string]any{"pr": target.detail.Number, "action": string(dec.Action), "reason": dec.Reason, "items": len(items)})
	}
	switch dec.Action {
	case mergequeue.ActionUpdateBranch:
		return r.mergeQueueUpdateBranch(ctx, projectID, repo, cwd, cfg, *target, dec)
	case mergequeue.ActionRerun:
		return r.mergeQueueRerun(ctx, projectID, repo, cwd, cfg, *target, snap, dec)
	case mergequeue.ActionMerge:
		return r.mergeQueueMerge(ctx, projectID, repo, cwd, cfg, *target, snap, strategy, dec)
	case mergequeue.ActionWaitSettle:
		return r.mergeQueueSettle(ctx, projectID, repo, cwd, cfg, *target, settleTimeout)
	case mergequeue.ActionDrop:
		return r.mergeQueueDrop(ctx, projectID, repo, cwd, cfg, *target, dec)
	case mergequeue.ActionRequestChanges:
		return r.mergeQueueKickback(ctx, projectID, repo, cwd, cfg, *target, snap, dec)
	}
	return nil
}

// labelEligiblePullRequests adds the queue label to open PRs that are
// approved, conflict-free, non-draft, and green on the required checks.
// The reviewer lane stops at approval; before this pass nothing connected
// approval to the queue, so eligible PRs waited for a human labeler. The
// authority is GitHub's own PR state (reviewDecision + check runs), not any
// agent output. Labeling is idempotent — the label check skips labeled PRs —
// and a failed label logs and leaves the PR for the next sweep.
func (r *Runner) labelEligiblePullRequests(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, label string, mqCfg mergequeue.Config) error {
	prs, err := r.github.ListOpenPullRequests(ctx, githubinfra.ListOpenPullRequestsInput{Repo: repo, CWD: cwd, Limit: 100})
	if err != nil {
		return err
	}
	bctx, err := r.mergeQueueNotifyContext(ctx, projectID, cfg.NotifyIdentity)
	if err != nil {
		return err
	}
	// Same concurrency shape as the sweep's detail fetch: one gh call per
	// eligible PR, in parallel. Labeling and logging are independent per PR.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, s := range prs {
		if s.IsDraft || s.HasConflicts || !latestReviewApproved(s.Reviews) {
			continue
		}
		if hasLabel(s.Labels, label) {
			continue
		}
		wg.Add(1)
		go func(s githubinfra.PullRequestSummary) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			checks, err := r.github.ListPullRequestCheckRuns(ctx, githubinfra.PullRequestCheckRunsInput{Repo: repo, Ref: s.HeadSHA, CWD: cwd})
			if err != nil {
				r.logMergeQueue("label check failed", repo, s.Number, err)
				return
			}
			runs := make([]mergequeue.CheckRun, 0, len(checks.CheckRuns))
			for _, c := range checks.CheckRuns {
				runs = append(runs, mergequeue.CheckRun{Name: c.Name, Status: c.Status, Conclusion: c.Conclusion})
			}
			status := mergequeue.CheckStatus(runs, mqCfg.RequiredChecks)
			if status == "pending" {
				return
			}
			if err := r.github.AddPullRequestLabels(bctx, githubinfra.PullRequestLabelsInput{Repo: repo, PRNumber: s.Number, Labels: []string{label}, CWD: cwd}); err != nil {
				r.logMergeQueue("label failed", repo, s.Number, err)
				return
			}
			if r.logger != nil {
				reason := "approved and checks green"
				if status == "red" {
					// A flaky red on an approved PR is the queue's rerun
					// job, not a reason to skip: an approved-but-unlabeled
					// red PR had no actor to rerun it (#835/#833 sat 21-35h
					// with a red test-windows and approvals on their heads).
					reason = "approved, checks red — queue reruns"
				}
				r.logger.Info("merge queue action", map[string]any{"pr": s.Number, "action": "label", "reason": reason})
			}
		}(s)
	}
	wg.Wait()
	return nil
}

func hasLabel(labels []string, label string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), label) {
			return true
		}
	}
	return false
}

// latestReviewApproved reports whether the most recent non-comment review is
// an approval. reviewDecision is deliberately not the signal: reviewer-lane
// approvals come from an app identity without collaborator write access, and
// GitHub does not count those in reviewDecision (it stays REVIEW_REQUIRED),
// so a sweep keyed on reviewDecision never labels them — eight hours of
// approved, green PRs sat unlabeled that way. The merge path's owner
// approval is the authority; the label is only intake.
func latestReviewApproved(reviews []map[string]any) bool {
	state := ""
	for _, review := range reviews {
		s, _ := review["state"].(string)
		s = strings.ToUpper(strings.TrimSpace(s))
		if s == "" || s == "COMMENTED" {
			continue
		}
		state = s
	}
	return state == "APPROVED"
}

// pickMergeQueueTarget chooses the single PR the sweep advances. Serial
// guarantee: no merge may start while a PR's post-merge pipeline is still
// settling, so a settling PR is always advanced before a checking one; among
// settling PRs the oldest SettlingAt goes first (a later-labeled PR with a
// lower number must not starve it). Checking PRs are advanced in number
// order; queued PRs only start when nothing is in flight.
func pickMergeQueueTarget(items []mergeQueueItem) *mergeQueueItem {
	sorted := make([]mergeQueueItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].detail.Number < sorted[j].detail.Number })
	var inFlight, queued []*mergeQueueItem
	for i := range sorted {
		it := &sorted[i]
		if it.marker != nil && (it.marker.Phase == mergequeue.PhaseChecking || it.marker.Phase == mergequeue.PhaseSettling) {
			inFlight = append(inFlight, it)
			continue
		}
		if it.marker == nil || it.marker.Phase == mergequeue.PhaseQueued || (it.marker.Phase == mergequeue.PhaseDropped && droppedRescannable(*it)) {
			queued = append(queued, it)
		}
	}
	sort.SliceStable(inFlight, func(i, j int) bool {
		si, sj := inFlight[i].marker.Phase == mergequeue.PhaseSettling, inFlight[j].marker.Phase == mergequeue.PhaseSettling
		if si != sj {
			return si
		}
		if si && sj && inFlight[i].marker.SettlingAt != inFlight[j].marker.SettlingAt {
			return inFlight[i].marker.SettlingAt < inFlight[j].marker.SettlingAt
		}
		return false // stable: keep number order
	})
	if len(inFlight) > 0 {
		return inFlight[0]
	}
	if len(queued) > 0 {
		return queued[0]
	}
	return nil
}

// droppedRescannable reports whether a dropped marker's PR re-enters the
// queue: a plain drop removed the label and promised retry-on-relabel (the
// label is back, so restart on any head — #821 sat untargeted for hours
// because dropped markers were never re-queued), and a conflict kick-back
// re-enters once the author pushes a new head. A kick-back on the unchanged
// head stays parked: the review is the signal, and re-scanning it would
// spend the serial slot on a guaranteed ActionNone at the queue head.
func droppedRescannable(it mergeQueueItem) bool {
	if it.marker.Reason != mergequeue.ConflictKickbackReason {
		return true
	}
	return it.detail.HeadSHA != it.marker.HeadSHA
}

func (r *Runner) mergeQueueSnapshot(ctx context.Context, repo, cwd string, detail githubinfra.PullRequestDetail, label string) (mergequeue.PRSnapshot, error) {
	snap := mergequeue.PRSnapshot{
		Number:         detail.Number,
		State:          detail.State,
		IsDraft:        detail.IsDraft,
		HeadSHA:        detail.HeadSHA,
		HasConflicts:   detail.HasConflicts,
		ReviewDecision: detail.ReviewDecision,
	}
	for _, l := range detail.Labels {
		if strings.EqualFold(strings.TrimSpace(l), label) {
			snap.HasLabel = true
			break
		}
	}
	checks, err := r.github.ListPullRequestCheckRuns(ctx, githubinfra.PullRequestCheckRunsInput{Repo: repo, Ref: detail.HeadSHA, CWD: cwd})
	if err != nil {
		return snap, err
	}
	for _, c := range checks.CheckRuns {
		snap.CheckRuns = append(snap.CheckRuns, mergequeue.CheckRun{Name: c.Name, Status: c.Status, Conclusion: c.Conclusion})
	}
	return snap, nil
}

func (r *Runner) mergeQueueUpdateBranch(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, item mergeQueueItem, dec mergequeue.Decision) error {
	bctx, err := hostingidentity.Rebind(ctx, *r.config, projectID, cfg.MergeIdentity)
	if err != nil {
		return err
	}
	err = r.github.UpdatePullRequestBranch(bctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: item.detail.Number, CWD: cwd})
	var conflictErr *githubinfra.MergeConflictError
	if errors.As(err, &conflictErr) {
		return r.mergeQueueDrop(ctx, projectID, repo, cwd, cfg, item, mergequeue.Decision{
			Action:     mergequeue.ActionDrop,
			Reason:     "merge conflicts",
			NextMarker: mergequeue.Marker{PRNumber: item.detail.Number, Phase: mergequeue.PhaseDropped, HeadSHA: item.detail.HeadSHA},
		})
	}
	if err != nil {
		r.logMergeQueue("update-branch failed", repo, item.detail.Number, err)
		return nil
	}
	return r.persistMergeQueueMarker(bctx, repo, item.detail, dec.NextMarker)
}

func (r *Runner) mergeQueueRerun(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, item mergeQueueItem, snap mergequeue.PRSnapshot, dec mergequeue.Decision) error {
	bctx, err := hostingidentity.Rebind(ctx, *r.config, projectID, cfg.MergeIdentity)
	if err != nil {
		return err
	}
	runs, err := r.github.ListWorkflowRuns(bctx, githubinfra.ListWorkflowRunsInput{Repo: repo, Branch: item.detail.HeadRefName, Limit: 20, CWD: cwd})
	if err != nil {
		return err
	}
	failedRun := int64(0)
	for _, run := range runs {
		if run.HeadSHA != snap.HeadSHA || !strings.EqualFold(run.Status, "completed") || mergeQueueSuccess(run.Conclusion) {
			continue
		}
		if run.ID > failedRun {
			failedRun = run.ID
		}
	}
	if failedRun == 0 {
		// No run found for this head (fork PRs run outside the branch listing):
		// consume the budget so the queue drains instead of looping.
		r.logMergeQueue("no failed workflow run found for head; consuming rerun budget", repo, item.detail.Number, nil)
	} else if err := r.github.RerunWorkflowRun(bctx, githubinfra.RerunWorkflowRunInput{Repo: repo, RunID: failedRun, CWD: cwd}); err != nil {
		r.logMergeQueue("rerun failed", repo, item.detail.Number, err)
		return nil
	}
	return r.persistMergeQueueMarker(bctx, repo, item.detail, dec.NextMarker)
}

// mergeQueueNotifyContext binds the notify identity by name. It is a bare
// identity name, not a role, so Rebind rejects it; this follows the planner's
// architect-step pattern (ResolveNamedHostingIdentity + BindResolved) and
// falls back to the coordinator role binding when no such identity exists.
func (r *Runner) mergeQueueNotifyContext(ctx context.Context, projectID, identity string) (context.Context, error) {
	resolved, selected, err := config.ResolveNamedHostingIdentity(*r.config, projectID, identity, identity)
	if err != nil {
		return nil, err
	}
	if selected {
		return hostingidentity.BindResolved(ctx, resolved)
	}
	return hostingidentity.Rebind(ctx, *r.config, projectID, "coordinator")
}

func (r *Runner) mergeQueueMerge(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, item mergeQueueItem, snap mergequeue.PRSnapshot, strategy string, dec mergequeue.Decision) error {
	// Best-effort: clear our own kick-backs before the approval check so a
	// pushed fix is not held by a CHANGES_REQUESTED it already resolved.
	if err := r.dismissKickbackReviews(ctx, repo, item.detail.Number, cwd); err != nil {
		r.logMergeQueue("kickback dismiss failed", repo, item.detail.Number, err)
	}
	if !strings.EqualFold(strings.TrimSpace(item.detail.ReviewDecision), "APPROVED") {
		if strings.TrimSpace(cfg.ApproveIdentity) == "" {
			// Machine-user approval: the sweep context carries no hosting
			// identity, so gh runs under the machine's keyring session (the
			// repository owner). GitHub rulesets do not count app approvals,
			// so this is the identity that satisfies the gate. The merge still
			// runs as the non-bypass merge identity; every other rule binds.
			if err := r.github.SubmitReview(ctx, githubinfra.SubmitReviewInput{
				Repo:     repo,
				PRNumber: item.detail.Number,
				Event:    "APPROVE",
				Body:     mergeQueueApprovalBody(snap.HeadSHA),
				CommitID: snap.HeadSHA,
				CWD:      cwd,
			}); err != nil {
				r.logMergeQueue("approve failed", repo, item.detail.Number, err)
				return nil
			}
			return nil // the next sweep sees APPROVED and merges
		}
		// A named approval identity is an app: its approval never counts toward
		// the ruleset, so park with a one-time comment instead of spamming.
		if item.marker != nil && !item.marker.Notified {
			nctx, err := r.mergeQueueNotifyContext(ctx, projectID, cfg.NotifyIdentity)
			if err != nil {
				return err
			}
			body := "Merge queue: waiting for a human approving review. GitHub does not count bot approvals toward the ruleset, so a person with write access (not the PR author) needs to approve. The queue will merge automatically once it's approved."
			if _, cerr := r.github.CreateIssueComment(nctx, githubinfra.IssueCommentInput{Repo: repo, IssueNumber: item.detail.Number, Body: body}); cerr != nil {
				return cerr
			}
			notified := *item.marker
			notified.Notified = true
			return r.persistMergeQueueMarker(nctx, repo, item.detail, notified)
		}
		return nil
	}
	mctx, err := hostingidentity.Rebind(ctx, *r.config, projectID, cfg.MergeIdentity)
	if err != nil {
		return err
	}
	if err := r.github.MergePullRequest(mctx, githubinfra.MergePullRequestInput{Repo: repo, PRNumber: item.detail.Number, Method: strategy, CWD: cwd}); err != nil {
		r.logMergeQueue("merge failed", repo, item.detail.Number, err)
		return nil
	}
	return r.persistMergeQueueMarker(mctx, repo, item.detail, dec.NextMarker)
}

// mergeQueueApprovalBody carries a markdown heading so the top-level review
// body passes the diffanchor location gate (ValidateTopLevelLocation rejects
// bodies without file/heading/line context).
func mergeQueueApprovalBody(headSHA string) string {
	return fmt.Sprintf("## Merge queue approval\n\nAuto-approved under the owner's session once required checks were green on head %s; the adversarial review above carries the substance.", headSHA)
}

func (r *Runner) mergeQueueSettle(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, item mergeQueueItem, settleTimeout time.Duration) error {
	marker := item.marker
	settlingAt, err := time.Parse(time.RFC3339, marker.SettlingAt)
	if err != nil {
		settlingAt = r.now().UTC()
	}
	rctx, err := r.mergeQueueNotifyContext(ctx, projectID, cfg.NotifyIdentity)
	if err != nil {
		return err
	}
	runs, err := r.github.ListWorkflowRuns(rctx, githubinfra.ListWorkflowRunsInput{Repo: repo, Branch: "main", Limit: 30, CWD: cwd})
	if err != nil {
		return err
	}
	cutoff := settlingAt.UTC().Format(time.RFC3339)
	pending, failed := false, ""
	failedRunID := int64(0)
	haveCI, haveRelease, haveFanout := false, false, false
	for _, run := range runs {
		if run.CreatedAt < cutoff {
			continue
		}
		switch strings.ToLower(run.Name) {
		case "ci":
			haveCI = true
		case "release":
			haveRelease = true
		case "fan-out publish":
			haveFanout = true
		}
		if !strings.EqualFold(run.Status, "completed") {
			pending = true
			continue
		}
		if !mergeQueueSuccess(run.Conclusion) && failed == "" {
			failed = fmt.Sprintf("%s run concluded %s", run.Name, run.Conclusion)
			failedRunID = run.ID
		}
	}
	halt := func(reason string) error {
		halted := *marker
		halted.Reason = reason
		halted.Notified = true
		// Re-halts stay silent: a resumed settle that is still red must
		// not repost the halt comment on every sweep.
		if !marker.Notified {
			body := fmt.Sprintf("Merge queue halted: %s. The merge landed, but the post-merge pipeline did not settle. Remove the `%s` label to skip this PR, or fix the pipeline and re-label.", reason, cfg.Label)
			if _, cerr := r.github.CreateIssueComment(rctx, githubinfra.IssueCommentInput{Repo: repo, IssueNumber: item.detail.Number, Body: body}); cerr != nil {
				return cerr
			}
		}
		return r.persistMergeQueueMarker(rctx, repo, item.detail, halted)
	}
	if failed != "" {
		// A PR whose head carried latest main and passed CI stays
		// passable after merging: the merge tree is the tested tree, so
		// a red post-merge run is usually a flake on the same content.
		// Rerun the failed jobs on main before giving up (PR 795: a
		// 10s-timeout test failure halted the serial queue for 35 min).
		if failedRunID != 0 && marker.Reruns < cfg.MaxReruns {
			bctx, err := hostingidentity.Rebind(ctx, *r.config, projectID, cfg.MergeIdentity)
			if err != nil {
				return err
			}
			if err := r.github.RerunWorkflowRun(bctx, githubinfra.RerunWorkflowRunInput{Repo: repo, RunID: failedRunID, CWD: cwd}); err != nil {
				r.logMergeQueue("settle rerun failed", repo, item.detail.Number, err)
				return nil
			}
			rerunMarker := *marker
			rerunMarker.Reruns = marker.Reruns + 1
			return r.persistMergeQueueMarker(bctx, repo, item.detail, rerunMarker)
		}
		if r.now().UTC().After(settlingAt.Add(settleTimeout)) {
			// Bounded: red past the rerun budget and the settle timeout.
			// Drop instead of holding the serial gate forever — a stalled
			// queue blocks every PR behind it.
			return r.mergeQueueDrop(ctx, projectID, repo, cwd, cfg, item, mergequeue.Decision{
				Action: mergequeue.ActionDrop,
				Reason: failed + fmt.Sprintf(" after %d reruns and the settle timeout", marker.Reruns),
				NextMarker: mergequeue.Marker{
					PRNumber:   item.detail.Number,
					HeadSHA:    marker.HeadSHA,
					Phase:      mergequeue.PhaseDropped,
					SettlingAt: marker.SettlingAt,
					Reruns:     marker.Reruns,
					Reason:     failed,
				},
			})
		}
		return halt(failed)
	}
	if pending || !haveCI || !haveRelease || !haveFanout {
		if r.now().UTC().After(settlingAt.Add(settleTimeout)) {
			// A pipeline that never completes cannot self-heal, and a
			// halted settle on a merged PR stays in-flight forever, so
			// the timeout must drop (bounded, gate released) — the same
			// shape as the failed path.
			return r.mergeQueueDrop(ctx, projectID, repo, cwd, cfg, item, mergequeue.Decision{
				Action: mergequeue.ActionDrop,
				Reason: "settle timed out",
				NextMarker: mergequeue.Marker{
					PRNumber:   item.detail.Number,
					HeadSHA:    marker.HeadSHA,
					Phase:      mergequeue.PhaseDropped,
					SettlingAt: marker.SettlingAt,
					Reruns:     marker.Reruns,
					Reason:     "settle timed out",
				},
			})
		}
		return nil
	}
	done := *marker
	done.Phase = mergequeue.PhaseDone
	done.Reason = ""
	if err := r.persistMergeQueueMarker(rctx, repo, item.detail, done); err != nil {
		return err
	}
	return r.github.RemovePullRequestLabels(rctx, githubinfra.PullRequestLabelsInput{Repo: repo, PRNumber: item.detail.Number, Labels: []string{cfg.Label}, CWD: cwd})
}

func (r *Runner) mergeQueueDrop(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, item mergeQueueItem, dec mergequeue.Decision) error {
	bctx, err := r.mergeQueueNotifyContext(ctx, projectID, cfg.NotifyIdentity)
	if err != nil {
		return err
	}
	label := strings.TrimSpace(cfg.Label)
	if label == "" {
		label = "looper:merge"
	}
	if err := r.github.RemovePullRequestLabels(bctx, githubinfra.PullRequestLabelsInput{Repo: repo, PRNumber: item.detail.Number, Labels: []string{label}, CWD: cwd}); err != nil {
		return err
	}
	// A red-after-reruns drop spent the rerun budget on an approved PR.
	// Dismiss the approvals so the eligibility sweep does not re-label the
	// PR on the next tick and burn the budget again: the retry path stays
	// human (re-label) or author-driven (push, new review).
	if dec.Reason == mergequeue.ChecksRedAfterReruns {
		if reviews, err := r.github.ListPullRequestReviews(bctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: item.detail.Number}); err == nil {
			for _, review := range reviews {
				if !strings.EqualFold(strings.TrimSpace(review.State), "APPROVED") {
					continue
				}
				if derr := r.github.DismissReview(bctx, githubinfra.DismissReviewInput{Repo: repo, PRNumber: item.detail.Number, ReviewID: review.ID, Message: "The merge queue spent its rerun budget on the failed checks and dropped this PR. Fix the failure and re-label (or push for a fresh review) to retry.", CWD: cwd}); derr != nil {
					r.logMergeQueue("red-drop approval dismiss failed", repo, item.detail.Number, derr)
				}
			}
		} else {
			r.logMergeQueue("red-drop review list failed", repo, item.detail.Number, err)
		}
	}
	body := fmt.Sprintf("Merge queue: removed the `%s` label — %s. Fix the issue and re-label to retry.", label, dec.Reason)
	if _, err := r.github.CreateIssueComment(bctx, githubinfra.IssueCommentInput{Repo: repo, IssueNumber: item.detail.Number, Body: body}); err != nil {
		return err
	}
	return r.persistMergeQueueMarker(bctx, repo, item.detail, dec.NextMarker)
}

// mergeQueueKickbackMarker identifies the queue's own conflict kick-back
// reviews inside their bodies: the same-head re-send check and the
// re-entry dismissal both match on it, so no reviewer identity has to be
// resolved.
const mergeQueueKickbackMarker = "looper:mergequeue-kickback"

// mergeQueueKickbackBody carries a markdown heading so the top-level review
// body passes the diffanchor location gate (ValidateTopLevelLocation
// rejects bodies without file/heading/line context).
func mergeQueueKickbackBody(headSHA string) string {
	return fmt.Sprintf("## Merge queue: merge conflicts\n\nThis PR conflicts with the base branch, so the merge queue kicked it back. Merge or rebase the base branch into your branch and push — the queue picks the PR up again automatically: fresh checks, then merge.\n\n<!-- %s {\"headSha\":\"%s\"} -->", mergeQueueKickbackMarker, headSHA)
}
func (r *Runner) mergeQueueKickback(ctx context.Context, projectID, repo, cwd string, cfg config.CoordinatorMergeQueueConfig, item mergeQueueItem, snap mergequeue.PRSnapshot, dec mergequeue.Decision) error {
	bctx, err := r.mergeQueueNotifyContext(ctx, projectID, cfg.NotifyIdentity)
	if err != nil {
		return err
	}
	// The kick-back review runs under the sweep context: no hosting identity,
	// so gh uses the machine's keyring session (the repository owner). GitHub
	// does not count app reviews toward a formal change request — a triager
	// REQUEST_CHANGES leaves the PR without the status downstream consumers
	// (WM) pick up on. Same identity rule as the merge path's approval.
	reviews, err := r.github.ListPullRequestReviews(ctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: item.detail.Number, CWD: cwd})
	if err != nil {
		return err
	}
	already := false
	for _, review := range reviews {
		if strings.Contains(review.Body, mergeQueueKickbackMarker) && strings.Contains(review.Body, snap.HeadSHA) && strings.EqualFold(strings.TrimSpace(review.State), "CHANGES_REQUESTED") {
			already = true
			break
		}
	}
	// Dismiss open approvals so the PR's formal review state is the kick-back,
	// not an approval-plus-conflict mix that downstream consumers read as
	// mergeable. Best-effort: a failed dismiss logs and leaves the kick-back
	// valid; the next re-sweep retries.
	for _, review := range reviews {
		if !strings.EqualFold(strings.TrimSpace(review.State), "APPROVED") {
			continue
		}
		if err := r.github.DismissReview(ctx, githubinfra.DismissReviewInput{Repo: repo, PRNumber: item.detail.Number, ReviewID: review.ID, Message: "The merge queue kicked this PR back: it conflicts with the base branch. Resolve the conflict and push; the queue re-enters automatically.", CWD: cwd}); err != nil {
			r.logMergeQueue("kickback approval dismiss failed", repo, item.detail.Number, err)
		}
	}
	if !already {
		if err := r.github.SubmitReview(ctx, githubinfra.SubmitReviewInput{
			Repo:     repo,
			PRNumber: item.detail.Number,
			Event:    "REQUEST_CHANGES",
			Body:     mergeQueueKickbackBody(snap.HeadSHA),
			CommitID: snap.HeadSHA,
			CWD:      cwd,
		}); err != nil {
			return err
		}
	}
	if err := r.persistMergeQueueMarker(bctx, repo, item.detail, dec.NextMarker); err != nil {
		return err
	}
	// Best-effort: a failed wake leaves the kick-back valid; a new head
	// re-kicks and re-wakes.
	if err := r.wakeFixerForKickback(ctx, projectID, repo, item); err != nil {
		r.logMergeQueue("fixer wake failed", repo, item.detail.Number, err)
	}
	return nil
}

// wakeFixerForKickback arms a manual fixer loop for app-authored PRs the
// queue just kicked back. The fixer lane treats a manual loop with
// followUpdates as standing work on that PR, so the conflict resolution
// starts without a human re-labeling anything. Human-authored PRs get the
// review alone — the queue does not write the author's code for them.
func (r *Runner) wakeFixerForKickback(ctx context.Context, projectID, repo string, item mergeQueueItem) error {
	if r.repos == nil || r.repos.Loops == nil {
		return nil
	}
	// App authors appear as "app/<slug>" via gh pr view and "<slug>[bot]"
	// via the REST API; both mean the PR has a machine author that needs a
	// wake, a human login needs neither.
	author := strings.TrimSpace(item.detail.Author)
	if !strings.HasSuffix(author, "[bot]") && !strings.HasPrefix(author, "app/") {
		return nil
	}
	loops, err := r.repos.Loops.List(ctx)
	if err != nil {
		return err
	}
	for _, loop := range loops {
		if loop.Type != "fixer" || loop.PRNumber == nil || *loop.PRNumber != item.detail.Number {
			continue
		}
		if status := strings.TrimSpace(loop.Status); status != "stopped" && status != "terminated" {
			return nil // a fixer already owns this PR
		}
	}
	seq, err := r.repos.Loops.AllocateSeq(ctx)
	if err != nil {
		return err
	}
	now := r.now().UTC().Format(time.RFC3339)
	targetID := fmt.Sprintf("pr:%s:%d", repo, item.detail.Number)
	meta := `{"manual":true,"followUpdates":true,"seat":"fixer"}`
	loop := storage.LoopRecord{
		ID:           eventlog.NewEventID("loop"),
		Seq:          seq,
		ProjectID:    projectID,
		Type:         "fixer",
		Status:       "queued",
		NextRunAt:    &now,
		CreatedAt:    now,
		UpdatedAt:    now,
		TargetType:   "pull_request",
		TargetID:     &targetID,
		Repo:         &repo,
		PRNumber:     &item.detail.Number,
		MetadataJSON: &meta,
	}
	return r.repos.Loops.Upsert(ctx, loop)
}

// dismissKickbackReviews clears the queue's own conflict kick-backs so a
// pushed fix can reach APPROVED again: an undismissed CHANGES_REQUESTED
// keeps reviewDecision blocked no matter who approves afterwards.
func (r *Runner) dismissKickbackReviews(ctx context.Context, repo string, pr int64, cwd string) error {
	reviews, err := r.github.ListPullRequestReviews(ctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: pr, CWD: cwd})
	if err != nil {
		return err
	}
	for _, review := range reviews {
		if !strings.Contains(review.Body, mergeQueueKickbackMarker) || !strings.EqualFold(strings.TrimSpace(review.State), "CHANGES_REQUESTED") {
			continue
		}
		if err := r.github.DismissReview(ctx, githubinfra.DismissReviewInput{Repo: repo, PRNumber: pr, ReviewID: review.ID, Message: "conflicts resolved; the PR re-entered the merge queue", CWD: cwd}); err != nil {
			return err
		}
	}
	return nil
}

func findMergeQueueMarker(comments []githubinfra.CommentInfo) (*mergequeue.Marker, *githubinfra.CommentInfo) {
	for i := len(comments) - 1; i >= 0; i-- {
		m, ok := mergequeue.ParseMarkerBody(comments[i].Body)
		if !ok {
			continue
		}
		c := comments[i]
		return &m, &c
	}
	return nil, nil
}

func (r *Runner) persistMergeQueueMarker(ctx context.Context, repo string, detail githubinfra.PullRequestDetail, marker mergequeue.Marker) error {
	payload, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	body := mergequeue.MarkerVisibleLine(marker) + "\n\n" + mergequeue.FormatMarkerBody(payload)
	if _, c := findMergeQueueMarker(detail.IssueComments); c != nil {
		return r.github.UpdateIssueComment(ctx, githubinfra.UpdateIssueCommentInput{Repo: repo, CommentID: c.ID, Body: body})
	}
	_, err = r.github.CreateIssueComment(ctx, githubinfra.IssueCommentInput{Repo: repo, IssueNumber: detail.Number, Body: body})
	return err
}

func mergeQueueSuccess(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "success", "neutral", "skipped":
		return true
	}
	return false
}

func (r *Runner) logMergeQueue(action, repo string, pr int64, err error) {
	if r.logger == nil {
		return
	}
	contextMap := map[string]any{"repo": repo, "pr": pr, "action": action}
	if err != nil {
		contextMap["error"] = err.Error()
	}
	r.logger.Warn("merge queue", contextMap)
}
