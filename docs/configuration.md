# Configuration

## Projects and defaults

The main file is `~/.munsu/config.yaml`. A project records a Git checkout and can override the host, base, worktree provider, layout, and role settings (harness, model, effort). The file also holds limits, prompt settings, and plugin enablement and pins. Use `munsu init` to record a project, `munsu config show` to inspect configuration, and `munsu config edit` to change it.

For layout selection at start, `--layout` wins over the project's layout, which wins over the home default. The task saves its resolved layout, so editing a definition does not change a running task's saved copy. See [`config.Config`](../internal/config/config.go) and [`StartOpts.newLayout`](../internal/task/start.go).

## Launch budgets

Optional caps in `config.yaml` suit **headless roles only**. A pane is unmetered; a matching cap refuses it, not counting unknown spend as zero. A spawnable role always uses a pane, so `munsu spawn` is unavailable while any of these caps applies. A pane task already in scope makes the total unknown and blocks even new headless launches. Stop the pane task and choose a `since` later than its stop time to exclude it. For example:

```yaml
budgets:
  workspace: {max_cost_usd: 100, since: 2026-01-01T00:00:00Z}
  workflow: {max_tokens: 500000}
  task: {max_cost_usd: 20}
  seat: {max_tokens: 50000}
projects:
  app:
    path: /src/app
    budget: {max_cost_usd: 50}
```

Each budget takes either or both caps (zero or absent means unset). Spend spans all retained live and stopped records for the workspace, project or individual formula run including retries; task and seat totals are per task UUID and seat name, across generations. A `since` timestamp skips records stopped before it without reading their contents; a spanning run counts whole. Removing records with `gc` also releases their spend; check `gc --dry-run` first. The project's lead-only `harness verify` is outside task accounting and can itself cost money.

Admission checks recorded usage before a start, round, resume, restart or spawn, not during a turn. A whole admitted batch may overshoot; an edit does not revoke an admitted batch. At or above either cap, or with unreadable, unmetered, pending or incomplete usage for that cap, no competing operation starts. Inspect `munsu ls <id> --spend`; wait for collection, fix unreadable records or adjust the cap or its window. A previously queued generation without admission needs `munsu restart <id>/<seat>`. Queue entries, automatic review gates and hand-in rounds wait rather than spending retries; a hand-in round tried again runs the required checks and done hooks again. Another admission check runs after 30 seconds or ten times the previous launch check, whichever is longer, or once the `budgets`, `defaults` or `projects` settings of `config.yaml` differ from the ones that refused it. Layout limits below remain separate headless-only task limits.

One run on one 8-core Mac, without `-race` and with a warm file cache, scanned 10,000 stopped one-seat records in about 3.3 s. The scan runs outside the launch lock and only when a cap applies; this is a measurement, not a limit.

If a headless turn hangs, inspect `munsu ls <id> --spend` and let the watcher enforce its timeout or run `munsu stop <id>`. For an uncertain launch with no ident, verify externally that the process ended before stopping the task; munsu cannot prove that from its records. Stop collects an identified turn after ending it. A cut result or a launch that could not be collected leaves the affected budget unknown, not zero. A stopped record cannot be collected later. After checking the actual cost, set `since` **later than the stop second** in the affected budget to exclude the record. This excludes **every earlier stopped run too**.

## Live tasks

`max_tasks` (16 unless set) is how many live tasks this home may have, and `max_run_tasks` (8 unless set) how many of them one formula run may have. Both are top-level keys; a formula or plan sets neither. A step over `max_run_tasks` stays queued without failing, and other runs and tasks go on; `munsu queue` and `munsu formula status` name the steps that hold the slots. A slot is held until the step's task is stopped, also while it waits for you, while it is repaired, or when it was dropped and its task still runs. A new attempt needs a slot of its own.

## Rings of a formula run

`defaults.run_rings` (5 unless set) is how many rings in a row for one formula run its lead may leave unread before munsu rings no more for it; its mail is still written. `0` rings never, and a negative value is refused. See [what the lead is told](flows.md#what-the-lead-is-told).

## Model of the lead chat

`defaults.chat_model` is the model the agent of every [chat of the workbench](workbench.md#lead-chat) starts with; tasks and their seats do not read it:

```yaml
defaults:
  chat_model: anthropic/claude-opus-5-5
```

Unset, the harness picks one itself, which for pi can be another provider when the one it would take looks logged out. The value has the form of a role's `model`; for pi write `provider/model` in full, as `pi --list-models` shows them, with an effort such as `:high` after it if you want one. munsu checks what the agent took before it sends it anything: a loose name, an unknown model or a provider with no login is refused with the next step, and munsu never goes on with another model. A change needs no restart of `munsu serve`: a chat takes it up with your next message once its agent is idle.

## Schedules

The [workbench](workbench.md#schedules) can add, pause, resume, run and remove schedules.
Schedules live in `~/.munsu/schedules/<name>.yaml`:

```yaml
name: daily-review
cron: '0 9 * * mon-fri'
project: app
layout: solo
harness: claude
brief: Review recent changes and report findings.
paused: false
```

`layout` and `harness` are optional. `schedule add` resolves the harness of roles that name none as
`munsu start` does and stores it. A fire never guesses one: it runs the harness each role names, else
the stored `harness`, else fails and names this file.
Names use 1–26 lowercase letters, digits, dots, or hyphens, start with a letter
or digit, and have no doubled or trailing separators, `.lock`, or `.state` suffix.
The length leaves room for the generated task id `<name>.<YYYYMMDD-HHMM>`.

The five cron fields are minute, hour, day of month, month, and day of week.
Use `*`, comma-separated lists, inclusive ranges, `*/n`, or `a-b/n` steps.
Month/day names are `jan`–`dec` and `sun`–`sat` (case insensitive); both 0 and 7
mean Sunday. When day of month and day of week are both restricted, either
matches (Vixie semantics). `@hourly`, `@daily`, `@weekly`, `@monthly`, and
`@yearly` are supported. Times use the watcher's local timezone; nonexistent
daylight-saving minutes are skipped, and repeated minutes can run twice.
An expression with no matching calendar date has no next fire.

The watcher checks schedules on its pane-poll cadence. New schedules start at
creation by `schedule add`, or at first observation for files created manually.
After an attempt (including errors or a live-task skip), last fire advances to
now: downtime does not create a catch-up storm. A task remains live until stopped
and removed from the active tasks directory. Paused schedules retain their state;
resuming can fire one overdue interval. `schedule run` ignores pause and due time,
but not the live-task check. Run state is separate in `<name>.state.yaml` and
survives spec edits. `schedule rm` removes both files, not any tasks already started.
`munsu check` validates schedule specs and project references offline.

## Harness adapters

| Location | Source |
| --- | --- |
| `~/.munsu/harnesses/<name>.yaml` | User adapter; loaded first. |
| [`internal/harness/builtin/`](../internal/harness/builtin) | Embedded fallback: `claude`, `codex`, `omp`, `pi`. |

An adapter describes how to find and launch a harness, start or resume a session, set arguments and environment, and detect readiness or attention in its pane. It can describe isolation and approval behavior. Installing munsu does not install these harness programs. Use `munsu harness list`, `munsu harness show <name>`, `munsu harness capabilities [<name>]`, or `munsu harness verify <name> --project <project>` to inspect or check one. The schema is [`harness.Adapter`](../internal/harness/harness.go).

`session_fork` is the arguments that start conversation `{session}` as a copy of conversation
`{source}`, in place of `session_new`, for [`munsu fork`](../README.md#fork); only that key takes
`{source}`. It needs both placeholders, beside `session_resume` and `session_store`: munsu counts
the copy as made once the store holds `{session}`, and until then every start of the seat forks
again with a new id. The built-in `claude` and `pi` set it; an adapter without it cannot fork. It is
not part of a live pass's spawn fingerprint.

`session_rewind` makes conversation `{session}` a copy of `{source}` that ends at an earlier turn,
for [`munsu rewind`](../README.md#rewind). It needs both placeholders, beside `session_resume` and
`session_store`. With `session_store: claude` it is one command, run before the running agent is
stopped, that writes the copy and takes no model turn; it also needs `{point}`, the id of the entry
the copy ends at, which only this key takes. It runs as `command`, the seat's isolation arguments
and these, with none of `args`, and the seat then resumes `{session}`. With `session_store: pi`
munsu cuts a copy of the session file itself, and `session_rewind` is the launch's session
arguments, with `{source}` the cut file. The built-in `claude` and `pi` set it. It is not part of a
live pass's spawn fingerprint.

`munsu harness capabilities` says, for each adapter in a pane and headless, what munsu can do: interactive use, resume, adopt, lineage, fork, rewind, steer, interrupt, permissions, isolation, structured activity, usage and cost, each `supported`, `restricted`, `unsupported` or `unknown` with the reason. It reads the adapter's file and runs no harness, so it does not replace a live pass. A doorbell typed into a pane is not steering, and a restart or a git branch is not a fork or rewind. The source is [`Adapter.Capabilities`](../internal/harness/capability.go).

The optional `headless` block lets a read role, or an opted-in hand-in writer, run without a pane. `args` replace the session flags, and `format` is one of `claude-stream-json`, `codex-jsonl`, `pi-jsonl` or `acp`. Use `acp` for any agent that speaks the [Agent Client Protocol](https://agentclientprotocol.com) on stdio. munsu is its read-only client and sends the prompt over the protocol rather than through `prompt_arg` (see [architecture](architecture.md#headless-seats)). For example, `headless: {args: [acp], format: acp}` runs `<command> acp`.

The optional `live` block lets munsu hold a chat with the Human's own agent, without a pane, for as long as its process lives. `args` follow `command` and must name the conversation `{session}`, which the same `args` take back later; `format` is `pi-rpc`, the only one so far, and only the built-in `pi` sets it. That agent is no seat: none of `args`, `approval`, `deny_tools` and `isolate` apply, it runs with the harness's own settings, and it gets no `MUNSU_*` variable but `MUNSU_CHAT`, the id of its chat. munsu gives no trust for the Human: pi leaves the resources of a project it does not trust out, and munsu says so. The block is not part of a live pass's spawn fingerprint. The source is [`LiveSession`](../internal/harness/live.go).

A seat reports its turns by writing `gen=$MUNSU_GEN state=<s>` to `$MUNSU_BUSY`; `<s>` is `busy`, `input`, `idle`, `done` or `failed`. `input` means a turn is waiting on a person. The watcher flags the seat `needs_input` from that line alone, with no screen marker, when the line was written after the watcher started, and the same code from a screen marker gives the same one notice. Once no marker shows, a later `busy`, `idle` or `done` line, or an ack after the latest `input` line, clears it; a new `input` line is another dialog. claude writes nothing when a person denies a permission, so an `input` line also stops counting, and the flag clears, once the seat's screen has shown its adapter's empty composer for about 10 seconds under that same line, read at both ends; a ring waiting on it then goes in. No ring, `--steer` included, goes in while an `input` line counts. Only `claude` writes `input`: its `PermissionRequest` and `Elicitation` hooks run the moment a permission or MCP dialog opens. Its screen markers stay, because the resume dialog has no hook and because claude writes nothing when a person denies a permission. Every other seat is unchanged and gets `needs_input` from screen markers alone. `codex` runs with `--disable hooks` and writes only `done` at a turn's end, from `notify`. `omp` and `pi` write no `input`. A headless or `acp` seat has no pane for a person to answer in: munsu is the ACP client and refuses each permission request itself.

## Profiles

A profile names one way to run a step's writers, so a plan can pick a cheap model for small edits and a strong one for hard ones:

```yaml
profiles:
  fast: {harness: claude, model: haiku, use: small edits with a clear check}
  deep: {harness: codex, effort: high, use: design changes across packages}
```

`harness` and `use` are required; `model` and `effort` are optional and need a harness whose adapter has that key. `use` is one line of at most 200 bytes that tells the Human and a planning agent when to pick the profile. A task started with a profile runs every `access: write` role of its layout with the profile's harness, model and effort; read roles keep theirs, so a step does not choose who reviews it. A write role that sets `args` is refused with a profile, since its args were written for the layout's harness.

A live pass is per harness, model and effort, so a layout needs its own pass as each profile: `munsu harness verify <harness> --project <project> --layout <layout> --profile <name>`. `munsu check` names a profile whose harness is unknown or lacks a key it sets.

## Layouts and prompts

| Location | Source |
| --- | --- |
| `~/.munsu/layouts/<name>.yaml` | User layout; loaded first. |
| [`internal/layout/builtin/layouts/`](../internal/layout/builtin/layouts) | Embedded fallback: `council`, `isolated`, `scout`, `solo`, `squad`, `writer`. A project and home that set no `layout` get `writer`. |
| `~/.munsu/prompts/` and [`internal/layout/builtin/prompts/`](../internal/layout/builtin/prompts) | User and embedded role prompts, looked up by file name. |

A layout groups roles with a `count`, `access` (`write`, `read`, or `none`), a prompt, and optional settings such as `reports_to`, `hand_in`, `headless` (a read role, or a hand-in writer in its own `clone` or `git-worktree` tree, run with no pane; see [architecture](architecture.md#headless-seats)), and delegated permissions. It can also set seat limits and watcher timings. `review_on_demand: true`, which needs a `hand_in` role, opens no round on a hand-in: the hand-in is recorded unreviewed until `munsu review` opens a round on it, so a start runs and verifies no read role, and nothing is delivered until a round passes; `writer` sets it. See the [`solo.yaml` example](../internal/layout/builtin/layouts/solo.yaml) and [`layout.Layout`](../internal/layout/layout.go). Use `munsu layout list` and `munsu layout show <name>` to inspect definitions.

`limits` caps a task started with the layout:

| Key | Effect |
| --- | --- |
| `max_seats` | Most seats, the layout's own and those spawned at run time; a layout without it spawns none. |
| `max_depth` | Deepest spawn depth of a spawned seat (default 1). |
| `max_cost_usd` | Budget in US dollars. Once the task's headless runs have spent this much, no new review round opens (`munsu review`, a hand-in, or a managed review is refused); the open round runs on. |
| `max_tokens` | The same budget in input plus output tokens. |
| `max_rounds` | Hand-ins that may end their review FAIL before no new round opens (default none; 3 for a plan's step). Dismissed and stalled rounds, and a second round on the same sha, do not count. |

At `max_rounds` the next hand-in waits, with no check run on it, and the lead's notice names the way on: `munsu review <id> --one-more <sha>`, for the lead only and only while that sha is the hand-in, allows one more round each time. The seats, tree and branch stay as they are, and a workflow step is held until then. The 3 for a plan's step is a judgement, not a measurement.

Each key must not be negative, and `max_cost_usd` must be a finite number; `0` or leaving out `max_cost_usd` or `max_tokens` sets no budget. Spend is the sum of each seat's recorded headless usage; pane seats record none. A run that did not report all its tokens or cost, or reported a negative, non-finite or overflowing number, counts what it did report and marks the sum incomplete, so `munsu ls` reads it as `at least` that. While a budget is set, an incomplete spend in what the budget counts, a run not yet counted, or a `seat.yaml` whose usage cannot be read refuses a new round, since unmetered spend is not free. `munsu ls` shows a task's usage line and each round's usage when any was recorded, and `munsu ls --json` carries them as `usage` on the task and its rounds. `munsu ls <id> --spend` breaks a task's spend down, live or stopped: each seat's total, the one the budget reads, then by harness and round and each run with its generation, from the `headless.completed` events; a seat whose total holds runs with no such event names them as unattributed. `munsu start --dry-run` prints the layout's roles, how many readers a review round spawns and how many of them are metered, and the limits, without guessing a number of rounds or a price. A running task keeps the limits of the layout it started with.

A missing user asset falls back to its embedded counterpart, but an invalid user file does not silently fall back. The lookup is in [`asset.Kind.Load`](../internal/asset/asset.go).

## Worktree providers and plugins

- `direct`: writers share the primary checkout. In a direct task, only the hand-in seat commits.
- `git-worktree`: seats get separate Git worktrees where configured. munsu runs each `git worktree add`/`remove` on one repo alone, under a lock file `~/.munsu/trees/.wt-<hash>.lock` keyed by the repo's git dir, so parallel tasks and seats never collide on `.git/worktrees`.
- `clone`: seats get separate Git clones where configured. Each is a local clone that owns its objects (hardlinked on one filesystem, copied across), so a branch delete and `git gc --prune=now` in the primary never take what a clone reads.

A read role never reads the primary checkout, which a direct writer may move past the sha its round reviews. With no `worktree` of its own it gets a tree of its own at that sha every spawn: a `git-worktree` in a `git-worktree` project, else a temporary local clone under the task's trees, which adds no worktree or ref to the primary, writes nothing into its `.git` and goes when the reader is respawned or stopped; never a plugin's. A read role may set `worktree: clone` or `git-worktree` itself; `munsu check` and `munsu start` refuse `worktree: direct` or a plugin on a read role.

These are core providers, not plugins. Additional providers and external integrations can use plugins, installed under `~/.munsu/plugins/<name>/` with a `plugin.yaml` manifest and an executable. See [`worktree.Core`](../internal/worktree/worktree.go) and [`plugin.Manifest`](../internal/plugin/plugin.go).

### Ignored files a seat needs

A new tree holds what git tracks, so a file git ignores, such as `.env`, is not in it. Name each
one a project's seats need, and munsu copies it into every tree it makes for a seat, a reader's
included:

```yaml
projects:
  app:
    copy_ignored: [.env, config/local.json]
```

Each entry is the exact path of one file from the project's checkout, never a pattern or a
directory. The file must be a regular one of at most 1 MiB that git ignores there and does not
track, with no link on its path; otherwise `munsu start` refuses before it makes anything, and
`munsu doctor` says why. The copy is the seat's own, readable by you alone, and is not updated
when the original changes; a seat's next new tree takes the file as it is then. A `direct` writer
works in the checkout and gets no copy. The temporary clone of a required check gets none either.

**A seat can read what is in these files**, and its model with it, so name only what an agent may
see. munsu does not count a copy as the seat's work, and refuses a hand-in or a review while any
commit of the task touches one, even one a later commit removed. It cannot stop a seat from
quoting a value in a message or in another file.

### Required checks

`required_checks`, under a project or under `defaults` (a project's own list replaces the
defaults'), names commands a commit must pass before a round on it opens or passes and before
delivery sees it:

```yaml
projects:
  app:
    required_checks:
      - {name: test, command: [go, test, ./...], timeout: 10m}
```

Each check runs in a temporary local clone of the sha, with the seat's environment allow-list,
not the lead's, a private `TMPDIR`, and no system or global git config. `timeout` defaults to
2m. A hand-in runs them before its round opens; `munsu check --task <id> [--sha SHA]` runs them
for the latest round's sha, or the hand-in's. The record, `checks/<sha>.yaml` in the task dir,
is bound to the task's uuid and the sha, and emits `checks.passed` or `checks.failed`. A
dismissal that would pass a round, `munsu review` and delivery each refuse a sha with no passing
record. A run whose watcher or command is stopped mid-check records nothing.

### Git delivery

A step of a formula run is never delivered by itself: munsu merges it into the run's branch.

The `git-delivery` plugin pushes a task's passed sha to `remote` (a remote name, URL or path;
a relative path, as git reads it, is from the project's checkout) under `branch_prefix` or to
`target_ref`. `munsu delivery retry <id> [--plugin NAME]`, lead-only, runs a task's delivery
plugin again on its latest passed and checked sha, live or stopped, once no attempt is in flight.

### GitHub delivery

For a project that should publish reviewed task commits, set the GitHub repository in
`~/.munsu/config.yaml` alongside its existing project settings:

```yaml
projects:
  app:
    plugin_keys:
      github-delivery:
        repository: OWNER/REPO
```

Run `munsu plugin enable github-delivery --project app` before starting the task. The watcher
needs `gh` on its PATH with stored GitHub.com credentials for an account that can push
branches and open PRs in that repository. Run `gh auth login --hostname github.com` as the
OS user and with the HOME used by the watcher. Plugin hooks do not inherit `GH_TOKEN` or
`GITHUB_TOKEN`, so setting either variable on the watcher alone will not authenticate delivery.
Use a full local Git checkout. The plugin uses the task's configured base
branch as the PR target and pushes the reviewed SHA to a unique branch in the same repository.
It does not support forks or GitHub Enterprise.

After a live root task has a PASS on a commit other than its starting SHA, the watcher pins that
SHA and opens one PR for the task. It never pushes later commits or merges, closes, or otherwise
changes an existing PR. Read the link and CI status with `munsu ls <id>` or `munsu ls <id> --json`
(`delivery.github-delivery`). Checks are polled about every 30 seconds until the PR closes or
merges. An already-open PR can be tracked after the task stops, until the stopped record is
garbage-collected. Disable the plugin for the project to pause delivery and tracking.

Queue and formula prerequisites keep the existing clean-stop rules: they do not wait for this
plugin or separately gate on GitHub CI. Review and merge the PR yourself, then follow the usual
task stop steps.

### Machines

To run tasks on another machine, install munsu there, initialize the project there, and run
that user's watcher (`munsu service install` or `munsu watch`). Each machine needs its own
local checkout, pane host, harnesses, and munsu home. Put the remote user, hostname and port
in your local SSH configuration; make sure the host key is trusted and SSH can authenticate
without prompting. The remote login shell must accept POSIX shell quoting and find `munsu`
on its noninteractive PATH.

In the local `~/.munsu/config.yaml`, map machine names to SSH host names or aliases:

```yaml
machines:
  builder: app-builder
  runner: app-runner
```

```sh
munsu machine builder -- start fix.login --project app -m "fix the login redirect"
munsu machine builder -- start test.login --project app -m "test the fix" --after fix.login
munsu machine builder -- queue
munsu machine builder -- ls fix.login --json
munsu machine runner -- ls
```

The commands after `--` are `start`, `ls`, `queue` (including `queue cancel`), `inbox`, `send`,
and `stop`. They run without a terminal or local stdin; pass a brief with `-m`, or use a
file on the remote machine. Your login shell there must be a POSIX shell, as munsu quotes each
argument for one. Output and exit status come from the remote command. For
interactive tools such as `attach` and `dashboard`, log into the machine directly.

Task IDs, capacity, dependency queues and PR delivery all belong to the selected machine.
Prerequisites must be on the same machine; the local dashboard, watcher and HTTP API do not
aggregate remote homes. There is no automatic machine selection or repository sync. When the
local command ends or the connection drops, the remote command is stopped too; if that
happened during a change, check the selected machine before retrying.

To compare the machines for a new task, then start it on the one you choose:

```sh
munsu dispatch fix.login --project app -m "fix the login redirect" --need resume
munsu dispatch fix.login --project app -m "fix the login redirect" --need resume --on builder
```

Without `--on`, `munsu dispatch` asks each machine for `munsu offer` and lists it as eligible, not
eligible or unknown, with every reason; nothing starts. A machine is eligible only when it says
that it records the project, its watcher is ready, its load and budgets allow a start, and every
role the start launches has an installed harness that supports each `--need` in the role's mode.
Unknown never counts as eligible, so a machine whose munsu has no `offer` command is not. A full
`max_tasks` is eligible, and the start queues there. When a budget is set there, a role that runs
in a pane is not eligible, since its spend is not metered. An offer carries its time, is advisory
and reserves nothing.

With `--on`, munsu asks that machine again and, if it is eligible, sends the start once. That
machine decides under its own limits and keeps the only record of the task. munsu reports the
start as `started`, `queued` or `refused`; when the answer was lost it looks the run up once by its
UUID, which can also show it `failed` in the queue or `stopped`. Otherwise the outcome is
`unknown`: munsu exits non-zero, does not retry and tries no other machine. Run the
`munsu machine <name> -- ls <id> --uuid <uuid>` command it prints before you dispatch the task
again, as nothing stops a second dispatch of the same work to another machine.

The brief is part of the remote command line, as it is with `munsu machine`, so other users of
either host may see it in the process list. Put no secret in a brief.
