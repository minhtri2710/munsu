# Changelog

munsu is pre-release: releases are semver tags `v0.x.y`, and any of them can change commands and
files without compatibility shims. Each release lists those changes under **Breaking**, then
other notable changes. `scripts/release.sh <tag>` builds a tag's stamped binaries; it never creates
or pushes the tag.

## Unreleased

No release has been tagged yet. Breaking changes below are for users of earlier checkouts.

### Breaking

- Formula `run.yaml` now records rendered steps and attempts, not one task and UUID per step.
  Old run files do not load. In `formula status --json` a step can have no task yet, and its
  state is a workflow state, not the queue's.
- Queued dependencies in `queue.yaml` now name the task ID and UUID together; old entries
  with dependency IDs alone do not load.
- The workbench has no sign-in: any browser on the machine that runs `munsu serve` opens its address
  and is in, and so is any other program there that reaches the port. `/login`, `/open` and the
  workbench's use of the API token are gone; `/v1/` still asks for it. A request must name serve
  by `localhost` or a loopback address, so a proxy that sends another `Host` is refused. See
  [who gets in](docs/workbench.md#who-gets-in).
- Two built-in layouts are gone: a project whose config names one must pick another from
  `munsu layout list`. `munsu harness capabilities` takes only a harness name; `munsu inspect` shows
  a seat's.
- Reopen old seat terminals: streams require the task UUID and, for a pane, the seat generation.

### Changes

- git no longer repacks a project behind seats that commit to it, which could lose their commits: no
  git of munsu's, a seat's or a chat agent's starts maintenance, and the watcher runs no
  `git gc --auto`. Your own git there still does; see [the footprint](docs/footprint.md).
- The workbench opens on a chat with your own lead agent, which `munsu serve` runs with no terminal (pi
  for now; `live` is the new adapter key). Its plans and results show as cards to approve, its work
  beside the conversation, and munsu wakes it for the mail of what it leads. The board moved from `/` to
  `/tasks`, and the rarely used pages are under **Other**. See [lead chat](docs/workbench.md#lead-chat).
- The workbench creates and edits workflows: a diagram of the steps with a form for each, a YAML
  preview, and a save that checks what a run checks and never replaces a file changed since it
  was opened. It loses a file's comments, once confirmed. The run page shows the same diagram
  with each step's state.
- `munsu fork <id>/<seat> <new>`, and the seat page, start a task from a copy of a claude or pi
  seat's conversation, on its own branch at the seat's latest commit. Uncommitted files are not
  carried. `session_fork` is the new adapter key.
- `munsu rewind <id>/<seat>`, and the seat page, list the turns of a claude or pi seat's
  conversation and restart the seat in a copy of it that ends at one of them. The old conversation
  is kept; files and commits are not taken back. `session_rewind` is the new adapter key.
- `munsu search <text>` finds text in the briefs, mail, hand-ins, reviews, check results and
  journals of live and stopped tasks, and with `--conversations` in agent conversations. It is
  lead only, reads in bounded pages with no index, and redacts secrets by pattern.
- The workbench has a Search page over the same records, without agent conversations.
- `scripts/release.sh <tag>` builds stamped darwin and linux binaries of an existing tag.
- The workbench has a task board from queue to delivery, review and agent lists, a live
  activity feed and a cost page for headless runs. The API adds `/v1/activity` and `/v1/cost`.
- Formulas can branch and join on check, review and approval outcomes. The lead confirms
  approvals and rejections against one hand-in. `trigger` can run checks and open reviews;
  `retry` repeats failed tasks and `repair` bounds restarts of a headless writer on failed work.
- **Workflows** lists formulas, starts runs with their variables, retries failed task steps and
  handles approvals. Submitting the same form again does not start another run; a changed formula
  requires a fresh form. **Schedules** adds, pauses, resumes and runs cron tasks. Removal requires
  confirmation and does not stop tasks already started.
- Optional token and cost caps gate launches by workspace, project, workflow, task or seat.
  They refuse unmetered panes and unknown spend, not a turn already running.
- `munsu evidence` and the hand-in page show checks, review findings and follow-up for one
  commit. `munsu inspect` and the seat page show generations, holds and harness capabilities.
  Hold, release and restart can target one generation.
- Install the workbench as a web app. `scripts/package-desktop.sh` bundles local launchers for
  macOS and Linux. The paired Windows client reads activity and sends messages. The Linux
  launcher and Windows client were cross-built, not run on their target systems.
- The Go plugin SDK in `sdk` shares the host's v1 wire types and includes an example plugin.
- `munsu offer` reports eligibility. `munsu dispatch` compares SSH machines and starts only on
  an eligible machine you choose with `--on`. It looks up a lost reply once by UUID rather than
  retrying; if the machine cannot confirm the outcome, it reports it as unknown.
  Dispatch was not tested over a real SSH connection.
- Fixed: `munsu gc` running while a task of a reused id stopped could leave the new record
  unlisted, or delete it. A record's name is now free only once gc is done with it.
