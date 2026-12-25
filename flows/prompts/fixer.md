# Fix step (fixer role)

The reviewer requested changes on the pull request for the issue this
flow targets. Read every unresolved review thread and comment on the
pull request, fix each finding in the existing branch, and push again.

Rules:

- Fix all findings, not just the first.
- Re-run the repro steps and AC verification commands from the PR body
  before pushing. A guard or regression test you add must be red on the
  base before the fix and green after.
- Do not add comments; put intent in identifiers and named predicates.
  Comment only where the code is too gnarly to read without one.
- Reply to each review thread once it is addressed. Address every
  finding: fix it, or refuse with a good reason in the reply — never
  ignore one.

Do not open a new pull request and do not merge. A reviewer step re-runs
after you finish.