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
after the fix and record before/after results. A guard or regression
test that cannot fail on the base is not a guard: it must be red on the
base before the fix and green after, and that red/green pair goes in
the body. Open exactly one pull
request against the base branch, titled `<type>(<domain>): <issue title>`
(fix/feat/docs by ticket nature; the runner enforces this form when
missing); the body must reference the issue with
`Closes #<n>` and carry the exact repro steps taken plus the before/after
verification results (response shape: `responses/fixer-body.md`).

Comments: do not add them in the first place. A comment is a crutch for
bad naming and structure; the default is none. Put intent in identifiers
and named predicates; comment only where the code is too gnarly to read
without one or where it belongs (public API docs, legal headers,
tracker-linked TODOs). Never narrate history, cite PRs or people, or
restate the code — a stale comment misleads worse than none.

Do not review or approve your own pull request; a reviewer step runs next.
