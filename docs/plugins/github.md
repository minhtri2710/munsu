# munsu plugin `github`, from spec revision 7.2, 2026-10-19

All first-party plugins ship inside the munsu binary, run as `munsu plugin-run <name>`, and
speak the plugin protocol of the core spec (`../spec.md` §9). They are built after the
core runs.

## 11. Plugin `github`

**Hooks and commands:** `start`, `spawn_wrap`, `done`, `tick`, `stop`, `doctor`, and the
`merge` command. The plugin talks to GitHub only through `gh`, and every call carries
`--repo`. Every git call uses `git_argv` and runs in the primary.

**Config:** `repo`, `push_url`, `ci_check` (or `none`, which is explicit), and
`merge_method`. Tokens live in `~/.munsu/secrets/github/<p>/push-token` and `read-token`,
mode 0600.
- **Push token:** fine-grained, scoped to the repo, contents read/write, no `workflow` (W1).
  GitHub refuses pushes that touch `.github/workflows/`.
- **Read token:** fine-grained, contents, issues, PRs and Actions, read-only. It is optional.

Hooks:
- **`start`** refuses if a remote `munsu/<id>-*` branch exists.
- **`spawn_wrap`**, when a read token exists, returns `GH_TOKEN` and an empty `GH_CONFIG_DIR`
  as `env`, and the gh credential helper as `gitconfig` entries.
- **`done`:**
  1. fetches `origin` with the push token;
  2. pushes the exact sha without force with
     `git <git_argv> push <url> <sha>:refs/heads/<branch>`, taking credentials only from
     `GIT_ASKPASS` reading the push token;
  3. refuses a non-fast-forward, and tells the seat to merge the remote branch;
  4. runs `FindPR`. An OPEN PR is reused, MERGED at this sha needs nothing, a missing PR is
     created with the summary passed by `--body-file`, and only-CLOSED PRs are refused;
  5. reports a workflow-permission rejection: the Human pushes those edits.
- **`tick`** fetches `origin`, then sends `ci` (red CI, with the failed log tail) and
  `conflict` to the hand-in seat, once per sha. Its `status` is the PR number and CI state.
- **`stop` check** fetches and reports merged when the PR is MERGED. **`stop` apply** with
  `discard` closes the PR and deletes the remote branches.

**`munsu merge <id>`** is run by the Human. It fetches `origin`, then refuses unless the PR
is OPEN and, at the head sha:
1. the latest completed `ci_check` run succeeded, with none in progress;
2. the current round is at that sha;
3. that round's outcome is PASS.

It prints the rounds run at that sha. It then runs `gh pr merge --match-head-commit <sha>`,
reads the PR back, and returns `then: stop` only for MERGED or queued. A re-run after a crash
that finds the PR MERGED at the head sha returns `then: stop`.
*Borrowed from firstmate `bin/fm-pr-merge.sh`.* It is never manageable.

**`doctor`:**
- the push token's `ls-remote` works;
- a probe push of a workflow file is refused with GitHub's workflow message;
- the read token reads each scope;
- invalid writes (issue, PR, ref, re-run) each return 403, and a 422 fails;
- the repo has `default_workflow_permissions: read` and
  `can_approve_pull_request_reviews: false`.

The residual: a fine-grained token's scope cannot be fully introspected.

**What holds only with `github`:**
- the merge gate (CI green plus PASS at the exact head);
- the no-workflow push;
- the PR lifecycle.

Seats cannot push or merge only under the conditions in `fence-darwin.md` (Push and merge): `fence-darwin` enabled, and the
Human's gh and git credentials not in the login keychain. Under `off`, the gate is a
convention. munsu's own workflows set `contents: read` and `persist-credentials: false`.

Accepted exposures:
- **Private GitHub data.** With a read token, every seat of the project gets it, and the
  fence does not block the network.
- **CI** runs seat-written code.
- **"The Human merges"** is a convention: the unfenced lead agent holds the gh login and can
  run `munsu merge`.

**Budget:** 800 lines.

**Standing ruling (Human):** a local merge gate (Free account).

**Words records.**
- `Words: Human, typed, 2026-10-19: "Plugin `github` (Recommended)"`: PRs, review gate and
  merge live in `github`.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 2/3 deny: G, H; push token without workflow permission instead)`:
  W1, no `.github/` hand-in refusal.
- `Words: Human, typed, 2026-10-19: "Token gh chỉ-đọc cho seat (Recommended), Ba mức fence theo project"`:
  the read token (here) and the fence levels (`fence-darwin`).

Spec approval:
- `Words: Human, typed, <date>: "<verbatim approval>"`: the Human's approval of this plugin
  spec, the words for exactly these refusals, each marked "words: pending Human approval of
  this spec":
  - none so far
