# munsu

munsu is a CLI that runs a team of coding agents on one repository. Each agent, a **seat**, is a
coding-agent harness (Claude Code, Codex, omp or pi) in its own tmux, herdr or Rex pane. munsu
starts the seats from a team **layout**, relays messages between them, runs review rounds on the
commits writers hand in, and recovers after a crash. You, or an agent you run, are the **lead**:
you start tasks, answer seats, and integrate the work that passed review.

munsu is local by default: writers commit, a round of readers votes on one sha, and the lead
integrates the branch with git, gh or gh-axi. Core munsu never pushes. The opt-in
[GitHub delivery plugin](docs/configuration.md#github-delivery) opens PRs for reviewed tasks and
tracks CI without merging. Use [named SSH machines](docs/configuration.md#machines) to run
and inspect tasks in separate munsu homes. Opt into the [local HTTP API and outbound webhooks](docs/api.md) and the [browser workbench](docs/workbench.md) with `munsu serve`, and pair a phone on the LAN with `munsu serve --lan` ([Deployment](docs/deployment.md#phones-on-the-lan)).

munsu is pre-release: its commands and files can change without compatibility shims. Releases are
`v0.x.y` tags; [CHANGELOG.md](CHANGELOG.md) lists each one's breaking changes.

## Requirements

- Linux or macOS, with Git.
- Go 1.27.4 or newer to build it.
- A pane host: [tmux](https://github.com/tmux/tmux), herdr or Rex.
- At least one harness program on `PATH`: `claude`, `codex`, `omp` or `pi`. munsu does not
  install them.
- A home (`~/.munsu`) on a local POSIX filesystem, for its locks, hard links and change
  detection. On one with an attribute cache (NFS, SMB, sshfs, a VM bind mount) the watcher can see
  mail, requests, hand-ins and seat changes late.

## Install

The repo is private, so set `GOPRIVATE` first:

```sh
export GOPRIVATE=github.com/minhtri2710/munsu
go install github.com/minhtri2710/munsu@latest
```

`munsu --version` prints the module version and commit from Go's VCS stamp. A build without one
(`-buildvcs=false`, a source tarball) takes them from the linker:

```sh
go build -ldflags "-X github.com/minhtri2710/munsu/internal/cli.buildVersion=v0.1.0 -X github.com/minhtri2710/munsu/internal/cli.buildCommit=$(git rev-parse HEAD)" .
```

`sh scripts/release.sh v0.1.0` builds those stamped binaries of an existing tag for darwin and
linux on amd64 and arm64 into `dist/`; it never creates or pushes a tag.

## Quick start

```sh
cd ~/src/app
munsu start fix.login -m "fix the login redirect"   # records this checkout, starts a watcher
# A new harness needs one live pass first: run the munsu harness verify command start names,
# then start again.
munsu dashboard                     # live view; keys attach, send, review, restart and stop
munsu view fix.login/soldier-1      # follow one seat read-only, in any terminal or split
munsu inbox --wait                  # wait for the seats' messages and round outcomes
munsu stop fix.login                # retire the task once its work is integrated
```

In a repository no project records, the first `munsu start` records it as a project named after
its directory, with the `direct` worktree provider, the `writer` layout, and the Rex host in a Rex
terminal, else herdr when it is on `PATH`, else tmux, and says how to change that; `--dry-run`
only says it would. A harness runs in a task only after its live pass, and start names the
`munsu harness verify <name> --project <project>` it still needs. `munsu init` sets the same up
ahead of time, idempotently, and takes `--host`, `--worktree`, `--layout` or `--plugin`;
`munsu doctor` checks tools, host, provider and plugins.

No task starts, spawns or restarts a seat until the home's watcher is ready. With none running and
no watcher service registered, a lead's `munsu start`, `review`, `restart` or `spawn` starts
`munsu watch` in the background, logging to `~/.munsu/watch.log`, and prints its pid to stop it
with; `munsu service install` keeps one running across logins under launchd or
`systemd --user`. Where no user manager should run it (CI, a container, a sandbox `HOME`), run
`munsu watch` in the foreground under its supervisor.

To have an agent lead tasks from its own pane, install the lead guide where it reads skills:

```sh
munsu skill --install
```

It writes `munsu/SKILL.md` under `~/.claude/skills` for Claude Code and `~/.agents/skills` for
Codex and pi, for each agent whose home (`~/.claude`, `~/.codex`, `~/.pi`) exists. It replaces
only a copy it wrote that nobody edited since; `--force` replaces any.

## How a task runs

1. `munsu start <id>` creates a task from a brief (`-m` or `--brief FILE`), resolves its project,
   layout, harnesses and worktree providers, and opens one pane per seat. A bare
   `munsu start <id>` resumes a live task.
2. Writers work in the project's checkout or, when configured, their own worktree or clone. The
   hand-in seat commits and runs `munsu done -m "summary"`.
3. The watcher records the hand-in and opens a **round** on that sha with fresh reader seats, each
   in a tree of its own at that sha;
   with the default `writer` layout it opens none, and the hand-in waits **unreviewed**, never
   passed or delivered, until the lead runs `munsu review <id>`.
   Each reader ends with `munsu done PASS|FAIL|BLOCKED -m "reasons"`. The round waits for every
   reader, or `review_timeout`: one FAIL fails it, a PASS from each passes it, and otherwise it
   stalls. A FAIL that does not hold the lead may dismiss on that sha with
   `munsu dismiss <id>/<reader> --sha <sha> -m "why"` (one `--finding F` each when it names two
   or more findings); the FAIL stays on record, and the round
   passes once each FAIL is dismissed and every other reader passed. No new round reviews a sha
   a round failed: dismiss the FAIL, or have the writer fix it and hand in a new sha.
4. The outcome reaches the lead's inbox. A PASS names one reviewed sha: the lead integrates it,
   or sends the writers back and opens a new round with `munsu review <id>`.
5. `munsu stop <id>` retires the task. `munsu stop --discard` drops unmerged work and writers'
   uncommitted changes, so use `--dry-run` first.

Start a follow-up with `munsu start <id> --after <prerequisite> -m "brief"` (repeat `--after` for
multiple prerequisites). A prerequisite must already exist and finish stopping without
discarding its work; a hand-in or a passing review does not release it. New lead tasks also queue when
`max_tasks` is full. The watcher starts the oldest eligible task when it can; a blocked task
does not hold up unrelated work. A queued start returns immediately even for a council:
use `munsu queue` or `munsu queue --json` to check why it is waiting, or
`munsu queue cancel <id>` to remove it before it starts. When its start failed, fix the reason and run
`munsu start <id>` to queue it again as it was.

Messages go through files, not the pane: `munsu send <to> <text>` queues one, the watcher links it
into the recipient's inbox and rings a doorbell in its pane, and `munsu inbox` prints and acks it;
`munsu inbox --peek` prints without acking, with ids that `munsu inbox --ack ID` acks once handled.
`munsu exchange open` asks several seats for one reply each and collects them as one notice.
If the watcher stops, `send` and `done` still queue, and what they queue waits for it; they, and
`status`, warn when the watcher is not ready, and `munsu ls` notes a stopped or stale watcher.

## Commands

`munsu --help` and `munsu <command> --help` are the reference; every command takes `--json`.

| Group | Commands |
| --- | --- |
| Tasks | `start`, `fork`, `spawn` (add a seat), `ls`, `search`, `queue`, `formula`, `machine`, `dispatch`, `offer`, `dashboard`, `stop` |
| Seats | `attach`, `view`, `inspect`, `discover`, `observe`, `adopt`, `send`, `inbox`, `exchange`, `hold`, `release`, `restart`, `rewind`, `status` |
| Review | `done`, `review`, `evidence`, `dismiss`, `delivery` |
| Admin | `init`, `config`, `layout`, `harness`, `plugin`, `schedule`, `service`, `watch`, `serve`, `device`, `mcp`, `check`, `doctor`, `gc`, `skill`, `completion` |

Plugin commands run as `munsu <name> <id>`; `munsu plugin list` names them.

### Fork

`munsu fork <id>/<seat> <new>` starts task `<new>` with the source's project, layout and role
prompts. Its seat `<seat>` starts from a copy of that seat's conversation, in its own tree and
branch at the seat's latest commit; review and delivery still compare with the source task's base,
so they show the inherited commits. The brief is the source's unless `-m` or `--brief` gives one.
The source task, its conversation, tree and branch do not change.

Its limits:

- Uncommitted and untracked files are not carried; munsu warns with their count.
- The copy is taken when the new agent starts, so a retry after a failed launch copies the source's
  conversation as it is then.
- Only claude and pi in a pane can fork. codex, omp and headless seats cannot.
- Only the lead forks, between the source's turns. It takes a pane writer the layout starts with,
  with its own tree, and never queues the new task; a task a formula run gates is not forked.
- `munsu fork` passed one trial each with claude 2.1.354 and pi 1.11.0, from the command line and
  from the seat page's button. From the page, claude's fork acted on the brief it was given; pi's
  treated it as text to ask about first, and answered once asked in its pane.
  `munsu harness verify` does not try a fork.

### Rewind

`munsu rewind <id>/<seat>` lists the finished turns of the seat's conversation. With
`--to <point>` the seat is restarted in a copy of the conversation that ends with that turn. The
old conversation is kept, and `munsu inspect` shows its id. The seat's page does the same.

Its limits:

- Only the conversation goes back. Files and commits stay, and munsu says how many commits of the
  seat's branch have a commit time after the turn, and how many files are uncommitted.
- Only claude and pi in a pane can be rewound; codex, omp, headless seats and readers cannot.
- Only the lead rewinds, and not while the seat is in a turn.
- Turns before the harness last compacted the conversation are not offered, and a session file over
  64 MiB is not read.
- claude's cut uses `--resume-session-at`, which its `--help` does not list and its interactive
  screen ignores, so munsu runs it under `-p`. pi's docs promise nothing about a cut session file,
  which munsu writes itself. So munsu reads the copy before it stops the running agent, and one
  that does not end at the chosen turn changes nothing.
- `munsu rewind` was tried once each with claude 2.1.354 and pi 1.11.0, from the command line and
  from the seat page's buttons. In both the agent remembered only what came before the chosen turn.
  claude may list a turn a moment after it ends, and appends its own closing lines to the old
  session file as it exits, so that file grows though its conversation does not change. After
  claude's `/compact` the page offered no earlier turn; a compacted pi conversation was not tried.
  `munsu harness verify` does not try a rewind.

### Search

`munsu search "rate limit"` finds a line of text in the briefs, mail, hand-ins, reviews, check
results and journals of live and stopped tasks, filtered with `--project`, `--task` and `--kind`.
`--conversations` adds what agents said or showed. It is a plain substring match with no ranking,
it is the lead's alone, and it redacts secrets by pattern, which cannot find every one. See
[Search task text](docs/flows.md#search-task-text).

### Scheduled automations

Run recurring task briefs with the watcher running (`munsu watch` or the watcher service):

```sh
munsu schedule add daily-review --cron '0 9 * * mon-fri' --project app -m 'Review recent changes'
munsu schedule ls
munsu schedule pause daily-review
munsu schedule resume daily-review
munsu schedule run daily-review
munsu schedule rm daily-review
```

`add` also accepts `--brief FILE`, `--layout`, `--harness`, and `--paused`. It settles the harness
now, as `munsu start` does, and stores it, since no one is there to ask when the schedule fires.
All schedule commands support `--json`. Cron uses local time, five fields, and
`@hourly`, `@daily`, `@weekly`, `@monthly`, or `@yearly`. Missed intervals coalesce
into one run; a still-live previous task causes a recorded skip, not an overlap.
`run` fires immediately even when paused, with the same overlap protection.
See [configuration](docs/configuration.md#schedules) for the on-disk format.

## Browser workbench

`munsu serve` serves a browser workbench at `http://127.0.0.1:7373/`, next to the API under `/v1/`.
Open that address in any browser on the same machine; there is no sign-in, so [anything on the machine
that reaches the port controls munsu](docs/workbench.md#who-gets-in). It opens on a
[chat with your lead agent](docs/workbench.md#lead-chat) (pi for now), which munsu runs with no terminal: you say what
you want, approve its plans and results there, and follow the work beside it. A lead in a terminal
shares the same tasks, plans and records. The workbench also lists
and starts tasks, shows seats, review rounds and the live journal, previews and confirms `stop`
(including `--discard`), opens a round and dismisses a reader's FAIL, types into a seat's pane in
its terminal (the seat is held while you type), reads and acks the lead's mail and sends messages, and
shows a hand-in's diff and checks. Every action runs the same task code as its command. It also runs
workflows and [creates and edits them](docs/workbench.md#editing) on a diagram of their steps.

```sh
munsu serve                 # loopback only
munsu serve --lan           # HTTPS for phones on the LAN: prints a QR code and a one-time pairing link
munsu device list           # devices paired with --lan
munsu device revoke <id>    # unpair one
```

See the [workbench guide](docs/workbench.md) for each view and the security model. A Playwright suite for it
lives in [`e2e/browser/`](e2e/browser/README.md) and is not part of `go test`.

## Layouts

A layout names a task's roles, how many seats each has, and whether they write, read or neither.
`munsu layout list` and `munsu layout show <name>` print them; `munsu layout new <name> --from
<layout>` copies one to `~/.munsu/layouts/` to edit.

| Layout | Seats |
| --- | --- |
| `writer` | The default: one writing soldier who hands in; no reviewer runs until `munsu review` opens a round on the hand-in, which stays unreviewed, not PASS, and is never delivered until a round passes it. |
| `solo` | One writing soldier who hands in, one reviewer per round, opened by each hand-in. |
| `isolated` | As `solo`, with the soldier in a git worktree of its own whatever the project's `worktree` is, so it fits a step of a plan in any project. |
| `council-review` | One writing soldier, three reviewers per round. |
| `squad` | A sergeant who hands in, a soldier (more with `munsu spawn`), three reviewers. |
| `council` | Three read-only advisors answer the brief; no hand-in. |
| `advisor` | One read-only advisor; no hand-in. |
| `scout` | One read-only scout; no hand-in. |
| `fleet` | A standing captain who starts and manages up to four child tasks for the lead. |

Pick one with `munsu start --layout`, a project's `layout`, or the home default, in that order; with none set, `writer`.

## Configuration

Everything munsu keeps lives in `~/.munsu`: `config.yaml` (projects and defaults), user
`harnesses/`, `layouts/`, `prompts/` and `plugins/`, task records under `tasks/`, and the watcher's
lock, heartbeat and service log (`watch.log`). A user file overrides the embedded one of the same
name. `munsu config show` prints the config as munsu reads it, `munsu config edit` changes it, and
`munsu check` validates every user file offline.

- **Harnesses.** Built-in adapters: `claude`, `codex`, `omp`, `pi`. `munsu harness verify <name>
  --project <project>` runs an adapter's live pass. `munsu start --harness` picks the harness for
  roles that set none.
- **Worktree providers.** `direct` (writers share the project's checkout), `git-worktree` and
  `clone` are built in. A reader never reads the project's checkout: each gets a temporary tree
  of its own at the round's sha, a `git-worktree` in a `git-worktree` project and otherwise a
  clone ([details](docs/configuration.md#worktree-providers-and-plugins)).
- **Plugins.** An executable with a `plugin.yaml` manifest under `~/.munsu/plugins/<name>/`, enabled
  with `munsu plugin enable <name>`; `munsu plugin --help` documents the hook protocol. The
  [`sdk`](sdk) package holds its types for a plugin in Go, with a [tested example](sdk/example). The
  built-in `github-delivery` plugin pushes a reviewed commit, opens a PR and tracks its checks
  (see [GitHub delivery](docs/configuration.md#github-delivery)); the first-party `notify` plugin
  sends notices to the desktop or an ntfy topic.

## Uninstall

Run `munsu stop` on every task, then remove the watcher service, munsu's home and the binary
`go install` placed:

```sh
munsu service uninstall
rm -rf ~/.munsu
rm "$(go env GOBIN)/munsu"         # when GOBIN is set
rm "$(go env GOPATH)/bin/munsu"    # when GOBIN is unset
```

## Documentation

- [Architecture](docs/architecture.md): processes, package boundaries and core terms.
- [What munsu changes on your machine](docs/footprint.md): every write outside your own commands, when it happens and how to undo it.
- [State on disk](docs/state.md): what lives in `~/.munsu` and which process writes it.
- [Runtime flows](docs/flows.md): starting tasks, delivering mail, review rounds and status.
- [Configuration](docs/configuration.md): projects, hosts, harnesses, layouts and providers.
- [HTTP API and webhooks](docs/api.md): local task control and signed outbound lifecycle events.
- [Browser workbench](docs/workbench.md): what `munsu serve` shows at `/`, LAN pairing, device revocation and the security model.
- [Deployment](docs/deployment.md): filesystem, supervising the watcher, backups and stuck tasks.
- [Development](docs/development.md): test prerequisites, test isolation and platform lanes.
- [Lead guide](internal/cli/skill.md) (printed by `munsu skill`) and the
  [seat protocol](internal/task/protocol.md) embedded in every task brief.

## License

See [LICENSE](LICENSE).
