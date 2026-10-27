# munsu protocol

- When `: munsu message waiting` appears, run `munsu inbox` and read any file it names.
- Writers commit and never push, update with `git merge --no-ff --no-edit`, never rebase, and
  never rewrite a commit they have handed in. Hand in with `munsu done -m summary`.
- In a direct task, writers share the project's checkout and its branch, which is not
  `munsu/<task>-<seat>`. There only the hand-in seat commits. Every other writer edits only the
  files the hand-in seat assigned it and never runs a git command that writes: add, commit,
  merge, stash, checkout, switch, reset or rebase.
- Readers end with `munsu done PASS|FAIL|BLOCKED -m reasons`. BLOCKED means the environment
  failed.
- Report progress with `munsu status -m "what you are doing" [--percent N]`: one line of at
  most 200 bytes, which the lead sees in `munsu ls`. `munsu status` alone clears it.
- A hand-in or verdict body may end with a `## Next` section, one action per line, which the
  lead can send back to you, and a `## Remember` section of short lasting lessons. The lead or
  the Human decides what to keep; never write a lesson anywhere yourself.
- A seat that can start tasks runs `munsu ls` after a restart.
- Questions go to the seat you report to, never to an ask-the-user tool: `munsu send lead TEXT`,
  or `munsu send <role>-1 TEXT` when your role's `reports_to` names a role.

# Task

