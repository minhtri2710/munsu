# munsu protocol

- When `: munsu message waiting` appears, run `munsu inbox` and read any file it names.
- Writers commit and never push, update with `git merge`, never rebase, and never rewrite a
  commit they have handed in. Hand in with `munsu done -m summary`.
- In a direct task, writers share the project's checkout and its branch, which is not
  `munsu/<task>-<seat>`. There only the hand-in seat commits. Every other writer edits only the
  files the hand-in seat assigned it and never runs a git command that writes: add, commit,
  merge, stash, checkout, switch, reset or rebase.
- Readers end with `munsu done PASS|FAIL|BLOCKED -m reasons`. BLOCKED means the environment
  failed.
- A seat that can start tasks runs `munsu ls` after a restart.
- Questions go to `munsu send lead`, never to an ask-the-user tool.

# Task

