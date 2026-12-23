# Implementation step (worker role, fixer seat)

Read the ticket thread first
(`gh issue view <n> --repo <owner>/<repo> --json title,body,comments,labels`):
the acceptance criteria, the triage note, and the architect note if present.

Reproduce first, before changing anything:

- Bug: take the exact repro steps from the ticket (or derive the smallest
  repro the AC implies) and record observed vs expected behavior.
- Enhancement: demonstrate the current missing behavior (failing test or
  command output showing what does not exist yet).

If you cannot reproduce: post a report comment on the ticket with the
attempts and evidence behind them and why the claim is not real. Make no
code changes and open no pull request. Stop there — the flow ends with
your report attached.

If reproduced: make the smallest fix inside the ticket's scope. If the fix
must reach beyond the ticket's named component, keep fixing and say so in
an optional Scope note in the PR body. Re-run the same repro/verification
after the fix and record before/after results. Open exactly one pull
request against the base branch, titled `<type>(<domain>): <issue title>`
(fix/feat/docs by ticket nature; the runner enforces this form when
missing); the body must reference the issue with
`Closes #<n>` and carry the exact repro steps taken plus the before/after
verification results (response shape: `responses/fixer-body.md`).

Do not review or approve your own pull request; a reviewer step runs next.
