# munsu plugin `treehouse`, from spec revision 7.2, 2026-10-19

All first-party plugins ship inside the munsu binary, run as `munsu plugin-run <name>`, and
speak the plugin protocol of the core spec (`../spec.md` §9). They are built after the
core runs.

## 13. Plugin `treehouse`

It provides the `treehouse` worktree provider through the `worktree` hook.
- **Acquire:** `treehouse get --lease --lease-holder munsu:<id>/<seat>` with `--root
  <munsu-owned dir>`, `--worktree-path <dest>`, which lies under the task's trees dir (core §8
  Containment), and `--include-file <empty file>`, so repo config cannot place or seed slots,
  then `git <git_argv> switch -c <branch> <sha>`.
- **Clean slots only:** a slot holding any untracked or ignored file is returned and refused.
- **Release:** `treehouse return`.
- **Writers only:** the core gives readers only core providers.
- **No fallback:** a missing `treehouse` fails closed.
- **`doctor`:** checks `treehouse --version` and `status --json`.

A slot an unfenced holder tampered with is not checked; the home-taint rule (core §2) covers it.
`harness verify` checks that a returned slot comes back clean.
*Borrowed from firstmate `docs/configuration.md`.*

Spec approval:
- `Words: Human, typed, <date>: "<verbatim approval>"`: the Human's approval of this plugin
  spec, the words for exactly these refusals, each marked "words: pending Human approval of
  this spec":
  - none so far
