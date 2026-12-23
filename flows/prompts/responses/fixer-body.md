# Fixer pull-request body — the response shape

Sections are mandated, wording is free. Write the body to exactly the path the terminator's `--body-file` names; the terminator reads that path and nothing else.

## What changed and why
One paragraph, for a reader who has read neither the ticket nor the diff.

## Exact repro steps
The steps you took — anyone can redo the work from the PR alone, including the environment the defect needed.

## Fail-before / fail-after
The proof the defect existed before your change and the proof it is gone after — the same test or command on both sides. A guard you added must be red on the dispatched base first; a guard that cannot fail on base is not a guard.

## Layer defence
Why this placement is right. If you deviated from the architect's note, defend the deviation here in prose — silently ignoring it is not allowed.

## What remains unfixed
Carried limitations and new ones, honest list — including anything a reviewer's finding touched that you deliberately did not widen into.
## Scope note (optional)
When the evidence — the repro or the fix — reaches beyond the component the ticket names, one line here: what the evidence showed, what this change covers, what it deliberately does not. This is an ack, not a stop: keep fixing inside the allowed paths and let the later seats price the breadth. A needed path outside the allowlist belongs in this line by name — a change outside the allowlist is discarded before publish, and a silently dropped file is a fact nobody gets.

## Round dispositions (review rounds only)
One entry per finding: fixed — what you did and the pin that holds it; or refused — the good reason. Every finding gets an entry. Silence is not an option.
