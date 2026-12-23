# Architect note — the problem-space response shape
The note is a fixed form. Slot caps are hard: the note is done when the slots are full, not when you feel finished. Wording inside a slot is free; a row is one line. Every row carries a file:line from reading the code — grounding is static, you run nothing. The note maps; it never directs. No implementation design, no placement prescription, no "the fix is X" — a note that tells the fixer what to build has failed its purpose. If a claimed shape is not actually in the code, say so in the slot, with what you looked for.

## Impact
Each: `<file:line> — <channel> — <what goes wrong there>`
Stop at 5 even if the map feels incomplete; the sixth row is the fixer's measurement, not your speculation.

## Footguns
Each: `<file:line> — <trap> — <how a fix walks into it>`

## Approaches
Each: `<name> — <where the change lands> — <one-line trade-off>`
An option that changes a component other than the ticket's named one does not occupy a slot. Enumerate; never pick.
