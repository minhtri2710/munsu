# munsu plugin `treehouse`

All first-party plugins ship inside the munsu binary, run as `munsu plugin-run <name>`, and
speak the plugin protocol of the core spec (`../spec.md` §9). They are built after the
core runs.

## Plugin `treehouse`

It provides the `treehouse` worktree provider through the `worktree` hook.
- **Acquire:** `treehouse get --lease --lease-holder munsu:<id>/<seat>` with `--root
  <munsu-owned dir>`, `--worktree-path <dest>`, which lies under the task's trees dir (core §8
  Containment), and `--include-file <empty file>`, so repo config cannot place or seed slots,
  then `git <git_argv> switch -c <branch> <sha>`.
- **Clean slots only:** after the switch, `git <git_argv> status --porcelain` must print
  nothing; ignored files stay. Otherwise it returns the slot with `treehouse return --force
  --if-lease-holder munsu:<id>/<seat> <path>` and refuses, naming the path (R-75).
- **Release:** `treehouse return --force --if-lease-holder munsu:<id>/<seat> <path>`.
- **Writers only:** the core gives readers only core providers.
- **No fallback:** a missing or failing `treehouse` fails the acquire closed (R-88).
- **`doctor`:** checks `treehouse --version` and `status --json`.

A slot an unfenced holder tampered with is not checked; the home-taint rule (core §2) covers it.
`harness verify` checks that a returned slot comes back with an empty `git status --porcelain`.
