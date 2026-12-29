# What munsu changes on your machine

This page lists every place outside your own commands where munsu writes. It covers what each moment writes, where it writes it, why, and how to undo it.
It is derived from the code. A guard test in `internal/store` fails when a `store.Home` path method names a top-level entry this page does not; a derived name, such as the rotated `watch.log.1`, is listed by hand.

munsu never changes your git config and core munsu never pushes. Its own git calls run no hooks; a repository it creates still gets git's template files, such as `hooks/*.sample`. They pass
`-c core.hooksPath=/dev/null -c core.fsmonitor=false -c credential.helper= -c maintenance.auto=false`. A seat's git reads a munsu-made
gitconfig through `GIT_CONFIG_GLOBAL`, never yours.

Nothing munsu starts, seats and chat agents included, has git repack or prune your repository on its own: git does not keep two
such runs apart, and commits made beside them can be lost. Your own commits, merges, pulls and fetches there still run git's
automatic upkeep. In a repository only munsu writes to, run `git gc` yourself while no task is live. Your own git, or a tool of
yours, that repacks while seats commit still carries that risk.

## By moment

| Moment | What is written | Where | Why | Undo |
| --- | --- | --- | --- | --- |
| `munsu init`, or the first `munsu start` in an unrecorded repository | `config.yaml` with the project, host, worktree provider, layout and enabled plugins. The home dir is made 0700 and flocked while config is written. | `~/.munsu/` | The project record every later command reads | `munsu config edit`. After every task is stopped and the service is uninstalled, `rm -rf ~/.munsu` |
| `munsu service install` | A launchd plist `munsu.watch.<hash>.plist` that is `launchctl enable`d and bootstrapped into `gui/<uid>`. On Linux it is a systemd user unit `munsu-watch-<hash>.service` that is `systemctl --user enable --now`d, which adds its `default.target.wants` link. The path is under the user database's home, never `$HOME`. | `~/Library/LaunchAgents/` or `~/.config/systemd/user/` | Keeps one watcher per home running across logins | `munsu service uninstall` unloads it and removes the file. Tasks, panes and config stay. |
| `munsu service install web` | The same for `munsu serve`: `munsu.web.<hash>.plist`, or `munsu-web-<hash>.service`. While it runs it writes `serve.beat`, and `serve.log` with its rotated `serve.log.1`, in `~/.munsu/`. | as above | Keeps the workbench up across logins | `munsu service uninstall web` |
| The watcher runs, from the service or the background watcher `munsu start` launches when none is registered | `watch.lock`, `watch.pid`, `watch.beat`, `watch.wake`, `watch.needs`, and `watch.log` with its rotated `watch.log.1`. It also delivers mail, handles requests and records rounds inside `tasks/`. | `~/.munsu/` | Liveness, the wake signal, the service log and the sidebar count | Stop the watcher (`munsu service uninstall`, or `kill` the pid that start printed), then remove the files |
| `munsu start` or `munsu spawn` | The task dir `tasks/<id>/` holds the task, layout, brief and role files and the seat dirs. Also `queue.yaml` and `queue.lock` for a start that waits, and `spawn.lock`. | `~/.munsu/` | The task's state, which the watcher and every command read | `munsu stop <id>`, then `munsu gc` |
| | The pane host's record. tmux uses the socket `tmux.sock` with a tmux server whose session is `munsu`. herdr uses `herdr.yaml` and Rex uses `rex.yaml`, the workspace or session munsu owns. | `~/.munsu/` | Seats run in panes munsu can find again after a crash | Stopping the tasks closes the seats' panes. Remove the record once no munsu seat runs. |
| | Each seat gets a private `TMPDIR` `t/<random>`. Each `cache_env` key a project sets gets `cache/<id>/<seat>/<KEY>`. | `~/.munsu/` | A seat's temp files and caches stay out of shared dirs | `munsu stop` removes them |
| | With `worktree: git-worktree`, a branch `munsu/<id>-<seat>` and a linked worktree at `trees/<id>/<seat>`, registered in the primary's `.git/worktrees/`. Also the repo lock `trees/.wt-<hash>.lock`. | The primary's refs and `.git/worktrees/`, and `~/.munsu/trees/` | Each writer works on its own branch beside the primary | `munsu stop` removes the worktree once each munsu branch is merged, and deletes them; it refuses while one is not. `--discard` deletes them anyway and names each with the `git branch` that restores it. |
| | With `worktree: clone`, a local clone at `trees/<id>/<seat>` that owns its objects. Making it writes nothing in the primary; a hand-in, review or stop later fetches its branch there. | `~/.munsu/trees/` | Full isolation from the primary's `.git` | `munsu stop` fetches what only the clone holds into the primary, then removes the clone |
| | With `worktree: direct`, the default, writers commit on the primary's current branch, which must be clean at start. | The primary's working tree and branch | The simplest setup: no second tree | The commits are yours. `munsu stop` switches the primary back to `projects.<p>.base`, or `main`, when it is clean. |
| | A restart of a seat removes stale `*.lock` files older than the last boot from that seat's git dir. | The seat tree's git dir, which for `git-worktree` is `.git/worktrees/<name>/` in the primary | A crash can leave git's own lock files behind | None needed: git remakes them |
| Seat launch, every harness | `seats/<seat>/gitconfig` holds your `user.name`, `user.email` and `alias.*`, `credential.helper` reset and `gc.auto=0`. The seat's `rw/busy` hook-state file is written by the harness hooks. | `~/.munsu/tasks/<id>/` | The seat's git and its busy, idle and done state | It goes with the task |
| Seat launch, `claude` | `cfg/claude-busy.json` is passed with `--settings`. Its hooks write `$MUNSU_BUSY`, `input` while a permission or MCP dialog waits. An isolated seat, which is a reader or a writer without `project_config`, also gets `cfg/empty-mcp.json`. | `~/.munsu/tasks/<id>/seats/<seat>/cfg/` | Hook-reported busy state, and isolation for readers | It goes with the task |
| Seat launch, `codex` | Nothing on disk. The `-c notify=...` and `--disable hooks` args write `$MUNSU_BUSY` on turn end. | | Hook-reported done state | |
| Seat launch, `pi` or `omp` | `cfg/pi-busy.ts`, or `cfg/omp-busy.ts` and the `omp-*.yml` configs. omp also keeps its session in `cfg/sessions/`. | `~/.munsu/tasks/<id>/seats/<seat>/cfg/` | Hook-reported busy state, approval, deny lists and resume | It goes with the task |
| Seat launch, the harness itself | Each harness keeps its own login, trust choices and transcripts where it always does, for example `~/.claude/`, `~/.claude.json` and `~/.codex/`. munsu does not redirect them. | The harness's own dirs | The harness's behavior, not munsu's | Use the harness's own tools |
| `munsu review` | A clone seat's branch is fetched into the primary as `refs/heads/munsu/<id>-<seat>`. Each reader gets a detached tree at `trees/<id>/<reader>`, registered in the primary for `git-worktree`. | The primary's refs, and `~/.munsu/trees/` | A round reviews one sha that the primary holds | `munsu stop` releases the readers' trees and deletes branches as above |
| Required checks (`munsu check --task <id>`, `munsu review`, and the watcher's hand-in gate) | A throwaway clone and `TMPDIR` in `t/checks-<id>-<random>/`, removed when the run ends. The record is `tasks/<id>/checks/<sha>.yaml`. | `~/.munsu/` | Checks run on the exact sha, away from every seat | The clone removes itself. The record goes with the task. |
| `munsu observe <pane> --task <id>` | `tasks/<id>/observed/<name>.yaml` names a pane of your own tmux server and the process in its foreground when observed. munsu writes nothing to the pane or the process: it reads the pane's foreground, and `munsu attach <id>/<name>` selects the pane's window and attaches to its session. | `~/.munsu/tasks/<id>/` | `munsu ls`, the dashboard and the workbench show an agent munsu did not launch beside the task's seats | `munsu observe --off <id>/<name>`; `munsu stop <id>` drops every entry before the dir moves into the record. The pane stays as it is either way. |
| `munsu adopt <pane> --task <id> --role <r>` or `--seat <s>` | A seat's `seat.yaml` names the adopted session and `adopted: {pane, at}`, then the seat is spawned or restarted as any seat is, once the pane's process has ended. With `--close` it kills that one pane of your tmux server, after reading that its foreground process is still the one it checked, and only while the pane still has its pid and no munsu tag. It reads `~/.claude/sessions/<pid>.json` and finds `~/.claude/projects/*/<sid>.jsonl` or `~/.pi/agent/sessions/--<cwd>--/*_<sid>.jsonl`, and writes nothing there. | `~/.munsu/tasks/<id>/`, your tmux server | Keep a conversation you started yourself as a munsu seat | A `--role` seat retires with `munsu stop <id> --seat <seat>`; a `--seat` seat stays the task's seat until `munsu stop <id>`. A pane `--close` closed is not reopened. The conversation stays in the harness's own store. |
| `munsu stop` | It moves `tasks/<id>/` to `tasks/.done/<id>.<UTC seconds>/` and adds index entries under `tasks/.done/.by-id/`. It removes the seat's `t/` and `cache/` dirs and its trees. It deletes merged munsu branches and refuses while one holds unmerged work; `--discard` deletes those too and names the `git branch` that restores each. A branch a seat made under another name is kept. | `~/.munsu/` and the primary's refs | It keeps a record you can read | `munsu gc` removes old records. Restore a deleted branch with the command stop named. |
| `munsu gc` | It deletes `tasks/.done/<record>` older than `--older`, through a `<record>.gc` rename. It moves an unindexed `tasks/.done` to `tasks/.done.unindexed[.<n>]`. It deletes an ended formula run's `formula-runs/<run>/`, its `formulas/<plan>.yaml` and its branch `munsu/run-<run>`, once the base branch holds its result or you deleted that branch. | `~/.munsu/`, your repository | Bounds the stopped records | Not undoable: run `--dry-run` first |
| `munsu skill --install` | `munsu/SKILL.md` in `~/.claude/skills/` when `~/.claude` exists, and in `~/.agents/skills/` when `~/.codex` or `~/.pi` exists. It replaces only a file it wrote that nobody has edited since. | `$HOME` | Teaches your coding agent to lead munsu | `rm ~/.claude/skills/munsu/SKILL.md ~/.agents/skills/munsu/SKILL.md` |
| `munsu serve` | `api-receipts.yaml` and `api.lock`, for Idempotency-Key receipts. It makes `secrets/api-token` (mode 600, in a mode 700 dir) when none exists and never replaces one. It reads `secrets/webhook-secret`, which you write. | `~/.munsu/` | The local HTTP API | Remove the files after serve exits. Delete `secrets/api-token` to get a new token at the next start. |
| A chat in the workbench | `chats/<id>/` holds the chat's record, its mail, the plans shown in it and the agent's `cfg/`, `run/` what a running agent writes for serve, and `chats.lock` the one `munsu serve` that runs the agents. An agent in a turn outlives serve: 10 minutes past its turn, 24 hours at most, and 512 MiB of `run/`. The agent itself writes what it writes in a terminal, its session among it. | `~/.munsu/`, and the harness's own dirs | The chat goes on after a restart, and the next serve takes back an agent the last one left | Close the chat, which ends its agent, then remove `chats/<id>/` once serve has exited. The harness's session stays. |
| `munsu serve --lan` | A self-signed `tls/cert.pem` and `tls/key.pem`, made on first use. `devices.yaml` and `devices.lock` hold paired devices as the SHA-256 of each token. | `~/.munsu/` | HTTPS and device sign-in on the LAN | `munsu device revoke`. Delete `tls/` to get a new certificate. |
| `munsu harness verify` | Scratch repos and tasks in `verify/`, plus `verify.lock` and the results in `verified.yaml` | `~/.munsu/` | Records the harness versions that passed a live pass | Remove the scratch dirs once no verify runs. Remove `verified.yaml` to forget the results. |
| `munsu config edit`, `munsu layout new` or `edit`, `munsu schedule add`, `munsu formula run` | `edits/` keeps a refused edit for retry. `layouts/` holds user layouts and copied prompts. `schedules/` holds a schedule and its state. `formula-runs/<run-id>/` holds a run's steps. | `~/.munsu/` | Your own config, written on request | The matching `rm` command, or delete the file |
| A delivery plugin, if you enable one, which the watcher runs once a round passes, task live or stopped | A push of the reviewed sha, or a PR, on your remote. A temporary bare repo under the system `TMPDIR`, removed after each attempt. | Your remote, and `$TMPDIR/munsu-gitdelivery.*` or `munsu-delivery.*` | Delivers only the reviewed sha | Delete the remote branch or close the PR on the remote. The temp repo removes itself. |

## Files under ~/.munsu

Every top-level entry of the home, as `store.Home` names it. You write some of them, marked "yours". munsu reads those and never writes them, except a formula you save in the workbench.

| Entry | Written by |
| --- | --- |
| `config.yaml` | init, start, config edit, plugin enable |
| `harnesses/` | yours: user harness adapters |
| `layouts/` | layout new or edit, or yours |
| `formulas/` | yours, or the workbench's workflow editor on a save you make there |
| `formula-runs/` | formula run |
| `schedules/` | schedule add, and the watcher's schedule state |
| `prompts/` | yours |
| `plugins/` | yours: third-party plugin manifests |
| `secrets/` | yours: `webhook-secret`, `notify/ntfy-token`; `api-token` is made by `munsu serve` when missing |
| `edits/` | config edit |
| `tasks/` | start, spawn, the watcher, stop and gc |
| `trees/` | start, spawn, review and stop |
| `t/` | seat launch and required checks |
| `cache/` | seat launch with `cache_env` |
| `verify/` | harness verify |
| `verified.yaml` | harness verify |
| `verify.lock` | harness verify |
| `spawn.lock` | start, spawn and restart |
| `foreign.lock` | observe and adopt |
| `queue.yaml` | start `--after`, or at capacity |
| `queue.lock` | the queue and gc |
| `tmux.sock` | the tmux host |
| `herdr.yaml` | the herdr host |
| `rex.yaml` | the Rex host |
| `watch.lock` | the watcher |
| `watch.pid` | the watcher |
| `watch.beat` | the watcher |
| `watch.log` | the service or the background watcher |
| `serve.beat` | the web service |
| `serve.log` | the web service |
| `watch.needs` | the watcher |
| `watch.wake` | any command the watcher must act on |
| `api-receipts.yaml` | serve |
| `api.lock` | serve |
| `chats/` | serve, plan in a chat, and the watcher's mail to one |
| `chats.lock` | serve |
| `conversations.yaml` | the workbench, when its conversation setting changes |
| `devices.yaml` | serve --lan and device revoke |
| `devices.lock` | serve --lan and device revoke |
| `tls/` | serve --lan |

[State on disk](state.md) describes the files inside `tasks/` and who reads them.
