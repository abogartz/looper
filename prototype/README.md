# Ticket severity workflow prototype

You can use this prototype to preview the ordered steps selected for a GitHub ticket. The router reads ticket labels and applies the `architect` gate before `fixer`; it does not start an agent or edit code.

## Preview a real ticket

From `/Users/Alex/Documents/looper`, run:

```sh
~/sdk/go/bin/go run ./cmd/looper loop start --dry-run \
  --event ticket \
  --ticket abogartz/autofix-scratch#15 \
  --workflows prototype/workflows.yaml \
  --config "$HOME/.looper/config.toml" \
  --json
```

`--ticket` takes `owner/repo#number`. The CLI runs `gh issue view` for that ticket and passes its labels to the router. The `gh` CLI must be installed and authenticated. The command contacts GitHub, but it does not contact the looper daemon or start a loop.

For an offline preview, provide labels directly:

```sh
~/sdk/go/bin/go run ./cmd/looper loop start --dry-run \
  --event ticket \
  --labels bug,severity:medium \
  --workflows prototype/workflows.yaml \
  --json
```

You can use `--severity medium` instead of `--labels` when you already know the severity. If both an explicit severity and a ticket label provide severity, they must agree; conflicting values are rejected.

## Severity rules

The supported order is `low < medium < high < critical`. A ticket with `severity:low` or `severity/low` skips `architect`. `severity:medium`, `severity:high`, and `severity:critical` include it. Both `:` and `/` are accepted after the `severity` prefix, and matching is case-insensitive.

A conditional step requires a known severity. Missing severity, an unknown severity, multiple different severity labels, and conflicting explicit and label values produce an error instead of silently running the step.

The ticket workflow selects these steps in order:

- `triage`
- `architect`, only when severity is at least `medium`
- `fixer`
- `arch-check`
- `reviewer`

## Prompt sources

Executable step prompts live in `flows/prompts/` — the single source the `flows/pr-autofix.yaml` flow runs. They are looper-adapted from the seat contracts in `/Users/Alex/Documents/pr-autofix/templates/` and that repo's `WORKFLOW.md`; consult those files directly for the originals. `flows/prompts/responses/` holds byte-identical copies of upstream `templates/responses/` response shapes, cited from the step prompts. Earlier byte-for-byte copies kept with this prototype were deleted in cleanup to avoid drift between three versions of the same prompts.

The router currently returns step names only. It does not read prompt files or execute the triager, architect, fixer, architecture-check, or reviewer agents. The separate `flows/pr-autofix.yaml` flow engine is not wired to this severity router.

## Checks

Run the focused tests with:

```sh
~/sdk/go/bin/go test ./internal/workflow ./prototype ./internal/cliapp -count=1
```

Run the full Go checks with:

```sh
~/sdk/go/bin/go test ./... -count=1
~/sdk/go/bin/go vet ./...
~/sdk/go/bin/go build ./...
```
