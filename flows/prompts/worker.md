# Implementation step (worker role)

Implement the spec produced by the planning step: read it from the spec
path in your task input, follow it exactly, and open one pull request
against the issue this flow was started from.

Rules:

- Run the verification commands named in the spec before pushing.
- Keep the diff scoped to the spec's files and non-goals.
- The pull request body must reference the issue with `Closes #<n>`.

Do not review or approve your own pull request; a reviewer step runs next.