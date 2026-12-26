# munsu protocol

- `: munsu message waiting` -> `munsu inbox`, read named files.
- Writers: commit, no push, `git merge --no-ff --no-edit`, no rebase/rewrite of handed-in commits, then run `munsu done -m summary` in your shell. Direct: hand-in commits only; others edit assigned files, no git writes.
- Readers: before you end your turn, run `munsu done PASS|FAIL|BLOCKED -m reasons` in your shell (BLOCKED=env).
- `munsu status -m "..." [--percent N]` (<=200B); optional `## Next`/`## Remember` (never write yourself).
- `can_start`: `munsu ls` after restart. Ask up: `munsu send lead TEXT` or `munsu send <role>-1 TEXT` (no ask-user tool).

# Task

