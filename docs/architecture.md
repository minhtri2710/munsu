# Architecture

munsu is a Go CLI. Commands and the watcher coordinate through a local filesystem, not a watcher RPC API. A ready watcher is a prerequisite for opening task panes, but a lead's `start` can create the task and launch its seats directly. The watcher delivers messages, handles asynchronous requests, reviews, pane polling, and recovery, and starts tasks from due cron schedules. Task operations and the watcher run executable plugins on lifecycle hooks. The opt-in `munsu serve` puts a local HTTP API and a [browser workbench](workbench.md) in front of the same task operations and posts signed webhooks for task lifecycle changes it observes in the home. `munsu mcp serve` offers an MCP client the coordination commands of the role it runs as.

```mermaid
flowchart LR
    Lead["Lead or Human"] --> CLI["munsu CLI"]
    CLI --> Task["Task operations"]
    CLI --> View["ls / dashboard"]
    Task <-->|"Metadata, queues and locks"| Home["Local state: ~/.munsu"]
    View -->|"Read snapshot"| Home
    Watch["munsu watch"] <-->|"Poll and process queues"| Home
    Task -->|"Open and manage panes"| Host["Pane host: tmux, herdr or Rex"]
    Watch -->|"Poll screens, ring and manage panes"| Host
    Host -->|"Runs one seat per pane"| Seat["Coding-agent harness"]
    Seat -->|"Runs munsu commands"| CLI
    Task --> Git["Git checkout, worktree or clone"]
    Seat -->|"Works in assigned location"| Git
    Watch -->|"Start tasks from due schedules"| Task
    Task -->|"Run lifecycle hooks"| Plugins["Executable plugins"]
    Watch -->|"Run lifecycle hooks"| Plugins
    Client["HTTP client"] -->|"Bearer token"| Serve["munsu serve"]
    Serve -->|"Runs and wakes a chat's lead agent"| Chat["Lead agent of a chat"]
    Chat -->|"Runs munsu commands"| CLI
    Browser["Browser or paired phone"] -->|"This machine, or a device cookie"| Serve
    Serve -->|"List, start, stop, review, send and type"| Task
    Serve -->|"Observe task changes"| Home
    Serve -->|"Signed webhooks"| Receiver["Webhook receiver"]
```

Run one watcher per home: use `munsu service install` for the OS user service (systemd on Linux, launchd on macOS), or `munsu watch` in the foreground in a sandbox. `watch.lock` prevents concurrent watchers for that home. A foreground watcher logs to stderr; the service logs to `~/.munsu/watch.log`.

## Headless seats

A read role, or the hand-in writer, may set `headless: true` when every harness it lists has a `headless` block (`claude`, `codex` and `pi` ship one; `pi` runs `pi -p --mode json` and its run ends at `agent_settled`). Its seats get no pane: the spawn prepares the seat and writes `seat.yaml` with no ident, and the watcher's file pass starts the harness's headless mode once, in its own process group, with stdout in `seats/<seat>/headless.out` and stderr in `seats/<seat>/headless.err` (mode 0600). Only the output file is parsed, so diagnostics never count as a result; a pass trims `headless.err` past 1 MiB to its last 64 KiB, and a run that ends with no verdict shows the lead the redacted end of its diagnostics. Once that process is gone, whichever watcher started it, the pass parses the output with stdlib `encoding/json` ([`harness.ParseHeadless`](../internal/harness/headless.go)), records the token usage in `seat.yaml` (shown by `munsu ls`), and hands in the verdict the run gave through `munsu done`, else the one its reply opens with. A run with neither ends as an exit the lead is told of, and a run past `review_timeout` is absent, as a pane reader is. Pane polling, doorbells and attach skip headless seats. Each completed run also appends a `headless.completed` journal event with its generation, round, harness and usage, which `munsu ls <id> --spend` breaks the seat totals down by. Before a round's readers spawn, their brief gets a review context read from git once: the round's commits, size and changed paths against the task's base, with the commands that show the rest. `munsu harness verify` passes the pane mode, and with `--headless` the headless mode of the layout's headless roles; each pass is keyed apart, and `ArgsKey` covers the `headless` block, so a changed block needs a fresh headless pass before a headless run spawns.

A headless hand-in writer is opt in: the role needs `access: write`, `hand_in: true`, `worktree: clone` or `git-worktree` (never `direct`), a harness that isolates, and no `project_config` or `can_spawn`; no role may report to it, as its run reads no mail. It runs with the same adapter argv, `approval` and `deny_tools` as a pane seat of that harness, so munsu grants it nothing a pane writer lacks. Its pass is its own (`headless, writer: true` in `verified.yaml`): `munsu harness verify --headless` has its one turn commit in its tree and run `munsu done`, and passes only when the handed-in sha is the tree's `HEAD`, past the base, with the tree clean, so a reader's pass or a PASS reply never stands for it. The watcher starts its run once per generation; the hand-in goes through `munsu done` and the same tip, base-sha and done-hook checks as a pane writer's, and its reply hands in nothing. Once the run ends, its usage is counted, and when no hand-in of that run was taken the lead is told why (no `munsu done`, a refused hand-in, or `review_timeout`, past which the watcher ends the run), with `munsu restart` as the step. No pass, resume or FAIL runs it again: only a restart does, which `max_cost_usd` and `max_tokens` gate as for any headless seat. Mail sent to it, a FAIL's reasons included, waits in its inbox for that next run, and `munsu send` says so.

A layout with `review_on_demand: true` (the built-in `writer`, the default when no layout is set) separates hand-in from review: the watcher takes a hand-in through the same checks and hooks, records its sha in the task's `handed-in` file and tells the lead it is unreviewed, and opens no round. `munsu review` opens the round on that recorded sha, also once the writer has ended, and only then checks the readers' harness passes, so a start neither spawns nor verifies a reader. Every gate that delivers or proves work merged still reads the latest round's PASS alone, so an unreviewed hand-in is never delivered, and `munsu ls`, the API and `munsu stop` name it unreviewed, never passed.

`munsu view <id>/<seat>` and the dashboard's capture pane follow a headless seat's runs through one [`snapshot.Feed`](../internal/snapshot/feed.go): each read takes only the bytes `headless.out` grew by since the last, at most 1 MiB (a lag skips the oldest bytes and says so), keeps a line cut between reads until it ends, and keeps its last 200 lines. A new generation or a task started anew under the same id starts it over. Each line goes through [`harness.Activity`](../internal/harness/headless.go), which keeps only tool names, turns, that a reply came, the usage reported and how the run ended: never reply or thought text, a command line, a tool's input or result, or an escape sequence. An ACP run's client writes an `acp_tool` line of each tool call's kind and status alone to `headless.out` for this. A view writes, acks and starts nothing, so any number of them, opened or killed at any time, leave the run, its mail and its verdict as they were; a pane seat's view shows its state, and its screen stays with `munsu ls` and `attach`.

A `headless` block with `format: acp` runs an [Agent Client Protocol](https://agentclientprotocol.com) agent, so any ACP agent can be a headless reader through a user harness YAML alone, with no parser of its own. The run's stdin and stdout carry JSON-RPC 2.0, its stderr goes to `headless.err`, and once the turn ends munsu writes its result line to `headless.out`. munsu acts as the client ([`harness.RunACP`](../internal/harness/acp.go)): it sends `initialize` (protocol version 1, with no file system or terminal capability), `session/new` in the seat's tree, then `session/prompt` with the seat's prompt instead of `prompt_arg`. The reply is the `agent_message_chunk` text after the turn's last tool call. Input and output tokens come from the prompt's answer: when its `totalTokens` is its input and output tokens, with or without its thought tokens, the cache reads and writes are taken as counted in its input, and otherwise they are added to it. The cost comes from the last `usage_update`; one in another currency leaves the cost incomplete. munsu rejects every `session/request_permission`, choosing a reject option or else cancelling, and refuses every other request the agent makes. When the turn ends, munsu appends one `acp_result` line to `headless.out`, closes the agent's stdin and sends SIGTERM to its process group. The file pass then reads that line as it reads any headless output. A turn that ends with anything but `end_turn`, an error answer, a malformed message or output that stops early is recorded as a failed run.

## A chat's agent and serve

The agent of a chat is no part of `munsu serve`: it speaks through files, so a serve that is stopped, killed or replaced by another build does not cut its turn, and there is no process between the two. While it runs, `chats/<id>/run/` (0700, each file 0600) holds:

| File | What it is |
| --- | --- |
| `in` | A FIFO, the agent's stdin. The agent has it open for writing too, so it never ends. |
| `out`, `err` | Its stdout, which serve follows by offset, and its stderr. The records are the agent's own; munsu adds no format to them. |
| `here` | A FIFO that serve has open for reading. The kernel closes it with serve, however that ends, so the agent can tell that it is alone. |
| `kept.json` | How far serve read `out`, and what that came to: the reply so far, running calls, open questions, waiting messages and the mail it was woken for. |

The serve that holds `chats.lock` proves the process by `ident.yaml` (its pid and start) and that the files are what munsu made: this user's, of that mode and kind, and no links. Then it reads on from the offset in `kept.json` and follows. Reading again only rebuilds what serve knows; it sends nothing. An answer or a wake is recorded before it goes out, so none is sent twice: serve says of an answer whose fate is unknown that it may not have arrived, and wakes again only an agent that read all its input and took up no wake. An agent that cannot be taken back is ended when it is proven to be munsu's, left alone when it is not, and its turn is told as cut.

serve gives back the disk of what it read every 8 MiB and at each turn's end, by a hole in `out`. An agent bounds itself, as no other process is sure to be there: pi by [`pi-live.ts`](../internal/harness/builtin/assets/pi-live.ts), which munsu loads into it. It ends with SIGTERM 10 minutes after its turn when no serve is there, 24 hours after serve went even in a turn, and when its output takes 512 MiB of disk. serve removes `run/` once the agent is gone.

What this does not do: munsu cannot know the exit status of an agent it took back. A service manager that ends a whole cgroup (systemd without `KillMode=process`) or a restart of the machine ends the agents too, and their turns are cut. A stop of the turn that serve is killed in may lose the messages it was giving back.

## Names used in code

- A **task** is a globally named unit of work within a munsu home. It records a UUID, project, brief, layout, seats, and Git base.
- A **seat** is an agent instance with a role and an address such as `fix-config/soldier-1`. Round readers add a suffix such as `reviewer-1.r2`. The **lead** coordinates the task; `lead` is a special mailbox address, not a regular layout role. A lead is a pane, or a **chat**: a conversation in the workbench with an agent that `munsu serve` runs with no pane, recorded in `chats/<id>/`. A child task reports to its parent seat.
- A **host** manages panes; a **harness** is the coding-agent program and its adapter; a **worktree provider** manages the checkout or tree. A **layout** describes roles, counts, access, and permissions.
- A **hand-in** submits a commit and summary. A **round** records which SHA was reviewed and its outcome. A **doorbell** tells a recipient to read their inbox; it is not the message itself.

A **fork** is a new task whose forked seat starts from a copy of another seat's conversation.
`seat.yaml` records the source run, seat, generation, conversation and commit before launch, and
whether the copy is made, pending or dropped. The seat's branch starts at that commit while the
task keeps the source's base.

A **rewind** moves a seat to a copy of its conversation that ends at an earlier turn. The turns are
read from the harness's session file when asked for. The copy is made and read back while the old
process runs; only one that holds the conversation up to the turn and nothing after it lets munsu
stop that process, after checking again that no turn began. `seat.yaml` then records the
conversation left, the turn, the time and whether the harness has written the copy, so a start
after a crash uses the old conversation or the checked copy. munsu writes nothing to the old
session file, though claude appends its own closing lines to it as it exits, as at any restart, and
no file or commit of the seat's tree is changed.

## Code map

| Entry point or package | Responsibility |
| --- | --- |
| [`main.go`](../main.go), [`internal/cli`](../internal/cli) | Entry point, Cobra commands, input and output. |
| [`internal/task`](../internal/task), [`internal/worktree`](../internal/worktree), [`internal/formula`](../internal/formula) | Task lifecycle, Git operations, seats, worktree providers, review rules, and formula workflows. `formula` also owns saving a definition (the only writer of `formulas/`, under the same checks a run makes) and laying out its graph for a diagram. |
| [`internal/store`](../internal/store), [`internal/taskdir`](../internal/taskdir) | Filesystem primitives, home and task paths, and record formats. |
| [`internal/redact`](../internal/redact) | Text an agent or a seat wrote, made safe to show: control sequences stripped, credentials redacted by pattern, cut to a bound. |
| [`internal/search`](../internal/search) | Search over the records of live and stopped tasks, for `munsu search` and the workbench: read-only, redacted, a page at a time. |
| [`internal/watch`](../internal/watch), [`internal/schedule`](../internal/schedule), [`internal/beat`](../internal/beat), [`internal/service`](../internal/service) | File and pane processing, cron schedules, watcher readiness, and OS service management. |
| [`internal/chat`](../internal/chat) | The lead agents of the workbench's chats: one long-lived process each, started, resumed, woken for mail and ended by the one `munsu serve` that holds `chats.lock`. An agent in a turn outlives that serve, and the next one takes it back ([below](#a-chats-agent-and-serve)). The harness layer (`harness.Live`) speaks the agent's own protocol, so nothing above it knows which harness it is. |
| [`internal/plan`](../internal/plan) | Plans a lead proposes with `munsu plan`, and what became of each version shown in a chat; the diagrams a chat's agent draws. |
| [`internal/api`](../internal/api) | Local HTTP API (`munsu serve`) and signed outbound lifecycle webhooks. |
| [`internal/web`](../internal/web), [`internal/device`](../internal/device), [`internal/qr`](../internal/qr) | The browser workbench (`web.New(Config)` returns an `http.Handler` with no dependency on cobra or serve's listener, so another host can mount it), `--lan` device pairing with serve's self-signed certificate, and the QR encoder for pairing links. See [Browser workbench](workbench.md). |
| [`internal/mcp`](../internal/mcp) | MCP stdio server (`munsu mcp serve`) whose tools are scoped to the caller's role: a writer seat, a reader seat, a coordinator (a seat of `access: none`), or the lead. |
| [`internal/pane`](../internal/pane), [`internal/harness`](../internal/harness), [`internal/proc`](../internal/proc) | Host operations, harness launch and screen signals, and process identity. |
| [`internal/config`](../internal/config), [`internal/layout`](../internal/layout), [`internal/asset`](../internal/asset) | Settings, layout schema, and user/embedded asset lookup. |
| [`internal/snapshot`](../internal/snapshot), [`internal/dashboard`](../internal/dashboard) | Shared status model and Bubble Tea dashboard. |
| [`sdk`](../sdk), [`sdk/example`](../sdk/example) | The plugin wire types, shared by the host, the first-party plugins and outside plugins in Go, and an example plugin. |
| [`internal/plugin`](../internal/plugin), [`internal/plugin/hook`](../internal/plugin/hook), [`plugins/notify`](../plugins/notify), [`plugins/githubdelivery`](../plugins/githubdelivery) | Executable plugin protocol, its hook names, and first-party notification and GitHub PR delivery plugins. |
| [`internal/desktop`](../internal/desktop), [`internal/ui`](../internal/ui), [`internal/esc`](../internal/esc), [`internal/refusal`](../internal/refusal) | Desktop notifications, terminal formatting and escape handling, and errors with suggested next steps. |
| [`internal/testwait`](../internal/testwait) | Polling helper for tests. |

[`internal/boundaries_test.go`](../internal/boundaries_test.go) is the architecture gate: every package has a row of the module packages it may import, a new package fails until it has one, and only the packages it lists may start processes.
