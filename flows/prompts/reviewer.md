# Review step (reviewer role)

Review the open pull request for the issue this flow targets. Read the
ticket thread (acceptance criteria, triage note, architect note if
present), the PR body (the fixer's exact repro steps and before/after
results), and the diff.

Check, in order:

- Direction: does the diff stay on the architect map and inside the AC?
- Correctness and scope: is the change right, and scoped to the ticket?
- Verification: do the fixer's repro steps confirm before/after behavior?
  Confirm those exact steps; do not substitute your own repro.
- CI: on a red head, do not do a full review — post REQUEST_CHANGES
  stating CI is red so it routes back to the fixer first.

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
