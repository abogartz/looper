package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nexu-io/looper/internal/domain"
	"github.com/nexu-io/looper/internal/eventlog"
	"github.com/nexu-io/looper/internal/flow"
	"github.com/nexu-io/looper/internal/storage"
)

// flowWrapper is the JSON payload stored in a flow loop's ConfigJSON. It is
// an alias for flow.Wrapper so the API that creates flow loops and the lane
// that advances them cannot drift apart on JSON keys.
type flowWrapper = flow.Wrapper

// runFlowLane advances every active flow loop for one project and returns
// the queue items it created, so the caller can track them for the claim
// phase. The flow lane needs no runner interface: it creates the child
// loops and queue items the existing role runners already know how to
// claim. Per-loop errors are logged and skipped so one broken flow document
// cannot stall the others; only infrastructure failures (listing loops)
// propagate.
func runFlowLane(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo string) ([]storage.QueueItemRecord, error) {
	loops, err := input.Repos.Loops.ListFiltered(ctx, storage.ListLoopsOptions{ProjectID: project.ID})
	if err != nil {
		return nil, err
	}
	var items []storage.QueueItemRecord
	for _, loop := range loops {
		if err := ctx.Err(); err != nil {
			return items, err
		}
		if loop.Type != string(domain.LoopTypeFlow) || !flowLoopActive(loop.Status) {
			continue
		}
		// The child loops must target the repo the flow's issue lives in,
		// which is not necessarily the repo this scheduler iteration covers
		// on a multi-repo project; derive it from the loop's own target.
		loopRepo := flowLoopRepo(loop)
		if loopRepo == "" {
			loopRepo = repo
		}
		created, err := advanceFlowLoop(ctx, input, loop, loopRepo)
		if err != nil {
			if input.Logger != nil {
				input.Logger.Warn("flow lane skipped loop", map[string]any{"projectId": project.ID, "repo": loopRepo, "loopId": loop.ID, "error": err.Error()})
			}
			continue
		}
		items = append(items, created...)
	}
	return items, nil
}

// flowLoopRepo extracts the repo from an `issue:<repo>:<n>` target id and
// returns an empty string when the target is missing or malformed.
func flowLoopRepo(loop storage.LoopRecord) string {
	target := derefString(loop.TargetID)
	if !strings.HasPrefix(target, "issue:") {
		return ""
	}
	parts := strings.Split(target, ":")
	if len(parts) < 3 {
		return ""
	}
	return strings.Join(parts[1:len(parts)-1], ":")
}

// flowLoopActive mirrors the active-status SQL filter: paused and terminal
// loop statuses no longer advance.
func flowLoopActive(status string) bool {
	switch status {
	case "paused", "completed", "failed", "interrupted", "terminated", "stopped", "awaiting_human":
		return false
	}
	return true
}

func flowNowISO(input defaultSchedulerTickInput) string {
	nowFn := input.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return formatJavaScriptISOString(nowFn())
}

// advanceFlowLoop moves one flow loop one engine step: either it starts the
// next eligible step (creating the child loop and queue item that carries
// the work) or it watches the running child loop and records its outcome.
func advanceFlowLoop(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, repo string) ([]storage.QueueItemRecord, error) {
	if loop.ConfigJSON == nil || strings.TrimSpace(*loop.ConfigJSON) == "" {
		return nil, fmt.Errorf("flow loop %s has no flow document", loop.ID)
	}
	var wrapper flowWrapper
	if err := json.Unmarshal([]byte(*loop.ConfigJSON), &wrapper); err != nil {
		return nil, fmt.Errorf("flow loop %s has invalid flow document: %w", loop.ID, err)
	}
	document := wrapper.Flow
	document.Dir = wrapper.Dir
	state := wrapper.State
	obs := flow.Observation{ReviewOutcome: state.LastReview}
	nowISO := flowNowISO(input)
	if state.Current == "" {
		return startNextFlowStep(ctx, input, loop, document, state, obs, &wrapper, repo, nowISO)
	}
	return nil, watchFlowStep(ctx, input, loop, document, state, &wrapper, nowISO)
}

// startNextFlowStep records newly gated steps as skipped (so downstream
// needs resolve instead of deadlocking), asks the engine for the next
// eligible step, and either settles the flow loop or creates the child loop
// and queue item for the step.
func startNextFlowStep(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, document flow.Flow, state flow.State, obs flow.Observation, wrapper *flowWrapper, repo string, nowISO string) ([]storage.QueueItemRecord, error) {
	for _, id := range flow.Skipped(document, state, obs) {
		if _, done := state.Completed[id]; done {
			continue
		}
		step, ok := document.StepByID(id)
		if !ok {
			continue
		}
		state = flow.FinishStep(document, state, step, flow.OutcomeSkipped)
	}
	step, done, err := flow.Next(document, state, obs)
	if err != nil {
		return nil, err
	}
	if done {
		return nil, settleFlowLoop(ctx, input, loop, document, state, wrapper, nowISO)
	}
	issueNumber := flowIssueNumber(derefString(loop.TargetID))
	if (step.Role == "planner" || step.Role == "worker") && issueNumber <= 0 {
		return nil, fmt.Errorf("flow loop %s step %q needs an issue target, got target id %q", loop.ID, step.ID, derefString(loop.TargetID))
	}
	prompt, err := os.ReadFile(document.PromptPath(step))
	if err != nil {
		return nil, fmt.Errorf("step %q prompt %s unreadable: %w", step.ID, document.PromptPath(step), err)
	}
	child, payload, err := createFlowStepChild(ctx, input, loop, document, step, repo, issueNumber, wrapper.PRNumber, wrapper.SpecPath, string(prompt), nowISO)
	if err != nil {
		return nil, err
	}
	// The dedupe key is stable within one iteration of a step: it uses the
	// iteration count already persisted in state, so a crash between item
	// creation and state persistence reuses the same item instead of
	// double-enqueueing, and the reused item's child loop id (not the
	// freshly created one) is what state records.
	dedupeKey := fmt.Sprintf("flow:%s:%s:%d", loop.ID, step.ID, state.Iterations[step.ID])
	item, created, err := createFlowStepItem(ctx, input, step, child, repo, issueNumber, dedupeKey, payload, nowISO)
	if err != nil {
		return nil, err
	}
	childID := child.ID
	if !created && item.LoopID != nil {
		childID = *item.LoopID
	}
	state = flow.StartStep(state, step, childID)
	wrapper.State = state
	if err := persistFlowState(ctx, input, loop, wrapper, nowISO); err != nil {
		return nil, err
	}
	if created && input.RequestSchedulerWake != nil {
		input.RequestSchedulerWake()
	}
	return []storage.QueueItemRecord{item}, nil
}

// createFlowStepChild builds the child loop for a step. Issue-targeted steps
// (planner, worker) target the flow's issue; PR-targeted steps (reviewer,
// fixer) require the PR number the worker step recorded, and fail loudly
// when it is missing because that means the flow document is wrong.
func createFlowStepChild(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, document flow.Flow, step flow.Step, repo string, issueNumber, prNumber int64, specPath, prompt, nowISO string) (storage.LoopRecord, map[string]any, error) {
	seq, err := input.Repos.Loops.AllocateSeq(ctx)
	if err != nil {
		return storage.LoopRecord{}, nil, err
	}
	child := storage.LoopRecord{ID: eventlog.NewEventID("loop"), Seq: seq, ProjectID: loop.ProjectID, Type: step.Role, Status: "queued", NextRunAt: &nowISO, CreatedAt: nowISO, UpdatedAt: nowISO}
	payload := map[string]any{"prompt": prompt}
	switch step.Role {
	case "planner":
		targetID := fmt.Sprintf("issue:%s:%d", repo, issueNumber)
		child.TargetType = "issue"
		child.TargetID = &targetID
		child.Repo = &repo
		meta, metaErr := mergeFlowLoopMetadata(nil, map[string]any{"manual": true, "issueNumber": issueNumber, "flowStep": step.ID})
		if metaErr != nil {
			return storage.LoopRecord{}, nil, metaErr
		}
		child.MetadataJSON = &meta
		payload["issueNumber"] = issueNumber
		payload["manual"] = true
	case "worker":
		targetID := fmt.Sprintf("issue:%s:%d", repo, issueNumber)
		child.TargetType = "issue"
		child.TargetID = &targetID
		child.Repo = &repo
		payload["executionMode"] = "create-pr"
		payload["repo"] = repo
		payload["title"] = fmt.Sprintf("flow %s step %s", document.Name, step.ID)
		payload["issueNumber"] = issueNumber
		payload["issueUrl"] = fmt.Sprintf("https://github.com/%s/issues/%d", repo, issueNumber)
		if specPath != "" {
			payload["specPath"] = specPath
		}
	case "reviewer", "fixer":
		if prNumber == 0 {
			return storage.LoopRecord{}, nil, fmt.Errorf("step %q of flow %q targets a pull request but no PR number is recorded yet", step.ID, document.Name)
		}
		targetID := fmt.Sprintf("pr:%s:%d", repo, prNumber)
		child.TargetType = "pull_request"
		child.TargetID = &targetID
		child.Repo = &repo
		child.PRNumber = &prNumber
		// manual: true marks these children as lane-driven so the role runners
		// skip auto-lane filters: reviewers are not gated on GitHub review
		// requests (the lane queues the review explicitly) and fixers are not
		// gated on PR authorship.
		meta, metaErr := mergeFlowLoopMetadata(nil, map[string]any{"manual": true, "flowStep": step.ID})
		if metaErr != nil {
			return storage.LoopRecord{}, nil, metaErr
		}
		child.MetadataJSON = &meta
	default:
		return storage.LoopRecord{}, nil, fmt.Errorf("step %q of flow %q has unknown role %q", step.ID, document.Name, step.Role)
	}
	if step.Model != "" {
		payload["model"] = step.Model
	}
	if err := input.Repos.Loops.Upsert(ctx, child); err != nil {
		return storage.LoopRecord{}, nil, err
	}
	return child, payload, nil
}

// createFlowStepItem enqueues the role-typed queue item for a child loop.
func createFlowStepItem(ctx context.Context, input defaultSchedulerTickInput, step flow.Step, child storage.LoopRecord, repo string, issueNumber int64, dedupeKey string, payload map[string]any, nowISO string) (storage.QueueItemRecord, bool, error) {
	lockKey := storage.IssueLockKey(child.ProjectID, repo, issueNumber)
	if child.TargetType == "pull_request" {
		lockKey = storage.PullRequestLockKey(child.ProjectID, repo, *child.PRNumber)
	}
	maxAttempts := int64(3)
	priority := storage.QueuePriorityWorker
	switch step.Role {
	case "planner":
		priority = storage.QueuePriorityPlanner
	case "reviewer":
		priority = storage.QueuePriorityReviewer
		maxAttempts = 5
	case "fixer":
		priority = storage.QueuePriorityFixer
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return storage.QueueItemRecord{}, false, err
	}
	payloadJSON := string(payloadBytes)
	projectID := child.ProjectID
	loopID := child.ID
	item := storage.QueueItemRecord{ID: eventlog.NewEventID("queue"), ProjectID: &projectID, LoopID: &loopID, Type: step.Role, TargetType: child.TargetType, TargetID: derefString(child.TargetID), Repo: &repo, PRNumber: child.PRNumber, DedupeKey: dedupeKey, Priority: priority, Status: "queued", AvailableAt: nowISO, Attempts: 0, MaxAttempts: maxAttempts, LockKey: &lockKey, PayloadJSON: &payloadJSON, CreatedAt: nowISO, UpdatedAt: nowISO}
	persisted, created, err := input.Repos.Queue.CreateOrGetActiveByDedupe(ctx, item)
	return persisted, created, err
}

// watchFlowStep reads the running child loop and, once it settles, derives
// the step outcome and advances the engine. Reviewer verdicts come from the
// child loop's published-review metadata; the worker step records its created
// PR number and the planner step records its spec path onto the wrapper for
// later steps.
func watchFlowStep(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, document flow.Flow, state flow.State, wrapper *flowWrapper, nowISO string) error {
	if state.ChildLoopID == "" {
		return nil
	}
	child, err := input.Repos.Loops.GetByID(ctx, state.ChildLoopID)
	if err != nil {
		return err
	}
	step, ok := document.StepByID(state.Current)
	if !ok {
		return fmt.Errorf("flow %q state references unknown step %q", document.Name, state.Current)
	}
	outcome := ""
	switch {
	case child == nil:
		if input.Logger != nil {
			input.Logger.Warn("flow step child loop missing", map[string]any{"projectId": loop.ProjectID, "loopId": loop.ID, "step": step.ID, "childLoopId": state.ChildLoopID})
		}
		outcome = flow.OutcomeFailed
	case child.Status == "failed" || child.Status == "manual_intervention":
		outcome = flow.OutcomeFailed
	case child.Status == "completed":
		outcome = deriveFlowStepOutcome(*child, step.Role, wrapper)
	default:
		return nil
	}
	state = flow.FinishStep(document, state, step, outcome)
	wrapper.State = state
	return persistFlowState(ctx, input, loop, wrapper, nowISO)
}

func deriveFlowStepOutcome(child storage.LoopRecord, role string, wrapper *flowWrapper) string {
	switch role {
	case "reviewer":
		meta := map[string]any{}
		if child.MetadataJSON != nil {
			_ = json.Unmarshal([]byte(*child.MetadataJSON), &meta)
		}
		switch event, _ := meta["lastReviewEvent"].(string); event {
		case string(reviewerApproveEvent):
			return flow.OutcomeApproved
		case string(reviewerRequestChangesEvent):
			return flow.OutcomeChangesRequested
		}
		return flow.OutcomeCompleted
	case "worker":
		if child.PRNumber != nil && *child.PRNumber > 0 {
			wrapper.PRNumber = *child.PRNumber
		}
		return flow.OutcomeCompleted
	case "planner":
		meta := map[string]any{}
		if child.MetadataJSON != nil {
			_ = json.Unmarshal([]byte(*child.MetadataJSON), &meta)
		}
		if specPath, _ := meta["specPath"].(string); specPath != "" {
			wrapper.SpecPath = specPath
		}
		return flow.OutcomeCompleted
	}
	return flow.OutcomeCompleted
}

// ReviewEvent values mirrored from internal/reviewer so the flow lane does
// not import the reviewer package just for constants.
const (
	reviewerApproveEvent        = "APPROVE"
	reviewerRequestChangesEvent = "REQUEST_CHANGES"
)

// settleFlowLoop ends the flow loop: failed when any step failed, otherwise
// completed with the engine's final outcome recorded in metadata.
func settleFlowLoop(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, document flow.Flow, state flow.State, wrapper *flowWrapper, nowISO string) error {
	failedStep := ""
	for id, outcome := range state.Completed {
		if outcome == flow.OutcomeFailed {
			failedStep = id
			break
		}
	}
	updated := loop
	updated.UpdatedAt = nowISO
	merge := map[string]any{}
	if failedStep != "" {
		updated.Status = "failed"
		merge["flowOutcome"] = "failed"
		merge["flowFailedStep"] = failedStep
	} else {
		updated.Status = "completed"
		merge["flowOutcome"] = flow.FinalOutcome(document, state)
	}
	metadata, err := mergeFlowLoopMetadata(loop.MetadataJSON, merge)
	if err != nil {
		return err
	}
	updated.MetadataJSON = &metadata
	wrapper.State = state
	configBytes, err := json.Marshal(wrapper)
	if err != nil {
		return err
	}
	configJSON := string(configBytes)
	updated.ConfigJSON = &configJSON
	if _, err := input.Repos.Loops.UpdateIfMatch(ctx, updated, loop.Status, loop.MetadataJSON); err != nil {
		return err
	}
	return nil
}

// persistFlowState writes the wrapper (with the updated engine state) back to
// the flow loop via status+metadata compare-and-set. A lost CAS means another
// writer moved the loop; the lane logs and lets the next tick reconcile.
func persistFlowState(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, wrapper *flowWrapper, nowISO string) error {
	configBytes, err := json.Marshal(wrapper)
	if err != nil {
		return err
	}
	configJSON := string(configBytes)
	updated := loop
	updated.ConfigJSON = &configJSON
	updated.UpdatedAt = nowISO
	applied, err := input.Repos.Loops.UpdateIfMatch(ctx, updated, loop.Status, loop.MetadataJSON)
	if err != nil {
		return err
	}
	if !applied && input.Logger != nil {
		input.Logger.Warn("flow state CAS lost", map[string]any{"projectId": loop.ProjectID, "loopId": loop.ID})
	}
	return nil
}

func mergeFlowLoopMetadata(current *string, merge map[string]any) (string, error) {
	meta := map[string]any{}
	if current != nil && strings.TrimSpace(*current) != "" {
		if err := json.Unmarshal([]byte(*current), &meta); err != nil {
			return "", err
		}
	}
	for key, value := range merge {
		meta[key] = value
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// flowIssueNumber parses the issue number out of an `issue:<repo>:<n>` target.
func flowIssueNumber(targetID string) int64 {
	parts := strings.Split(targetID, ":")
	if len(parts) < 2 {
		return 0
	}
	number, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	return number
}
