# Review response — the reviewer's shape (full and delta)

Sections are mandated, wording is free. The argument itself stays prose; only what the next reader consumes mechanically is pinned here.

## Findings
One line each: `path:line: <severity>: <problem>. <fix>.` Blockers and nits, clearly separated. A finding you measured as standing after the author defended it is closed, not re-argued — say which.

## Measurements
What you measured to back the verdict: the repros you confirmed, the suites you re-ran, the claims you checked. Confirm before and after with the author's exact repro steps; reproduce nothing new beyond the recorded repros.

## Notes
Informational observations that require no action, if any — kept separate from findings so a note never reads as a blocker.

## Verdict
Include a human-readable verdict line in this section, such as `approve — no blockers.` or `changes — the findings above remain requested.` The posted body's LAST line must also be `VERDICT: <approve | changes | comment>` — machine-parsed, matching `--review=`. The harness strips only that final control line; it does not remove the human-readable verdict. Do not post a partial or truncated review. You fill both; no one pre-judges your verdict.
