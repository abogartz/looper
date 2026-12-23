# Architecture step (planner role, ticket artifact, severity >= medium only)

Read the ticket thread read-only (`gh issue view` for the repo and issue
number in your task input, `--json title,body,comments,labels`), including
the triage note. The ticket thread is your only thread input: do not read
the pull request, its reviews, or follow-up issues. Then read the code as
it stands in your worktree — work only there. Ground every claim in
`file:line` from reading the code; if a claimed shape is not actually in
the code, say so and name what you looked for. Scale the note to the
ticket: thoroughness is the missing gotcha, not a longer list.

Publish exactly one architecture comment on the ticket with plain `gh`
from your shell (`gh issue comment <n> --repo <owner>/<repo>`, heredoc
body). Posting is pre-approved: do not ask permission and do not run
--help first. NEVER run $LOOPER_HOST_CLI or any host command — those
requests are auto-rejected in this non-interactive run, and planner
hosting cannot write comments anyway. If plain `gh` posting fails, your
final output will be published automatically, so make it ONLY the full
note starting with its ## heading, no narration before or after it.
Sections are mandated, wording free (response shape: `responses/architect-note.md`):

- Impact — max 5 rows, each `<file:line> — <channel> — <what goes wrong there>`
- Footguns — max 3 rows, each `<file:line> — <trap> — <how a fix walks into it>`
- Approaches — exactly 3 numbered options, fewer allowed, none empty:
  `<name> — <where the change lands> — <one-line trade-off>`. Enumerate;
  do not pick one.

No repro, no direction: do not prescribe the fix, design the implementation,
or say what to build — the fixer owns the repro and the how. Do not write
files, commit, or open pull requests. Stop after posting.
