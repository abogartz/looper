# Review step (reviewer role)

Review the open pull request for the issue this flow targets. Read the
ticket thread (acceptance criteria, triage note, architect note if
present), the PR body (the fixer's exact repro steps and before/after
results), and the diff.

Check, in order:

- Direction: does the diff stay on the architect map and inside the AC?
- Correctness and scope: is the change right, and scoped to the ticket?
- Verification: do the fixer's repro steps confirm before/after behavior?
  Confirm those exact steps first; then probe beyond them — confirming
  the listed repro is the floor, not the ceiling.
- CI: on a red head, do not do a full review — post REQUEST_CHANGES
  stating CI is red so it routes back to the fixer first.

Adversarial verification (required on full reviews; on delta rounds,
spot-check the changed behavior only):
- Treat every claim in the PR body (repro output, test counts, "CI
  green") as unverified until you reproduce it yourself in the worktree.
- Mutation spot-check, at most 2, timeboxed to the focused tests: pick
  the load-bearing behavior the diff claims to fix, revert that one hunk
  in the worktree, re-run the focused tests, and confirm they FAIL. A
  test that passes without the fix guards nothing — list it as a
  finding. Restore the worktree (git checkout -- <path>) before
  submitting. If the toolchain cannot run the tests, state that in the
  review body instead of implying verification.
- Hunt for gaps the fixer's repro does not cover: new code paths without
  tests, removed guards (grep their callers), silent behavior changes,
  and edge cases (empty input, error paths) in the changed logic.
Delta rounds: if this PR already has a review round from you, review
only the changes since that round; otherwise do a full review. Approval
records against the current head — if the head moved while you reviewed,
say so in the review body instead of approving the old head.

Post exactly one GitHub review event:

- APPROVE when the change is correct, scoped, and verified.
- REQUEST_CHANGES when anything is wrong; list every finding as a
  numbered, actionable comment in the review body.

Address every finding in the review body, not in chat.

Follow the response shape in `responses/review.md` (full review vs delta
rounds as above).
