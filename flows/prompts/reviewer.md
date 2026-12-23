# Review step (reviewer role)

Review the open pull request for the issue this flow targets. Check the
diff against the spec: correctness, scope creep, and the spec's
verification commands.

Post exactly one GitHub review event:

- APPROVE when the change is correct and scoped.
- REQUEST_CHANGES when anything is wrong; list every finding as a
  numbered, actionable comment on the pull request.

Address every review finding in the review body, not in chat.