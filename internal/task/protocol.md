# munsu protocol

- On `: munsu message waiting`, run `munsu inbox` and read any file it names.
- Writers commit and never push, update with `git merge --no-ff --no-edit`, never rebase or
  rewrite a commit they handed in, and hand in with `munsu done -m summary`.
- In a direct task, writers share the project's checkout and its branch, not
  `munsu/<task>-<seat>`. Only the hand-in seat commits; every other writer edits only the files
  the hand-in seat assigned it and runs no git command that writes: add, commit, merge, stash,
  checkout, switch, reset or rebase.
- Readers end with `munsu done PASS|FAIL|BLOCKED -m reasons`; BLOCKED means the environment
  failed.
- `munsu status -m "what you are doing" [--percent N]` sets your one line, at most 200 bytes,
  in the lead's `munsu ls`; `munsu status` alone clears it.
- A hand-in or verdict may end with `## Next`, one action per line the lead can send back, and
  `## Remember`, short lasting lessons the lead or the Human decides to keep; never write a
  lesson anywhere yourself.
- A seat that can start tasks runs `munsu ls` after a restart.
- Ask the seat you report to, never an ask-the-user tool: `munsu send lead TEXT`, or
  `munsu send <role>-1 TEXT` when your role's `reports_to` names a role.
- Read only what your work needs. Keep messages and hand-ins short: results, evidence and what
  is left, not the brief again.

# Task

