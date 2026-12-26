package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/domain"
	"github.com/nexu-io/looper/internal/eventlog"
	"github.com/nexu-io/looper/internal/flow"
	githubinfra "github.com/nexu-io/looper/internal/infra/github"
	"github.com/nexu-io/looper/internal/storage"
	"github.com/nexu-io/looper/internal/workflow"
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
	if !strings.HasPrefix(target, "issue:") && !strings.HasPrefix(target, "pr:") {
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
	obs := flow.Observation{ReviewOutcome: state.LastReview, Severity: wrapper.Severity}
	nowISO := flowNowISO(input)
	if state.Current == "" {
		return startNextFlowStep(ctx, input, loop, document, state, obs, &wrapper, repo, nowISO)
	}
	return nil, watchFlowStep(ctx, input, loop, document, state, &wrapper, repo, nowISO)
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
	if execRole := step.ExecutionRole(); (execRole == "planner" || execRole == "worker") && issueNumber <= 0 {
		return nil, fmt.Errorf("flow loop %s step %q needs an issue target, got target id %q", loop.ID, step.ID, derefString(loop.TargetID))
	}
	prompt, err := os.ReadFile(document.PromptPath(step))
	if err != nil {
		return nil, fmt.Errorf("step %q prompt %s unreadable: %w", step.ID, document.PromptPath(step), err)
	}
	child, payload, err := createFlowStepChild(ctx, input, loop, document, step, repo, issueNumber, wrapper.PRNumber, wrapper.SpecPath, wrapper.IssueTitle, wrapper.Severity, string(prompt), nowISO)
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
func createFlowStepChild(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, document flow.Flow, step flow.Step, repo string, issueNumber, prNumber int64, specPath, issueTitle, severity, prompt, nowISO string) (storage.LoopRecord, map[string]any, error) {
	seq, err := input.Repos.Loops.AllocateSeq(ctx)
	if err != nil {
		return storage.LoopRecord{}, nil, err
	}
	child := storage.LoopRecord{ID: eventlog.NewEventID("loop"), Seq: seq, ProjectID: loop.ProjectID, Type: step.ExecutionRole(), Status: "queued", NextRunAt: &nowISO, CreatedAt: nowISO, UpdatedAt: nowISO}
	payload := map[string]any{"prompt": prompt}
	switch step.ExecutionRole() {
	case "planner":
		targetID := fmt.Sprintf("issue:%s:%d", repo, issueNumber)
		child.TargetType = "issue"
		child.TargetID = &targetID
		child.Repo = &repo
		meta, metaErr := mergeFlowLoopMetadata(nil, map[string]any{"manual": true, "issueNumber": issueNumber, "flowStep": step.ID, "seat": step.Role})
		if metaErr != nil {
			return storage.LoopRecord{}, nil, metaErr
		}
		child.MetadataJSON = &meta
		payload["issueNumber"] = issueNumber
		payload["manual"] = true
		payload["flowStep"] = step.ID
		if step.Artifact == "ticket" {
			payload["artifact"] = "ticket"
		}
	case "worker":
		targetID := fmt.Sprintf("issue:%s:%d", repo, issueNumber)
		child.TargetType = "issue"
		child.TargetID = &targetID
		child.Repo = &repo
		payload["executionMode"] = "create-pr"
		payload["repo"] = repo
		payload["title"] = fmt.Sprintf("flow %s step %s", document.Name, step.ID)
		if strings.TrimSpace(issueTitle) != "" {
			payload["title"] = issueTitle
		}
		payload["issueNumber"] = issueNumber
		payload["issueUrl"] = fmt.Sprintf("https://github.com/%s/issues/%d", repo, issueNumber)
		if specPath != "" {
			payload["specPath"] = specPath
		}
		meta, metaErr := mergeFlowLoopMetadata(nil, map[string]any{"flowStep": step.ID, "seat": step.Role})
		if metaErr != nil {
			return storage.LoopRecord{}, nil, metaErr
		}
		child.MetadataJSON = &meta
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
		meta, metaErr := mergeFlowLoopMetadata(nil, map[string]any{"manual": true, "flowStep": step.ID, "seat": step.Role})
		if metaErr != nil {
			return storage.LoopRecord{}, nil, metaErr
		}
		child.MetadataJSON = &meta
	default:
		return storage.LoopRecord{}, nil, fmt.Errorf("step %q of flow %q has unknown role %q (runner %q)", step.ID, document.Name, step.Role, step.ExecutionRole())
	}
	if model := step.EffectiveModel(severity); strings.TrimSpace(model) != "" {
		payload["model"] = model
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
	switch step.ExecutionRole() {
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
	item := storage.QueueItemRecord{ID: eventlog.NewEventID("queue"), ProjectID: &projectID, LoopID: &loopID, Type: step.ExecutionRole(), TargetType: child.TargetType, TargetID: derefString(child.TargetID), Repo: &repo, PRNumber: child.PRNumber, DedupeKey: dedupeKey, Priority: priority, Status: "queued", AvailableAt: nowISO, Attempts: 0, MaxAttempts: maxAttempts, LockKey: &lockKey, PayloadJSON: &payloadJSON, CreatedAt: nowISO, UpdatedAt: nowISO}
	persisted, created, err := input.Repos.Queue.CreateOrGetActiveByDedupe(ctx, item)
	return persisted, created, err
}

// watchFlowStep reads the running child loop and, once it settles, derives
// the step outcome and advances the engine. Reviewer verdicts come from the
// child loop's published-review metadata; the worker step records its created
// PR number and the planner step records its spec path onto the wrapper for
// later steps.
func watchFlowStep(ctx context.Context, input defaultSchedulerTickInput, loop storage.LoopRecord, document flow.Flow, state flow.State, wrapper *flowWrapper, repo, nowISO string) error {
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
		outcome = deriveFlowStepOutcome(*child, step, wrapper)
	default:
		return nil
	}
	if outcome == flow.OutcomeCompleted && step.ID == "triage" && input.GitHubGateway != nil {
		oc, sev, terr := triageOutcomeAfterStep(ctx, input.GitHubGateway, repo, flowIssueNumber(derefString(loop.TargetID)), wrapper.Severity)
		if terr != nil {
			if input.Logger != nil {
				input.Logger.Warn("flow lane could not read back triage severity", map[string]any{"projectId": loop.ProjectID, "loopId": loop.ID, "error": terr.Error()})
			}
		} else {
			outcome = oc
			wrapper.Severity = sev
		}
	}
	// External reviews submitted while our reviewer was running are not in
	// its snapshot. If an outside reviewer (e.g. WM) requested changes after
	// the reviewer step started, do not settle on our APPROVE: route to the
	// fixer instead (its runner reads live PR threads at start, WM's
	// included). The reverse never applies: an external APPROVE does not
	// override our reviewer's changes-requested verdict.
	if outcome == flow.OutcomeApproved && step.ExecutionRole() == "reviewer" && input.GitHubGateway != nil && wrapper.PRNumber > 0 {
		if cutoff, perr := time.Parse(time.RFC3339Nano, child.CreatedAt); perr == nil && !cutoff.IsZero() {
			detail, derr := input.GitHubGateway.ViewPullRequestForReviewer(ctx, githubinfra.ViewPullRequestInput{Repo: repo, PRNumber: wrapper.PRNumber})
			if derr != nil {
				if input.Logger != nil {
					input.Logger.Warn("flow lane could not check external reviews after reviewer approval", map[string]any{"projectId": loop.ProjectID, "loopId": loop.ID, "error": derr.Error()})
				}
			} else if author, found := externalChangesRequestedAfter(detail.Reviews, cutoff); found {
				if input.Logger != nil {
					input.Logger.Info("flow lane external review override", map[string]any{"projectId": loop.ProjectID, "loopId": loop.ID, "step": step.ID, "author": author})
				}
				outcome = flow.OutcomeChangesRequested
			}
		}
	}
	state = flow.FinishStep(document, state, step, outcome)
	wrapper.State = state
	return persistFlowState(ctx, input, loop, wrapper, nowISO)
}

func deriveFlowStepOutcome(child storage.LoopRecord, step flow.Step, wrapper *flowWrapper) string {
	switch step.ExecutionRole() {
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
		prNumber := int64(0)
		if child.PRNumber != nil {
			prNumber = *child.PRNumber
		}
		if prNumber == 0 {
			meta := map[string]any{}
			if child.MetadataJSON != nil {
				_ = json.Unmarshal([]byte(*child.MetadataJSON), &meta)
			}
			if n, ok := meta["prNumber"].(float64); ok {
				prNumber = int64(n)
			}
		}
		if prNumber <= 0 && wrapper.PRNumber > 0 {
			// A PR was already recorded for this flow (e.g. the step is
			// being re-watched after a crash between child completion
			// and state persist); that counts as reproduced.
			return flow.OutcomeCompleted
		}
		if prNumber <= 0 {
			// The implement step reproduces first; completing without a
			// PR means the bug did not reproduce and the step stopped
			// with a report on the ticket instead of changing code.
			return flow.OutcomeNotReproduced
		}
		wrapper.PRNumber = prNumber
		return flow.OutcomeCompleted
	case "planner":
		// Only a spec step records a spec path for the worker. Ticket
		// artifact steps (triage, architect) publish on the ticket and
		// must not point the worker at a spec file that was never pushed.
		if step.ID == "spec" {
			meta := map[string]any{}
			if child.MetadataJSON != nil {
				_ = json.Unmarshal([]byte(*child.MetadataJSON), &meta)
			}
			if specPath, _ := meta["specPath"].(string); specPath != "" {
				wrapper.SpecPath = specPath
			}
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

// flowIssueLister is the GitHub surface flow discovery needs: list open
// issues by label, and remove the trigger label once a flow loop exists so
// the same label does not start a second flow after the first settles.
type flowIssueLister interface {
	ListOpenIssues(ctx context.Context, input githubinfra.ListOpenIssuesInput) ([]githubinfra.IssueSummary, error)
	RemoveIssueLabels(ctx context.Context, input githubinfra.IssueLabelsInput) error
}

// flowDocumentPath resolves the pr-autofix flow document for label-driven
// discovery. LOOPER_PR_AUTOFIX_FLOW_PATH wins; otherwise the conventional
// flows/pr-autofix.yaml under the daemon working directory (falling back to
// the process cwd and the executable's parent directory).
func flowDocumentPath(cfg *config.Config) string {
	return flowDocumentPathFor(cfg, "LOOPER_PR_AUTOFIX_FLOW_PATH", "pr-autofix.yaml")
}

func myFlowDocumentPath(cfg *config.Config) string {
	return flowDocumentPathFor(cfg, "LOOPER_MY_REVIEW_FLOW_PATH", "my-pr-review.yaml")
}

func trustedFlowDocumentPath(cfg *config.Config) string {
	return flowDocumentPathFor(cfg, "LOOPER_TRUSTED_REVIEW_FLOW_PATH", "trusted-review.yaml")
}

func flowDocumentPathFor(cfg *config.Config, envName, filename string) string {
	if path := strings.TrimSpace(os.Getenv(envName)); path != "" {
		return path
	}
	candidates := []string{}
	if cfg != nil && strings.TrimSpace(cfg.Daemon.WorkingDirectory) != "" {
		candidates = append(candidates, filepath.Join(cfg.Daemon.WorkingDirectory, "flows", filename))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "flows", filename))
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "..", "flows", filename))
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "flows", filename))
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

func loadFlowDocument(path string) (flow.Flow, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return flow.Flow{}, "", err
	}
	dir := filepath.Dir(path)
	document, err := flow.Parse(data, dir, func(promptPath string) error {
		resolved := promptPath
		if !filepath.IsAbs(promptPath) {
			resolved = filepath.Join(dir, promptPath)
		}
		if _, statErr := os.Stat(resolved); statErr != nil {
			return fmt.Errorf("step prompt %q not found", resolved)
		}
		return nil
	})
	if err != nil {
		return flow.Flow{}, "", err
	}
	return document, dir, nil
}

// discoverReadyFlowLoops starts flow loops for open issues carrying the
// flow document's trigger label (looper:ready in flows/pr-autofix.yaml).
// No assignee is required: listing is by label only, and flow children are
// created manual:true by the lane. A valid severity label is stored on the
// loop; unknown or conflicting severity skips the issue with a warning. A
// missing label still starts the flow: triage assigns severity during the
// run without overriding a user-set label, and the lane reads it back
// after the triage step.
func discoverReadyFlowLoops(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo string) error {
	if input.GitHubGateway == nil {
		return nil
	}
	path := flowDocumentPath(input.Config)
	if path == "" {
		return nil
	}
	document, dir, err := loadFlowDocument(path)
	if err != nil {
		if os.IsNotExist(err) {
			if input.Logger != nil {
				input.Logger.Debug("flow discovery skipped: flow document not found", map[string]any{"projectId": project.ID, "path": path})
			}
			return nil
		}
		if input.Logger != nil {
			input.Logger.Warn("flow discovery skipped: invalid flow document", map[string]any{"projectId": project.ID, "path": path, "error": err.Error()})
		}
		return nil
	}
	created, err := discoverReadyFlowsForDocument(ctx, input, project, repo, document, dir, input.GitHubGateway)
	if err != nil {
		return err
	}
	if len(created) > 0 && input.RequestSchedulerWake != nil {
		input.RequestSchedulerWake()
	}
	return nil
}

func discoverReadyFlowsForDocument(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo string, document flow.Flow, dir string, lister flowIssueLister) ([]storage.LoopRecord, error) {
	trigger := strings.TrimSpace(document.Trigger.Label)
	if trigger == "" || trigger == "manual" {
		return nil, nil
	}
	issues, err := lister.ListOpenIssues(ctx, githubinfra.ListOpenIssuesInput{Repo: repo, CWD: project.RepoPath, Label: trigger, Limit: 50})
	if err != nil {
		return nil, err
	}
	loops, err := input.Repos.Loops.ListFiltered(ctx, storage.ListLoopsOptions{ProjectID: project.ID})
	if err != nil {
		return nil, err
	}
	existingByTarget := map[string][]storage.LoopRecord{}
	for _, loop := range loops {
		if loop.Type == string(domain.LoopTypeFlow) {
			target := derefString(loop.TargetID)
			existingByTarget[target] = append(existingByTarget[target], loop)
		}
	}
	nowISO := flowNowISO(input)
	var created []storage.LoopRecord
	for _, issue := range issues {
		if issue.Number <= 0 {
			continue
		}
		if domain.IsAutoLaneHeld(domain.LoopTypePlanner, issue.Labels) {
			continue
		}
		targetID := fmt.Sprintf("issue:%s:%d", repo, issue.Number)
		if flowLoopExistsForTarget(existingByTarget[targetID], issue.UpdatedAt) {
			continue
		}
		severity, sevErr := workflow.ResolveSeverity(workflow.Event{Kind: "ticket", Labels: workflow.LabelList(issue.Labels)})
		if sevErr != nil {
			if input.Logger != nil {
				input.Logger.Warn("flow discovery skipped issue with invalid severity", map[string]any{"projectId": project.ID, "repo": repo, "issueNumber": issue.Number, "error": sevErr.Error()})
			}
			continue
		}
		// Missing severity still starts the flow (severity == ""): triage
		// assigns one during the run and the lane reads it back after the
		// triage step. Only invalid/conflicting labels skip, above.
		record, createErr := createDiscoveredFlowLoop(ctx, input, project, repo, targetID, issue.Number, document, dir, severity, issue.Title, nowISO)
		if createErr != nil {
			return created, createErr
		}
		created = append(created, record)
		existingByTarget[targetID] = append(existingByTarget[targetID], record)
		if rmErr := lister.RemoveIssueLabels(ctx, githubinfra.IssueLabelsInput{Repo: repo, IssueNumber: issue.Number, Labels: []string{trigger}, CWD: project.RepoPath}); rmErr != nil {
			if input.Logger != nil {
				input.Logger.Warn("flow discovery created loop but could not remove trigger label", map[string]any{"projectId": project.ID, "repo": repo, "issueNumber": issue.Number, "error": rmErr.Error()})
			}
		}
	}
	return created, nil
}

// externalChangesRequestedAfter reports whether any non-looper review
// requested changes strictly after cutoff, returning that reviewer login.
// Looper bot reviews (ocsi-*) never count: our own reviewer's verdict is
// already the derived outcome being checked.
func externalChangesRequestedAfter(reviews []map[string]any, cutoff time.Time) (string, bool) {
	for _, review := range reviews {
		if !strings.EqualFold(flowReviewString(review["state"]), "CHANGES_REQUESTED") {
			continue
		}
		author := flowReviewAuthorLogin(review["author"])
		if author == "" || strings.HasPrefix(strings.ToLower(author), "ocsi-") {
			continue
		}
		atText := flowReviewString(review["submittedAt"])
		if atText == "" {
			atText = flowReviewString(review["updatedAt"])
		}
		at, err := time.Parse(time.RFC3339Nano, atText)
		if err != nil {
			continue
		}
		if at.After(cutoff) {
			return author, true
		}
	}
	return "", false
}

func flowReviewString(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func flowReviewAuthorLogin(value any) string {
	switch author := value.(type) {
	case string:
		return strings.TrimSpace(author)
	case map[string]any:
		return flowReviewString(author["login"])
	default:
		return ""
	}
}

type flowIssueViewer interface {
	ViewIssue(ctx context.Context, input githubinfra.ViewIssueInput) (githubinfra.IssueDetail, error)
}

// triageOutcomeAfterStep reads the ticket labels back after triage
// completes. spec:incomplete stops the flow. When the flow started
// without a severity, the label triage added is resolved so later
// severity gates see it; a severity already stored is never overridden.
func triageOutcomeAfterStep(ctx context.Context, viewer flowIssueViewer, repo string, issueNumber int64, currentSeverity string) (string, string, error) {
	detail, err := viewer.ViewIssue(ctx, githubinfra.ViewIssueInput{Repo: repo, IssueNumber: issueNumber})
	if err != nil {
		return "", "", err
	}
	for _, label := range detail.Labels {
		if label == "spec:incomplete" {
			return flow.OutcomeStopped, currentSeverity, nil
		}
	}
	severity := currentSeverity
	if severity == "" {
		resolved, rerr := workflow.ResolveSeverity(workflow.Event{Kind: "ticket", Labels: workflow.LabelList(detail.Labels)})
		if rerr != nil {
			return "", "", rerr
		}
		severity = resolved
	}
	return flow.OutcomeCompleted, severity, nil
}

// flowLoopExistsForTarget reports whether a flow loop already covers the
// target. Active loops always dedupe. Settled loops dedupe while the
// issue's last update predates the loop's last state update, so a label
// left in place — or re-added mid-run — cannot restart a finished flow
// every tick; re-adding the label after the flow settles updates the issue
// past that point and allows a fresh run.
func flowLoopExistsForTarget(existing []storage.LoopRecord, issueUpdatedAt string) bool {
	for _, loop := range existing {
		if flowLoopActive(loop.Status) {
			return true
		}
		settledAt := strings.TrimSpace(loop.UpdatedAt)
		if settledAt == "" {
			settledAt = strings.TrimSpace(loop.CreatedAt)
		}
		if strings.TrimSpace(issueUpdatedAt) == "" || settledAt == "" {
			return true
		}
		if issueUpdatedAt < settledAt {
			return true
		}
	}
	return false
}

func createDiscoveredFlowLoop(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo, targetID string, issueNumber int64, document flow.Flow, dir, severity, issueTitle, nowISO string) (storage.LoopRecord, error) {
	seq, err := input.Repos.Loops.AllocateSeq(ctx)
	if err != nil {
		return storage.LoopRecord{}, err
	}
	metadata, err := json.Marshal(map[string]any{"manual": false, "flow": document.Name, "trigger": document.Trigger.Label, "issueNumber": issueNumber, "severity": severity, "triggeredBy": "label"})
	if err != nil {
		return storage.LoopRecord{}, err
	}
	configBytes, err := json.Marshal(flowWrapper{Flow: document, State: flow.InitialState(document.Name), Dir: dir, Severity: severity, IssueTitle: issueTitle})
	if err != nil {
		return storage.LoopRecord{}, err
	}
	metadataJSON := string(metadata)
	configJSON := string(configBytes)
	repoValue := repo
	record := storage.LoopRecord{
		ID:           eventlog.NewEventID("loop"),
		Seq:          seq,
		ProjectID:    project.ID,
		Type:         string(domain.LoopTypeFlow),
		TargetType:   string(domain.LoopTargetTypeIssue),
		TargetID:     &targetID,
		Repo:         &repoValue,
		Status:       string(domain.LoopStatusRunning),
		ConfigJSON:   &configJSON,
		MetadataJSON: &metadataJSON,
		NextRunAt:    &nowISO,
		CreatedAt:    nowISO,
		UpdatedAt:    nowISO,
	}
	if err := input.Repos.Loops.Upsert(ctx, record); err != nil {
		return storage.LoopRecord{}, err
	}
	return record, nil
}

type flowPRLister interface {
	ListOpenPullRequests(ctx context.Context, input githubinfra.ListOpenPullRequestsInput) ([]githubinfra.PullRequestSummary, error)
}

// discoverTrustedPRFlows starts review-only flows for open PRs authored by
// trusted contributors named in flows/trusted-review.yaml
// (trigger.prAuthor, optionally scoped by trigger.repo). Authorship is the
// trigger: no label or assignee is required. Settled flows dedupe on PR
// head SHA so the same head is not re-reviewed every tick; a new head
// starts a fresh flow.
func discoverTrustedPRFlows(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo string) error {
	if input.GitHubGateway == nil {
		return nil
	}
	// Author groups split by document: WM gets review-only
	// (trusted-review.yaml), abogartz gets reviewer+fixer (my-pr-review.yaml).
	// An author listed in an earlier document wins for that tick because the
	// created loop dedupes later documents by target+head.
	paths := []string{trustedFlowDocumentPath(input.Config), myFlowDocumentPath(input.Config)}
	for _, path := range paths {
		if err := discoverTrustedPRFlowsFromPath(ctx, input, project, repo, path); err != nil {
			return err
		}
	}
	return nil
}

func discoverTrustedPRFlowsFromPath(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo, path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	document, dir, err := loadFlowDocument(path)
	if err != nil {
		if os.IsNotExist(err) {
			if input.Logger != nil {
				input.Logger.Debug("trusted PR discovery skipped: flow document not found", map[string]any{"projectId": project.ID, "path": path})
			}
			return nil
		}
		if input.Logger != nil {
			input.Logger.Warn("trusted PR discovery skipped: invalid flow document", map[string]any{"projectId": project.ID, "path": path, "error": err.Error()})
		}
		return nil
	}
	created, err := discoverTrustedPRFlowsForDocument(ctx, input, project, repo, document, dir, input.GitHubGateway)
	if err != nil {
		return err
	}
	if len(created) > 0 && input.RequestSchedulerWake != nil {
		input.RequestSchedulerWake()
	}
	return nil
}

func discoverTrustedPRFlowsForDocument(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo string, document flow.Flow, dir string, lister flowPRLister) ([]storage.LoopRecord, error) {
	trusted := map[string]struct{}{}
	for _, author := range document.Trigger.PRAuthor {
		if trimmed := strings.ToLower(strings.TrimSpace(author)); trimmed != "" {
			trusted[trimmed] = struct{}{}
		}
	}
	if len(trusted) == 0 {
		return nil, nil
	}
	if scope := strings.TrimSpace(document.Trigger.Repo); scope != "" && !strings.EqualFold(scope, repo) {
		return nil, nil
	}
	prs, err := lister.ListOpenPullRequests(ctx, githubinfra.ListOpenPullRequestsInput{Repo: repo, CWD: project.RepoPath, Limit: 50})
	if err != nil {
		return nil, err
	}
	loops, err := input.Repos.Loops.ListFiltered(ctx, storage.ListLoopsOptions{ProjectID: project.ID})
	if err != nil {
		return nil, err
	}
	existingByTarget := map[string][]storage.LoopRecord{}
	for _, loop := range loops {
		// Cross-lane dedupe: the trusted flow must not double-review a PR
		// another lane already owns (e.g. a label-driven reviewer loop).
		// Flow loops keep their head-SHA re-review semantics below.
		target := derefString(loop.TargetID)
		if target == "" && loop.PRNumber != nil && *loop.PRNumber > 0 {
			target = fmt.Sprintf("pr:%s:%d", derefString(loop.Repo), *loop.PRNumber)
		}
		existingByTarget[target] = append(existingByTarget[target], loop)
	}
	nowISO := flowNowISO(input)
	var issueViewer flowIssueViewer
	if input.GitHubGateway != nil {
		issueViewer = input.GitHubGateway
	}
	var created []storage.LoopRecord
	for _, pr := range prs {
		if pr.Number <= 0 || pr.IsDraft {
			continue
		}
		if pr.State != "" && !strings.EqualFold(pr.State, "OPEN") {
			continue
		}
		if _, ok := trusted[strings.ToLower(strings.TrimSpace(pr.Author))]; !ok {
			continue
		}
		// Merge-bound PRs are gated by the merge queue's CI+approval path;
		// re-reviewing them after every update-branch push wastes the lane.
		if hasMergeQueueLabel(input.Config, pr.Labels) {
			continue
		}
		targetID := fmt.Sprintf("pr:%s:%d", repo, pr.Number)
		head := strings.TrimSpace(pr.HeadSHA)
		if trustedPRFlowExists(existingByTarget[targetID], head) {
			continue
		}
		severity := trustedPRSeverity(ctx, issueViewer, project.RepoPath, repo, pr)
		record, createErr := createTrustedPRFlowLoop(ctx, input, project, repo, targetID, pr, document, dir, severity, nowISO)
		if createErr != nil {
			return created, createErr
		}
		created = append(created, record)
		existingByTarget[targetID] = append(existingByTarget[targetID], record)
	}
	return created, nil
}

// hasMergeQueueLabel reports whether a PR carries the coordinator's merge
// queue label — the trusted flow skips those (the queue gates them on CI
// plus its own approval, and update-branch pushes must not trigger
// re-reviews).
func hasMergeQueueLabel(cfg *config.Config, labels []string) bool {
	if cfg == nil {
		return false
	}
	mergeLabel := strings.TrimSpace(cfg.Roles.Coordinator.MergeQueue.Label)
	if mergeLabel == "" {
		return false
	}
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), mergeLabel) {
			return true
		}
	}
	return false
}

var prIssueURLRepoRE = regexp.MustCompile(`github\.com/([^/\s]+/[^/\s]+)/issues/(\d+)`)
var prClosingKeywordRE = regexp.MustCompile(`(?im)^\s*(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s+#(\d+)`)

// linkedIssueNumberFromPRBody extracts the issue a PR closes: the Issue URL
// trailer when it points at this repo, else the first closing keyword
// (same-repo by GitHub semantics). 0 when the body links nothing.
func linkedIssueNumberFromPRBody(body, repo string) int64 {
	if m := prIssueURLRepoRE.FindStringSubmatch(body); m != nil && strings.EqualFold(m[1], repo) {
		if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			return n
		}
	}
	if m := prClosingKeywordRE.FindStringSubmatch(body); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// trustedPRSeverity resolves the effort severity for a PR-triggered flow at
// creation: the PR's own severity label wins; else the label of the issue
// the PR closes; else empty so the flow's modelBySeverity default applies.
// A bad or conflicting label never skips or upgrades review by itself —
// resolution just falls through. The result freezes on the wrapper, so a
// later label edit changes depth only on the next head's fresh flow.
func trustedPRSeverity(ctx context.Context, viewer flowIssueViewer, cwd, repo string, pr githubinfra.PullRequestSummary) string {
	if len(pr.Labels) > 0 {
		if sev, err := workflow.ResolveSeverity(workflow.Event{Kind: "ticket", Labels: workflow.LabelList(pr.Labels)}); err == nil && sev != "" {
			return sev
		}
	}
	if viewer == nil {
		return ""
	}
	if number := linkedIssueNumberFromPRBody(pr.Body, repo); number > 0 {
		if detail, err := viewer.ViewIssue(ctx, githubinfra.ViewIssueInput{Repo: repo, IssueNumber: number, CWD: cwd}); err == nil {
			if sev, err := workflow.ResolveSeverity(workflow.Event{Kind: "ticket", Labels: workflow.LabelList(detail.Labels)}); err == nil {
				return sev
			}
		}
	}
	return ""
}

func trustedPRFlowExists(existing []storage.LoopRecord, headSHA string) bool {
	for _, loop := range existing {
		if loop.Type != string(domain.LoopTypeFlow) {
			if published, ok := flowStepPublishedHead(loop); ok {
				// The flow's own step child, not another lane. It blocks
				// only while its published review covers the current head;
				// a child that published an older head must not block
				// re-review after a new author push (the flow loop's own
				// settled head may predate the last publish, so the
				// child's published head is the authority here).
				if published == "" && headSHA == "" {
					return true
				}
				if published != "" && strings.EqualFold(published, headSHA) {
					return true
				}
				continue
			}
			// Another lane (e.g. label-driven reviewer discovery) already
			// owns this PR at any status; the trusted flow never
			// double-reviews it. Retry/cancel stays a human action.
			return true
		}
		if flowLoopActive(loop.Status) {
			return true
		}
		settledHead := ""
		if loop.ConfigJSON != nil {
			var wrapper flowWrapper
			if json.Unmarshal([]byte(*loop.ConfigJSON), &wrapper) == nil {
				settledHead = strings.TrimSpace(wrapper.HeadSHA)
			}
		}
		if settledHead == "" && loop.MetadataJSON != nil {
			var meta map[string]any
			if json.Unmarshal([]byte(*loop.MetadataJSON), &meta) == nil {
				settledHead, _ = meta["headSha"].(string)
				settledHead = strings.TrimSpace(settledHead)
			}
		}
		if settledHead != "" && headSHA != "" && strings.EqualFold(settledHead, headSHA) {
			return true
		}
		if settledHead == "" && headSHA == "" {
			return true
		}
	}
	return false
}

// flowStepPublishedHead reports the head SHA a loop last published its
// review at, and whether the loop is a flow step child at all. Step children
// carry the step ID in their metadata; label-driven reviewer loops do not, so
// they remain cross-lane ownership for trustedPRFlowExists.
func flowStepPublishedHead(loop storage.LoopRecord) (string, bool) {
	if loop.MetadataJSON == nil {
		return "", false
	}
	var meta map[string]any
	if json.Unmarshal([]byte(*loop.MetadataJSON), &meta) != nil {
		return "", false
	}
	step, _ := meta["flowStep"].(string)
	if strings.TrimSpace(step) == "" {
		return "", false
	}
	head, _ := meta["lastPublishedHeadSha"].(string)
	return strings.TrimSpace(head), true
}

func createTrustedPRFlowLoop(ctx context.Context, input defaultSchedulerTickInput, project storage.ProjectRecord, repo, targetID string, pr githubinfra.PullRequestSummary, document flow.Flow, dir, severity, nowISO string) (storage.LoopRecord, error) {
	seq, err := input.Repos.Loops.AllocateSeq(ctx)
	if err != nil {
		return storage.LoopRecord{}, err
	}
	metadata, err := json.Marshal(map[string]any{"flow": document.Name, "trigger": "prAuthor", "author": pr.Author, "prNumber": pr.Number, "headSha": pr.HeadSHA, "severity": severity, "manual": false, "triggeredBy": "pr-discovery"})
	if err != nil {
		return storage.LoopRecord{}, err
	}
	configBytes, err := json.Marshal(flowWrapper{Flow: document, State: flow.InitialState(document.Name), Dir: dir, PRNumber: pr.Number, IssueTitle: pr.Title, HeadSHA: pr.HeadSHA, Severity: severity})
	if err != nil {
		return storage.LoopRecord{}, err
	}
	metadataJSON := string(metadata)
	configJSON := string(configBytes)
	repoValue := repo
	prNumber := pr.Number
	record := storage.LoopRecord{
		ID:           eventlog.NewEventID("loop"),
		Seq:          seq,
		ProjectID:    project.ID,
		Type:         string(domain.LoopTypeFlow),
		TargetType:   "pull_request",
		TargetID:     &targetID,
		Repo:         &repoValue,
		PRNumber:     &prNumber,
		Status:       string(domain.LoopStatusRunning),
		ConfigJSON:   &configJSON,
		MetadataJSON: &metadataJSON,
		NextRunAt:    &nowISO,
		CreatedAt:    nowISO,
		UpdatedAt:    nowISO,
	}
	if err := input.Repos.Loops.Upsert(ctx, record); err != nil {
		return storage.LoopRecord{}, err
	}
	return record, nil
}
