# munsu v2: core spec

munsu is a CLI that drives coding-agent harnesses in terminal panes. The core runs tasks,
seats, layouts, messaging, review rounds and recovery entirely on the local machine.
Everything that talks to an outside system is a plugin, for example a forge or a worktree
provider. This spec covers only the core and the plugin protocol (§9); first-party
plugins have their own specs in `plugins/`. There is no MVP: all of it is in scope, and
milestones (§11) set build order only.

The repo is `minhtri2710/munsu` (MIT, private until M4), the binary is `munsu`, and its home
is `~/.munsu`.

# Part I: Core

## 1. Goal and non-goals

The core starts agent seats from adapter files in tmux, herdr or Rex panes. Writers work in the
project's own checkout by default, or each in its own tree when config says so. The core
relays messages, runs review rounds, and recovers after a crash. Each home's watcher runs as a
user service of the OS user manager (§6 Watcher, W-120).

Without plugins, munsu is purely local:
- writers commit;
- `munsu done` records the sha;
- a round of readers decides on it;
- the Human, or the lead, integrates the branch with git, gh and gh-axi.

Plugins add outside integrations through the protocol in §9.

Non-goals:
- hard-coded ranks (captains are a layout template, §4);
- remote homes, AFK mode, wake leases, stow and self-update;
- a task authority, since state is derived from git and the panes;
- backlog awareness;
- Windows;
- MCP or a web UI;
- headless seats over a harness's own protocol, and ACP: seats stay TUIs in panes (W-50, W-51).

## 2. Threat model

munsu is not a sandbox. Seats run as the Human, with the Human's credentials and harness
config. Its checks catch honest mistakes and crashes, not a hostile seat. Plugins are trusted
code that runs as the Human when the watcher or the lead runs them (§9).

**The core guarantees:**
- munsu reads seat files with `O_NOFOLLOW`, refuses any that is not a regular file (R-3), and
  writes into seat dirs only by CreateTemp plus rename.
- Every request is validated against `layout.yaml`. Nothing is spawned or started from a
  seat's own process.
- The seat env is an allowlist (§6), so harness markers never reach a seat by inheritance.
- munsu makes no pane host call from a seat (§8).
- Process identity is checked before any signal.
- Seat text and plugin notices are framed as data for every agent that reads them, and are
  stripped of control bytes wherever munsu prints them: inbox, `ls` seat captures, notices. That
  includes the lead agent, and captains, which hold start and manage power. A seat acting as a
  child's lead never reaches that child's readers. Its mail to that child's writers is framed as
  their lead's direction, as its brief is their task, with any text it quotes still data (§6
  Doorbell and ack). A managed `review` cannot re-roll a FAIL.
- **A seat never plants what munsu runs.** munsu runs git with hooks and fsmonitor off (§8),
  never execs from a seat-writable path, never runs a seat-written file, and passes seat text
  only as data. Every plugin must uphold the same rule (§9).

Accepted exposures:
- **Harness config.** Every seat runs its harness on the Human's own config (§7) and writes it
  as the harness does: sessions, settings, login state. Seats share it with each other and
  with the Human's own sessions, and a seat can change what the Human's harness later runs.
- **Approvals off.** Every seat runs its harness with approval prompts off: claude under
  `bypassPermissions`, codex with approvals and sandbox bypassed, pi, which has no approval
  gate, and omp under `--auto-approve` with an overlay that clears restricted folders and the
  consent and confirm prompts omp raises on its own (W-143). What the Human's omp config denies
  is still refused (W-145). A dialog that still shows stops the seat, its rings are held, the
  lead is told, and whoever is at the pane answers it (W-142): an approval prompt of the
  Human's own omp config, omp's `cfg://` settings change, which declines itself unanswered, and
  the prompts claude raises under `bypassPermissions` anyway, such as a dangerous removal
  (W-144).
- **Dialog text drift.** munsu knows a dialog only by its lines on screen. A harness version
  that changes them is not refused: `start` warns of a pass at another version (§7
  Verification), and until the markers are checked again a ring can type into a dialog it
  no longer knows. For claude, which updates often, the warning is all (W-146); for omp, the
  markers are checked again whenever munsu moves to a new omp (W-147).
- **Stop hooks beyond munsu's.** A claude seat also runs Stop hooks munsu did not write, such
  as those of the Human's user settings and plugins, and a `project_config` writer's repo
  hooks. One that blocks the stop keeps the turn going after munsu's hook wrote `done`, so the
  seat reads idle (§7 Busy state) and a ring may type its doorbell into that turn. claude
  queues the line and runs it once its running tool or Stop hooks end, within that turn or as
  the next; nothing is interrupted or lost.
- **omp and the repo.** omp cannot be isolated from the repo. In every omp seat, readers
  included, the repo's code runs through its plugins (`<repo>/.omp/plugins`), the language
  servers its `.lsp.json` declares, and its settings (`.omp/config.yml`,
  `.claude/settings.json`, for example `shellPath`). Nothing turns these off (§7).
- **Prompt influence.** The live pass proves isolation (§7) only for the planted vectors, the
  things that run code. A seat's model may still read the repo's skills, rules and project
  prompt files, such as `CLAUDE.md`, and follow them. munsu neither blocks nor reports them.
- **`project_config` writers.** They run without `isolate` on a live pass taken isolated
  (§7), so no pass shows the harness on the repo's own config.
- **Direct writers.** In a direct task (§8) the writers share one checkout and its branch.
  munsu cannot tell which seat wrote a file; it checks only the committer identity at hand-in
  (§3), which any seat can forge (W-66).

## 3. Core loop

Seats are addressed as `<id>/<seat>`, and an address that names no seat is refused. Inside a
seat, a bare `<seat>` means its own task. From the lead, a bare name must be unique among live
tasks, or it is refused with the candidates, and a bare name that is a live task's id is
refused in every command that takes a bare seat (R-5, W-97).

**Start.** `munsu start <id>` creates a task from a brief, or resumes the task with that id.
- The id matches `^[a-z0-9][a-z0-9.-]{0,39}$`, with no `..`, `.-`, `-.` or `--`, no trailing
  `.` or `-`, and no `.lock`. An id of the form `verify-<8 hex>` is reserved for
  `harness verify` and refused; other `verify-` ids, such as `verify-login`, are valid (R-7).
- **Harness.** Each role's `harness`, `model` and `effort` come from the layout's role, else
  §4 Config roles. A role still without a harness takes the lead's, from the first that
  applies: `--harness`; for a child task, the requesting seat's; the nearest ancestor process
  of `start` that matches an adapter's `command[0]` by §5 Process identity, since munsu reads
  no environment variable for it: an agent's children inherit variables other agents set; on a
  TTY, the Human's pick among installed adapters with a live pass. A role with no model or
  effort passes no flag for it. `layout.yaml` holds the resolved values, so resume, rounds and
  `restart` never resolve them again (W-78, W-79, W-80, W-81).
- `start` refuses (R-6) when:
  - a non-empty brief is given for an id whose task exists, which a start with no brief resumes;
  - a `munsu/<id>-<seat>` branch exists;
  - a stopped task with that id has a pending apply (§3 Stop) (R-8);
  - the host or provider is missing;
  - the host is busy: with the global `max_load` set, its 1-minute load average per CPU is over
    it or cannot be read (R-9). `spawn` of a dynamic seat refuses the same way; resume,
    `restart` and a round's readers never check it, so rounds always spawn. An unset key
    checks nothing, and loading `config.yaml` refuses a `max_load` below 0, NaN or infinite
    (R-10);
  - a `start` hook refuses (§9);
  - a role's harness has no live pass for the role's spawn fingerprint (§7 Verification) (R-44);
  - a role needs the lead's harness, and `start` runs under no agent, without a TTY and without
    `--harness`; `--harness` names no adapter; or, on a TTY, no installed adapter has a live
    pass to pick (R-11);
  - a role took its harness from `--harness`, the requesting seat, process ancestry or the
    pick, and that harness's version command fails, since its program is missing (R-43, W-97);
  - with no `--project`, the cwd's repo is no project's path, when `start` creates a task
    (R-60);
  - a `-m` or `--brief` is given but empty after trimming whitespace, for an id with no task;
    an existing task resumes, and in a seat the watcher refuses the request the same way (R-12,
    W-97);
  - for a direct task, one with a `direct` writer (§8): the primary has a detached HEAD;
    `git status --porcelain` prints anything, untracked files included; or another live task
    has a `direct` writer in the same primary (R-13). These run with the base, so `--dry-run`
    shows them, and the last runs again once `task.yaml` is written, under
    `~/.munsu/spawn.lock` taken after the task flock, so two starts on one primary never both
    pass; that refusal removes the new task dir. Resume never checks them.
- Under the task flock it writes `task.yaml` (a task uuid, project, base branch and base sha,
  lead, the `--harness` that gave a role its harness, and the enabled plugin set, §9 Snapshot),
  `brief.md` (the protocol, then the task),
  `layout.yaml`, and `roles/<role>.md`: the role's prompt, then each `config.yaml` `prompts`
  file that names the role, from `~/.munsu/prompts/`; an unreadable one refuses (R-14). The
  lead is the caller's pane or `parent: <task>/<seat>`. The base branch is the project's
  `base:`, else the primary's checked-out branch; a direct task always takes the primary's
  branch and sha (W-62).
- It acquires a tree for each writer and spawns each writer and `access: none` seat; readers
  spawn only when a round opens. The first prompt tells the seat to read `$MUNSU_BRIEF`.
- Task ids are global. `start` on an existing task resumes it (§5 Recovery) from any project
  with what creation wrote, so `--project`, `--layout` and `--harness` only warn. `start` hooks
  run only on creation, as pure checks, before the new task's dir is made, so
  a start interrupted in its hooks leaves none. A child's hooks run under its parent's flock,
  once the parent and its requesting seat are re-checked live and the id is still free, so a
  racing stop or retire of the parent either sees the child or wins before any hook runs. A
  pane-led task rebinds its lead to the caller's pane; a task with `parent:` keeps its parent.
- **Wait.** A lead `start` of a council layout waits once the task runs, on create and on resume;
  `--wait` makes any other layout wait, and `--wait=false` opts out. It polls the lead inbox as
  `inbox --wait` does (§6 Doorbell and ack), holds no flock, and ends at the first unacked message
  that is not a plugin notice (§9), which it prints and acks; Ctrl-C acks nothing. A plugin notice
  never ends it: on a TTY it is printed and acked as it lands, elsewhere it is acked only when the
  wait ends and printed in its result. It names the next step, but after a council notice or the
  `decide` or `stalled` of a latest round that is PASS or STALLED it names the integrate or review
  step, since waiting helps neither (W-97). It exits 0 once that message printed, 3 on timeout with
  the start result and any plugin notice still on stdout, and 1 when refused or when the task stops
  mid-wait. `--dry-run` never waits, and a task with a `parent:` never waits, since its notices go
  to the parent seat, which `start` names instead (W-95). Refused before anything is written or
  resumed: `--wait` in a seat, where `start` is a request; `--wait` with `--dry-run`; `--timeout`
  when `start` will not wait, which is `--wait=false`, `--dry-run`, a layout that is not a council
  and no `--wait`, or a seat (R-15); `--wait` or `--timeout` on a task with a parent (R-16); and a
  negative `--timeout` (R-98, §6 Doorbell and ack).

**Protocol.** `start` prepends the embedded `internal/task/protocol.md` to every brief once, so a
recorded brief given again keeps one copy. In a direct task only the hand-in seat commits, and every
other writer edits only the files it was assigned and runs no git command that writes; munsu
enforces that only through the first-parent check of §3 Hand-in (W-63).

**Status.** `munsu status`, in a seat, replaces `rw/status` whole: one line of at most 200 bytes
and a percent from 0 to 100; with neither it clears the status. It refuses outside a seat, a
percent outside 0..100, a text over 200 bytes, and a text with a line break (R-17). The seat can
write the file by hand, so every reader keeps only its first line within the cap, strips control
bytes and drops a bad percent.

**Hand-in.** `munsu done -m summary` writes `rw/done`, which the watcher consumes into
`handin/<request id>` and, once it is answered, keeps in `answered/handin/`. A body of at most
256 KiB is copied whole to `seats/<s>/files/<request id>.md`, and a notice carries a 2 KiB preview
plus that path; verdict bodies take the same path and cap. A larger body refuses `done` (R-18).
A notice that carries previews adds, after them and any `## Remember`, each such seat's bottom 12
screen lines as the watcher reads them while building it, as §7 evidence cut to its last 2 KiB; a
retired seat, or a pane that is not alive or cannot be read, adds none (W-131).
- A body's `## Next` lines are actions the lead may send back to that seat.
- A body's `## Remember` section holds lessons for later seats, and only a pane lead gets it:
  each notice to the task's pane lead that carries a body, and the round's `decide`, `stalled` or
  `council` notice for the hand-in body that opened the round, adds it, framed as data and capped
  at 2 KiB, for the lead or the Human to curate into `~/.munsu/prompts/`. A child's PASS brings
  it to the root task's lead (§4 Standing tasks and child tasks). No text a seat gets holds it, a
  seat that leads a child task included, and neither seats nor munsu write there.
- A hand-in seat's sha equal to the current round's is a duplicate; the watcher tests it
  again under the task flock before it opens a round, so two hand-ins of one sha open one
  round. A worker's hand-in is always reported, to the seat it reports to, since a direct
  worker's sha is the primary's HEAD.
- A hand-in seat's `munsu done` refuses, and writes nothing, while its HEAD is the task's base
  sha, and the watcher refuses a hand-in of that sha before step 1, to the seat and the lead,
  with no hook run and no round; a worker is exempt, and a HEAD equal to the latest round's sha
  is not refused (R-19).
- For the hand-in seat, the watcher:
  1. checks the sha is the tip of the seat's branch (§4 Branches) in the primary, importing it
     first from a clone tree (R-21);
  2. for a direct hand-in seat, refuses when a commit in
     `git log --first-parent <base sha>..<sha>` has a committer other than the hand-in seat's
     identity (§6). Commits a `git merge` brings in from another branch are off that line, so a
     worker's branch is merged with `--no-ff`, never fast-forwarded. This is the only
     multi-writer check munsu makes (R-20);
  3. runs the `done` hooks. A refusal here or in step 1 or 2 goes to the seat and the lead, and
     no round starts. A `retry` backs off from 30s, doubling up to 10m, and the lead is told
     after 1h; each failed attempt is logged with a bounded, stripped stderr tail (W-97);
  4. starts the next round on the sha.

**Review round.** For round n+1 the watcher appends `n+1 sha open` to `round`, ending round n
first if it is open (below), kills the previous readers, checks the sha out in a fresh tree for
each reader (§8), and spawns each as `<role>-<i>.r<n+1>`. A reader ends with a `munsu done`
verdict of PASS, FAIL or BLOCKED and its reasons.
- A read seat's first `munsu done` is final. It is written by `link(2)` of a synced temp file
  onto `rw/done`, so a second is refused while the first waits for the watcher or once the
  seat's `verdict` is recorded; a seat recorded absent is told so instead. A writer's `done`
  still replaces one the watcher has not consumed (R-22).
- A second verdict that reaches the watcher while its round is open is recorded `late`, and
  its seat is told it was ignored; a reader of an ended round is not posted to (W-98).
- A reader is absent if it said BLOCKED, hit `attention_required`, or passed `review_timeout`
  with no verdict, whatever its pane's state. Absence is final. A reader that exits without a
  verdict is not absent: the lead gets its `exit` notice (§6) and may `restart` it, so a
  watcher that starts after the pane server died marks nobody absent. A reader first seen dead
  or at an attention code past `review_timeout` is absent with no `exit` notice (W-99). A
  reader whose pane is dead when it is marked absent is recorded absent for its exit, not for
  the timeout.

With N readers, P PASS verdicts and F FAIL verdicts:

| Outcome | When |
|---|---|
| PASS | P > N/2 |
| FAIL | F ≥ N − floor(N/2) |
| STALLED | neither, and every reader has voted or is absent |

The first outcome is written once under the flock. A council's round has no early outcome: it
ends once every advisor has a verdict or is absent (§4 council). Then readers are killed, late
verdicts are ignored, and ended rounds never respawn.
- A round still open when the next opens, by `munsu review` or a hand-in on a new sha, ends
  first by this table, every reader with no verdict counted absent. Its outcome line and
  `n+1 sha open` are one write under the task flock; each such reader that was recorded gets
  `ABSENT superseded by round n+1`, and the lead gets no `decide` or `stalled` for it (W-97).
- `munsu review`, from any caller, refuses while the hand-in seat's head is still the task's base
  sha: no round opens, no reader spawns and no open round ends, and the refusal names the commit
  that makes review possible. A head with any commit past the base may be reviewed, before `done`
  too. A council's round on the base sha opens by its own path (§4 council) (R-90).
- The lead gets `decide` or `stalled`; a FAIL also goes to the hand-in seat with every reason.

**Integrate.** A PASS tells the lead, or for a child task the root task's lead (§4 Standing
tasks and child tasks), which branch and sha passed and the primary that holds them, to
integrate with its own git, gh or gh-axi, then to stop the task. The PASS reads the branch tip;
when the branch no longer points at the passed sha, it says the branch moved, so the lead
integrates the passed sha, not the branch. munsu itself never pushes, and the core does not
check the branch tip at merge time (W-60).

**Stop.** `munsu stop <id>` retires a task, or with `--seat` one dynamic seat, never the
hand-in seat (R-24); seat indices are never reused.
- Unmerged work needs `--discard` (R-23). Work is merged once
  `merge-base --is-ancestor <sha> <base branch>` holds in the primary at stop time, so a
  hand-made squash or rebase merge still needs it. A `--seat` stop keeps the hand-in seat's
  branch, so there a seat's work is also merged when its tips have no commit outside that branch
  and the base branch; other seats' branches do not count, and a git error refuses. A tree on a
  branch the seat made counts as that branch's work, which the refusal names. Stop deletes only
  the branches munsu made, so one the primary holds stays, `--discard` included, and the stop
  says so; one only the seat's tree holds, as a clone's, goes with the tree. Both stops
  also count uncommitted changes in a writer's tree, untracked files included, as work; a
  reader's tree never counts. Council and standing tasks never need it, nor does a direct writer,
  whose work is on the base branch. Uncommitted changes are checked before the kills and again
  after them, before any tree is released; changes found after the kills refuse with the seats
  already stopped and every tree kept, and a later stop that passes these checks finishes the job.
  `--discard` drops only the stopped task's work, never a live child's (§4 Stopping with
  children).
- An unknown seat identity refuses the stop. munsu names the seat and deletes nothing.
- A refusal before the kills names, in one refusal, every blocker those checks find, each with
  its step: unknown seat identities, live children or each child's refusal, uncommitted changes
  and unmerged work. A tree munsu cannot prove, or whose changes git cannot read, is named too,
  and keeps the merged check from running, since that check needs the tree.
- A dry run runs the stop's checks before the kills, its children's included, refuses as the
  stop would there, and reports what the stop would stop, delete and hand off; the cwd check
  follows the kills, so it does not run. It kills nothing, runs no hook, takes no flock, and
  releases, deletes or moves no tree, branch or record, except that a `--seat` check in a clone
  task fetches the hand-in seat's branch into the primary, as every such check does.
- Otherwise it:
  1. saves each screen;
  2. kills each seat whose identity matches;
  3. refuses while a process has its cwd in a tree, never counting the primary;
  4. releases the trees;
  5. deletes local branches and caches without following links;
  6. writes `stop-reason` in the task dir and moves the task to `tasks/.done/<id>.<UTC seconds>`,
     the first second from then that no record of the id holds;
  7. runs the `stop` apply hooks, passing `discard`. A running apply is not pending: a `start`
     of the id waits for it to end, and only a crashed or failed apply leaves its record pending.
- A failure after the first kill says which seats are stopped, whose kill or release failed and
  which trees are released or kept, a direct writer's primary always kept, and a later stop
  finishes the job; a failed apply says the task is stopped and its apply pending.
- For a direct task, the primary keeps every file, commit and branch: stop releases nothing there,
  and `restart` and `--fresh` never reset it. Last, it runs `git switch --no-overwrite-ignore
  <home>`, home being the project's `base:` (default `main`), only when the task branch is not
  home, the primary is still on it and `git status --porcelain` is empty; the flag fails the switch
  rather than overwrite an ignored file home tracks. Otherwise it finishes the stop without
  switching and says why. It never merges, forces, stashes, resets or rewrites history (W-64,
  W-65).
- A whole-task stop names, per seat it ends, the mail that seat never read, as an ended seat's
  `undelivered` notice names it (§6); a dry run names what would go unread. A retired seat or a
  reader of an ended round is left out: the watcher names its mail on its first pass after the
  seat ends, so a whole-task stop before that pass, or with no watcher running, names it nowhere.
  A stop the watcher runs or relays, a council's end or a managed stop, tells the stopped task's
  lead in an `undelivered` notice, and passes it the `stop` hooks' notices and its trees' release
  notices, those whose `to` names a seat of the stopped task framed as sent to it; a root task's
  lead gets them in the record's lead inbox, and one ring of its pane, when it has one, names
  that inbox. The lead's own stop of a root task prints those notices, and `--children
  stop` prints a child's release notices, whose lead's seat moves or retires with the parent.
- A failed apply leaves a pending-apply record in the `.done` dir, which `ls <id>` and a dry run
  name, and `stop <id>` retries only the apply and names it. Otherwise `stop` is idempotent: on a stopped task, or with `--seat` on
  a seat already retired, it changes nothing and says it was already stopped. `--seat`, `--discard` and
  `--children` on a stopped task refuse, since nothing is left to change (R-24).
- A stop acts only on the task it checked: under the flock, the task dir must still hold that
  task's uuid. When that task has moved, or its id now holds another task, one still being
  created included, the stop is a no-op and says the task was already stopped.
- `stop-reason` is `council` (§4 council), `parent` (a parent's `--children stop`), `request`
  and the requesting seat (a managed stop, §4), `plugin` with the plugin and command (a plugin command's `then: stop`,
  §9), `discard`, or else `stop`.
- `munsu gc` removes each `tasks/.done/<id>.<UTC seconds>` dir stamped longer ago than
  `--older` whose `task.yaml` names that id. It never removes one holding a pending-apply
  record, a name of another form, or a link. An `--older` that is negative or is not a
  duration with a known unit, such as `5d`, refuses (R-25).

## 4. Layouts

A task has one layout. Built-in layouts are embedded, and `~/.munsu/layouts/<name>.yaml`
overrides one with the same name. Layouts are parsed with `KnownFields(true)`. Layout names
match `^[a-z0-9][a-z0-9-]{0,39}$`; role names match `^[a-z][a-z0-9]{0,15}$`, and `lead` and
`munsu` are reserved.

```yaml
name: squad
roles:
  sergeant: {count: 1, access: write, hand_in: true, prompt: sergeant.md}
  soldier:  {harness: [codex, claude], count: 1, access: write, prompt: soldier.md}
  reviewer: {count: 3, access: read, prompt: reviewer.md}
limits: {max_seats: 8, max_depth: 1}
watch: {silent_after: 20m, review_timeout: 45m}
```

Role keys:
- `harness`: one name, or a list cycled across `count`. A role without one takes the
  config's or the lead's harness (§3 Start);
- `args`: put on the adapter's argv before `deny_tools` and `isolate.argv` (§7);
- `model` and `effort`: plain tokens the adapter's `model` and `effort` keys put on its argv
  as flags; munsu writes no harness config for them (W-58);
- `worktree`: overrides the project's provider;
- `project_config: true`: writers only, and turns isolation off;
- `hand_in: true`: the seat whose hand-ins open rounds.

**Config roles.** `config.yaml` sets a role's `harness`, `model` and `effort` where layouts
leave them out, by role name across every layout, under `defaults.roles.<role>` or
`projects.<p>.roles.<role>`. A layout's own value wins, then the project's entry, then the
defaults'. An entry whose harness is no adapter, or whose `model` or `effort` is not a token
(below), is a `check` error, so `config edit` and `start` refuse it (R-11).

**Routing** is derived from the layout.
- `reports_to` edges work both ways and default to `lead`.
- A pane lead reaches every seat. A seat acting as a child's lead reaches only that child's
  writers.
- Readers report only to `lead`.
- A route the layout does not allow is refused (R-26).

**Branches.** A `direct` writer has no branch of its own: it works on the task's base branch
in the primary. Every other writer's branch is `munsu/<id>-<seat>`. A hand-in seat's own
branch forks from the base. A worker's branch forks from the hand-in seat's, which in a direct
task is the base branch, and the hand-in seat merges worker branches from the primary.

**Seat requests.** With `MUNSU_SEAT` set, `spawn`, `start`, `review`, `restart` and `stop`
write `rw/req/<uuid>.yaml` (`kind: spawn|start|manage`) and the watcher acts.
- One consumer validates every request: a UUID filename, opened with `O_NOFOLLOW` and only as
  a regular file, at most 64 KiB, parsed with `KnownFields` into the kind's struct, and the
  requester's grant checked against `layout.yaml` (R-31).
- The requester is the seat whose `rw/` holds the request.
- The request is consumed by a move under the flock. Before its action runs, the consumed file
  records that the action began. The result is written last, into its copy in `answered/req/`,
  and only then does the consumed file leave `req/`; the requester gets `spawned`, `started`,
  `managed` or `refused`. A seat's requests are taken, and answered, in the order it wrote them.
- After a crash, a consumed request not answered whose action never began gets `refused`
  ("interrupted"). One whose action began is validated again, as the consumer validates it, and
  replayed: a `spawn` or `stop` finds what it already did and is answered with that, and so is a
  `start` whose child is live and descends from the seat, which resumes it. A `start` whose child
  is gone, a `review` and a `restart` would act twice, so each gets `refused` ("interrupted,
  perhaps after it ran").
- A request belongs to the task, by uuid, that queued it: once a later task holds the id, it is
  neither acted on nor answered, and the watcher log names it.
- A request named by its UUID is not acted on once its seat is retired, whether it was still in
  `rw/req/` or was consumed before the retire: its result is `undelivered`, and the lead of the
  seat's task gets an `undelivered` notice (§6). A `manage` action holds the flocks of every task
  from the requester's down to its target, and acts only while the seat is not retired and the
  target still descends from it. A request whose action fails once its seat is retired is
  reported the same way; that action may have done part of its work.
- Request text only ever reaches a brief.
- A `manage` request is refused when its role lacks the verb in `can_manage`, when it names a task
  that does not exist, except a `stop` of a descendant that has already stopped (§4
  `can_manage`), and when it carries a `discard` or `children` key, whatever its value.
- A seat never gets a step it cannot run: a `refused` result reaches the seat as the refusal's
  first clause, which may itself name a step the seat can run, then the refusal's own step when
  the seat can run it, such as the `stop` of a descendant under its `can_manage`, else the step
  to ask the seat it reports to (§4 Routing), never a step of the refusal's that it cannot run.
  The lead's commands and the watcher log keep the whole text.
- A request whose work is recorded and then fails to start answers `spawned`, `started` or
  `managed` (a `restart`, `refused`), naming the seats that did not start, never the error
  text; the cause and the step go to the lead of the requester's task as a `spawn` notice (§6).
  A managed stop whose task is stopped and whose apply then fails answers `managed`, naming what
  the stop deleted and the pending apply, which the seat's own `stop` retries.

**Dynamic spawning.** `munsu spawn <id> <role>` is run by the lead, or by a seat whose role
lists `<role>` in `can_spawn`.
- `-m T` writes the seat's own `seats/<s>/brief.md`, the task brief then T. `$MUNSU_BRIEF`
  names it whenever it exists, else the task brief.
- Recorded writers and dynamic seats, plus the summed reader counts, must fit in
  `max_seats`. Reader slots stay reserved, so rounds always spawn.
- `max_depth` caps the spawn chain. The lead and the layout's own seats are at depth 0, and a
  spawned seat is one deeper than its spawner. An omitted `max_depth`, or one of 0, is 1: the lead
  and the layout's seats spawn, and the seats they spawn do not.
- Readers, the hand-in role and a role the layout lacks cannot be spawned (R-32, W-97).

**Validation** runs in `start` and `--dry-run`, and fails closed (R-27, R-28):
- at most one `hand_in: true` role, with count 1 and `access: write`;
- any write role means exactly one hand-in role and at least one read role;
- read roles have no `reports_to`, `can_spawn` or `project_config`, need an `isolate`
  harness, and use only the core providers `clone` or `git-worktree`, never `direct`;
- no write or none role has a read role as its `reports_to` (R-91);
- the graph has no cycles, and every seat fits in `max_seats`;
- every harness is verified;
- a role's `model` or `effort` is a token of at most 64 bytes, starting with a letter or digit,
  of letters, digits and `._:/@[]-`, and every harness in its list has that adapter key
  (R-29);
- `council: true` appears only on writer-less layouts, and a council needs a read role
  (R-30);
- standing layouts use only `access: none` roles. `can_start`, `can_manage` and `children:`
  appear only there, and `can_manage` needs `can_start` and holds only review, restart and
  stop.

**Built-ins** set no `harness`, `model` or `effort` on any role, so every seat runs the lead's
harness unless `config.yaml` sets the role's (W-78, W-79, W-80, W-81). They are `solo`,
`council-review`, `squad` (the example above without the soldier's `harness`; its soldiers
share the sergeant's checkout, §3 Protocol), the standing `fleet` (below), and three councils:
- `council`: N `advisor` readers each vote on the base sha, and the round's outcome is the §3
  majority outcome. The lead gets the `council` notice with the tally and each advisor's verdict
  and preview, or why it is absent. The watcher stops the task once the lead acks that notice, so
  the result is read first; a refused stop is logged and tried again. A `start` of its id after
  that ack stops it first, so a rerun is a new council, never a resume of the old one. Every
  message and preview of a seat's text names the whole text's path, live and under `tasks/.done`,
  so a report over 2 KiB stays reachable after the stop.
- `scout`: a `council` with one `scout` reader. PASS means answered and FAIL or BLOCKED could
  not answer, never approval.
- `advisor`: a `council` with one `advisor` reader: PASS for go ahead, FAIL for do not (W-58).

Review on a hand-in always uses the majority rule.

**Standing tasks and child tasks.** Captains are a template built from `standing`,
`can_start`, `can_manage`, `reports_to` and `labels`, as the built-in `fleet` layout shows. No
code path knows the words general, captain, sergeant or soldier.
- **Standing tasks.** `standing: true` means no hand-in and no rounds, running until `stop`.
  An `access: none` seat runs in its own `work/` dir, needs an `isolate` harness, refuses
  `done` (R-71), and is exempt from `silent`.
- **Starting a child.** A `can_start` seat's `munsu start <id>`, given a layout, a brief and
  optionally a project, sends `kind: start`. The watcher checks the id, that the layout is in
  `children.layouts` and the project in `children.projects` (default the parent's), at most
  `children.max` live descendants in the root's tree, a depth of at most the minimum
  `children.depth` over all ancestors (default 1), and at most `max_tasks` tasks in the home,
  counting every task there, finished ones awaiting a stop included (R-33, W-97). `max_tasks`
  bounds a seat's child start only: a lead `start` and a resume are never refused by it. An
  existing id that descends from the requester is resumed, not refused. Children on one primary
  with `direct` writers refuse from the second (§3 Start), so children that run in parallel need a
  `worktree:` setting.
- **Descent** is by seat. A target qualifies only if its `parent:` links reach exactly the
  requesting seat. The same rule governs `<child>/<seat>` addressing.
- **The child's lead** is the parent seat. Its notices go to the captain's inbox, and the
  captain reports up with `send lead`. A round outcome reaches the captain with no integrate
  step and no `## Remember`, naming only steps its role can run, and a FAIL or STALLED stays
  with it. A PASS also goes, in the lead's form, to the root task's lead, which integrates it.
- **`can_manage`** is any subset of review, restart and stop, over descendants only.
  - Flags are closed: `restart` takes `--fresh` and `--harness`, and `stop` takes `--seat`.
  - `stop` of a descendant that has already stopped answers as the lead's does (§3 Stop). A
    target that does not descend is refused before anything else, stopped or not.
  - The watcher runs the lead command's own code, including the rules of §10 `restart`.
  - `review` runs only after STALLED, or after the head has moved.
  - `--discard` and `--children` are never manageable.
- **Stopping with children.** A task or `--seat` with live children needs
  `--children stop|reparent` (R-34).
  - Every child is prechecked, and any refusal refuses the whole command.
  - `stop` recurses. `--discard` never propagates, so a child with unmerged work refuses the
    whole command (W-97).
  - `reparent` makes the root pane the child's lead.
- **Labels.** `labels:` in config renames roles for display; `init` names the pane lead
  `general`.

## 5. State and recovery

```
~/.munsu/config.yaml           defaults, labels, max_tasks, max_load, prompts, plugins; projects
~/.munsu/plugins/<name>/       plugin.yaml and executable (Human-installed)
~/.munsu/secrets/<plugin>/     each plugin's secrets, 0700
~/.munsu/harnesses/, layouts/  user adapter files and layouts
~/.munsu/prompts/              user prompt files that config prompts adds to roles (§3)
~/.munsu/verified.yaml         live passes (§7 Verification)
~/.munsu/edits/                refused whole-file edits, kept until removed (§10 `config`)
~/.munsu/watch.*               lock, pid, log, beat (identity, service, readiness, executable), needs (§6 Watcher, §8)
~/.munsu/verify/, verify.lock  harness verify's task, trees and scratch repo (§7); its lock
~/.munsu/t/<8hex>/             seat TMPDIRs (short: some OSes cap socket paths at 104 B)
~/.munsu/tmux.sock             the tmux seat server's socket (§8)
~/.munsu/cache/, trees/        per-seat caches; git-worktree and clone trees (direct uses the primary)
~/.munsu/tasks/<id>/           task.yaml, layout.yaml, brief.md, round, status/<plugin>, start.lock
  seats/<s>/                   watcher-owned: seat.yaml, ident, last.txt, screen.txt, exit,
                               transcript, hold, brief.md, verdict, handin/, retry/, req/,
                               answered/, inbox/, files/, held/, released/
  seats/<s>/cfg/, rw/, work/   seat-writable: munsu's assets and omp sessions; outbox/ ack/ req/
                               done busy status; an access: none cwd
  seats/lead/                  the lead's outbox/, inbox/, ack/, and rung/, the ring's claims
```

**Task entries.** A task is a name in `tasks/` without a leading dot that is a real dir, not a
link, holding `task.yaml`. Every reader of `tasks/` skips any other entry. A dir without
`task.yaml` whose flock a start holds is a task being made; any other entry is a stray, which
`doctor` reports and munsu never removes.

**Writes.** Each task has one writer at a time, under its flock.
- The watcher re-checks that the id still holds the task it loaded, by uuid, so a racing `stop`
  wins and a later task at the id is left alone.
- Ancestor flocks are taken before descendant ones. Inbox links take no flock.
- Whole files go through tmp, fsync and rename.

**Process identity.** munsu records each seat's pid, start time and harness program. `Alive`
and `Kill` compare all three; the program rule matches the recorded program against the
command's first token, or its second when an interpreter runs a script, so it holds across
`exec`. A mismatch reads as dead and is never signalled: its pane stays open, with a warning
naming it, and a host error reads as unknown. The one exception is a pid that keeps its start
time but runs another program, as after an `exec`, while it is still the root process of the
seat's own pane: it is the seat's process, reported as running another program, never as an
exit, since the adapter's `command` must stay the program in the pane. The watcher that finds
it leaves its pane open; what ends the seat on purpose (`restart`, `start` resuming it, `stop`,
a round's close, verify teardown) closes it through the seat's kill, as it closes a live seat.
Once no pane holds that pid, it runs on in the seat's tree outside munsu's sight and is never
signalled: the seat's next step and `doctor` name it as the process to end before the seat
restarts, and what ends the seat on purpose warns of it.
- A seat's kill ends what the seat started. While the identity proves the seat, munsu records
  the pid, start time and command name of each process in the seat's process group, never its
  arguments. It closes the pane, gives the group a bounded grace to exit on the hangup, then
  ends the group while the seat's identity, or a recorded process that kept its start time and
  is still in the group, proves it, and ends each recorded process that kept its start time
  and name. A seat that exits within the grace is never signalled; a failed close or process
  table read signals nothing.

**Screens.** A seat's screen is its pane's visible screen, never its scrollback, where a
harness's cleared screen goes: markers match it (§7), notices carry it, and the watcher keeps
the last one it read in `screen.txt` for an exit whose pane is gone. A seat's capture is up to
200 lines of its scrollback with the screen at the bottom, which `last.txt` keeps (§8 herdr
screen). While the seat runs, the watcher rewrites both files whenever the pane changes, so
they do not mean it exited; the process that kills a seat (`stop`, `restart`, a round's
close, the watcher) first saves its capture to `last.txt`, and the watcher does on exit. Both
belong to the run that wrote them: a respawn (`restart`, `start` resuming a dead seat) starts
the seat with neither, and on tmux the earlier run's history stays in `transcript`.
A tmux pane sets its own `remain-on-exit` before it execs the seat, so the `exit` notice
carries the harness's last screen and the Human's tmux config applies everywhere else; the
watcher closes the dead pane after the notice, unless it cannot keep the exit's reason in
`seats/<s>/exit`, so a later read gives the same reason. herdr closes a pane with its process,
so a herdr `exit` notice carries no screen (W-40). A rex block is kept open after its program
exits, as a tmux pane is, so its `exit` notice carries the last screen and the watcher closes
it after the notice under the same rule.

**Transcript.** A tmux seat's pane pipes its output into `transcript` through
`/usr/bin/head -c` with only the munsu-chosen path, quoted, so each spawn appends at most
64 MiB and a chatty seat cannot fill the disk. The file is never trimmed and moves with the
task to `tasks/.done`. `head` buffers, so a live seat's transcript may lag by a few KiB.
`ls --transcript` prints its last MiB stripped of control bytes, since a raw `cat` would
replay seat-written escape sequences into the Human's terminal; it refuses without a seat or
a regular transcript file (R-36). herdr and rex keep no transcript.

**Recovery.** `munsu start <id>` resumes under the flock. A standing task resumes its own
seats first, then its live descendants depth-first.
1. The seat set comes from the layout, `round` and the dynamic seats. Readers of ended
   rounds, and `attention_required` seats, wait for `restart`.
2. Alive seats are left alone, and an unknown seat refuses the respawn (R-35).
3. Each tree is adopted through its recorded provider's `Inspect`, then checked with
   `rev-parse HEAD` and `fsck --connectivity-only`. `access: none` seats skip this step.
4. Lock files older than boot are removed.
5. Dead seats respawn. A captain's restart line tells it to run `munsu ls` first.
6. The watcher re-delivers `stop` apply events with no terminal result (§9) on the first pass
   whose `config.yaml` loads, before that pass's file pass (§10 *A config.yaml that does not
   load*). On the first pass that takes a task's flock, before that pass consumes the task's
   requests, it handles the task's leftover files and tallies its open round again, so a crash
   between a verdict and its tally does not leave the round open; that pass also re-delivers
   the task's `done` events with no terminal result.

## 6. Spawning, messaging and wakes

**One spawn path.** Every host runs the constant `munsu exec-seat <task> <seat>`: tmux with
`new-window`, herdr by typing `exec munsu exec-seat …` into a new pane, rex as the new block's
own program with no shell (`--shell=none`), kept open when it exits; such a block gets the Rex
server's env, not the caller's, so rex runs munsu by the absolute path the caller resolves, and a
rex seat's `PATH`, and with it the harness it finds, comes from the Rex server. Nothing that
depends on the seat is ever typed. The hidden `exec-seat`:
1. builds the env from an allowlist:
   - `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TERM`, `LANG`, `LC_*` and `TZ`;
   - munsu's variables, and a per-seat dir for each `cache_env` name. With `GOMODCACHE`, the
     seat also gets `GOPROXY=file://<Human's GOMODCACHE>/cache/download,<Human's GOPROXY>`
     and `-modcacherw`; a missing private module fails closed;
   - the adapter's `env`, `env_pass` and isolate env. `env_pass` reads the pane server's env, so a
     tmux seat server the service's watcher started first passes its seats none;
   - after those, so munsu's value wins, `TMUX_TMPDIR` set to the seat's TMPDIR,
     `HERDR_SOCKET_PATH` to `<TMPDIR>/herdr.sock`, where no server runs, `REX_SERVER` and
     `REX_HOME` to `unix:///dev/null/rex.sock` and `REX_RUNTIME_DIR` to `/dev/null/rex`, where
     none can listen. rex falls back from an unreachable `REX_SERVER` to the server under its
     runtime dir, and `rex hosts` always asks that server too, so all three are needed: a seat's
     own tmux, herdr or rex call finds none instead of the Human's. A rex call starts a missing
     server through launchd unless told not to, and no env turns that off; under `/dev/null/rex`
     it names `unix:///dev/null/rex/server.sock`, where no server can listen, and a start fails at
     its startup lock, since `/dev/null` takes no dir, before any launchd step, so the runtime dir
     also keeps a seat's rex away from launchd;
   - `GIT_CONFIG_NOSYSTEM=1`, with `GIT_CONFIG_GLOBAL` pointing at a munsu-made gitconfig
     that carries the Human's identity and aliases, with `credential.helper` reset;
   - for a writer, the git author and committer set to its own identity,
     `munsu <id>/<seat>` and `<seat>@<id>.munsu.invalid`. git's env beats every config, the
     repo's own included, so the hand-in check (§3) can tell the seats' commits apart.

   Everything else is dropped, including harness markers such as `CLAUDECODE`.
2. writes `ident`;
3. execs.

The spawner checks `ident` against the host's pane pid. A seat whose process has already
exited by then is not a spawn failure: the watcher reports it as an exit.

**Messages.** `munsu send <to> <text|->` writes into `rw/outbox/`. A caller without
`MUNSU_SEAT` is the lead. The watcher checks the route, then `link(2)`s the message into the
recipient's own `inbox/`. Notices are messages from `munsu`, and their key makes the link
once-only. A key is the kind, the task id, the task's uuid and its parts, joined by `_`, so the
notices and acks a parent seat keeps from a stopped child never stand in for those of a later
task with the same id.
- `send` refuses a text that is empty after trimming whitespace, except with `--dry-run`, and
  one over 256 KiB, `--dry-run` included, reading stdin only one byte past the cap (R-38).
- A seat's `seat.yaml`, holding its role, records it before it runs: `start` records every
  writer and `access: none` seat before any seat spawns, a round records its readers when it
  opens, and `spawn` records a dynamic seat. Mail to a recorded seat waits in its inbox and is
  rung once the seat runs; a seat that then fails to spawn keeps its record and its mail for the
  resume that respawns it.
- `send`, `--dry-run` included, and the watcher refuse a seat other than `lead` that its task
  has not recorded, one with no `seat.yaml`; the watcher logs it once, removes the file and
  makes no seat dir. A dynamic seat whose spawn failed before its record, and a reader of a
  round not open yet, are refused the same way. A reader of an ended round has a seat, so it is
  accepted, and `send` takes a bare seat name that has one as it takes the qualified form
  (R-39).
- `send`, `--dry-run` included, refuses a retired seat and queues nothing. Mail queued before
  the retire is still routed, and escalates as undelivered (R-39, W-110).
- munsu writes no notice of its own into a reader of an ended round; a message the lead sends
  one is still accepted.
- A name that is no seat of the layout is refused (R-26, W-97).
- A busy seat's mail waits for its turn to end, except in a claude turn that another Stop
  hook keeps going, or the turn a line queued in it then starts (§2 Accepted exposures).
  `send --steer` adds a `steer: yes` header line,
  kept on delivery, so its doorbell may ring during a running turn (§6 Re-ring ladder); only the
  doorbell is typed, never the body (W-133). `send --steer` to the root task's `lead`,
  `--dry-run` included, is refused and names the same send without `--steer`: the lead pane's
  ring needs an idle, empty composer, which no running turn gives (R-101, W-134).

**Doorbell and ack.** The watcher types one constant line into the pane:
`: munsu message waiting, run munsu inbox`, then Enter. It contains no `;` and carries no
body.
- `munsu inbox` prints the caller's messages and acks each one. A message is delivered only
  once its ack exists. The lead's body, and a child's parent seat's in that child, is framed as
  the reader's lead's direction, with any text it quotes still data. Every other body a seat
  wrote is framed as seat-authored data. A munsu notice carries munsu's own frame. Every body is
  stripped of control bytes and capped at 2 KiB plus the file path.
- The lead pane's ring (§6 Ring guards) claims each unacked lead message once, by creating its
  name exclusively in the box's `rung/` dir before any key, so a crash loses a ring and never
  doubles one. A claim is not an ack: `inbox`, the ladder and `undelivered` read only `ack/`.
- An ack is a claim. A reader takes a message's preview, then creates its ack exclusively, and
  only the reader that created the ack prints the message unacked, so concurrent `inbox`,
  `--wait` and `start` waits print a message unacked once, and a `--wait` that claimed nothing
  keeps waiting. A crash between the claim and the print loses that print: the message stays
  acked (W-98).
- `munsu inbox --wait` polls the inbox dirs once a second and the records that say whether the task
  still runs; a lead's wait on an id reads only the task it found there first, by uuid, never a
  later task at the id, which the wait names when it ends. It types into no pane and rings nothing. It returns at once if an unacked
  message waits, else when one lands. A watcher that dies during a wait costs that wait its
  timeout. It exits 1
  if the task is stopped or gone, and 3 after `--timeout`, printing nothing on stdout (W-75).
  `--timeout` without `--wait` is refused before any message is read or acked (R-40). A negative
  `--timeout`, on `inbox --wait` or `start`, is refused before anything is read, acked, written
  or resumed (R-98).

**Re-ring ladder.**
- Unacked messages are rung again at 90s, three times. The ladder starts over when new mail
  lands and when the seat runs under a new generation, so a restart or resume rings the seat for
  the mail that waited once its ring guards pass.
- Then `undelivered` goes to the recipient's own task lead, up the tree to the root pane. It
  never goes back to the same seat, and at most once per seat per hour. Its key is the task
  id, the seat, the seat's generation and the first 12 hex digits of the sha256 of the sorted
  names of the unacked mail, so a restarted watcher links the same key and runs no `notice`
  hook again, and new mail gives a new key (W-98).
- The lead's ladder is `Notify` alone and never escalates. Its pane's ring (§6 Ring guards) is
  never rung again for a message it claimed; the ladder runs beside it unchanged.
- A busy hold escalates after `silent_after`. A ladder's first ring passes the busy hold when
  the mail new to that ladder holds a `--steer` message, or the ladder it replaced steered and
  neither rang nor escalated, and its `--steer` message is still unacked; its re-rings keep it,
  and every ring guard stays.
- A dead endpoint escalates at once. A dead pane gives the reason its `exit` notice gives: its
  pane is gone; else its process runs another program (§5 Process identity); else the seat
  exited on its own, the host having kept its pane. The watcher keeps
  that reason with the seat's generation, so a restarted watcher gives the same one after it
  closed the kept pane. The `undelivered` notice says what becomes of the mail by `restart`'s
  rules: rung once a restart revives the seat, else named to the lead once the seat ends, with
  the step that is runnable instead. Only a pane lead gets `Notify`.
- A seat that ended, retired or a reader of an ended round, escalates at once and past the
  hourly cap, naming the sent mail it never read and counting munsu's notices, whose keys may
  carry a seat's text. Its key adds `end`, so an earlier escalation of the same mail does not
  hide it; each generation and set of unread mail is told once.
- In a reader of an ended round only mail the lead sent, named by a uuid, is rung, escalated
  and counted: what munsu wrote there while its round was open is not waiting for it.

**Ring guards.** No seat pane is rung before its first hook state or ready marker, while an
attention marker shows, a `needs_input` dialog's included (W-127), or its seat's code is set, or
while its seat is on hold (below).

A lead has no hook state, so its pane's ring rests on its host's own agent state and on proof
read off its screen, and anything unproven types nothing (W-136, W-141). Only herdr reads both
(§8 Lead ring); a tmux or rex lead gets `Notify` alone (W-139). The watcher reads a lead pane
at most once a pass, only while a task it leads has unclaimed mail, and rings it at most once a
pass, for the mail of every live root task led from it, only while all of these hold:
- herdr reads the agent it recognizes there idle or done, and the pane unscrolled before and
  after its visible read (§8 Lead ring);
- the adapter of that agent's name proves the composer empty (§7 Composer), so a draft, a
  dialog, a turn running, ghost text and any screen it does not prove hold it;
- every read over at least 10s hashes the same; a read that differs starts the 10s over.

It then claims the mail (§6 Doorbell and ack) and types the doorbell and Enter as one
submission. A withheld ring is a guard, not a refusal. The lead pane is never scanned for
attention.

**Hold.** `munsu hold <id>/<seat>` puts a seat on hold so the Human can type in its pane, until
`hold --off`. A held seat's live pane is never rung, and its unacked mail waits without
climbing the ladder, which starts over when the hold ends. A held seat whose pane is dead, or
that is retired, is still a dead endpoint (W-45). A hold is set only by hand (W-58).

**Mail cap.** A seat may send 10 messages a minute. The watcher moves the rest into
`seats/<s>/held/`, neither delivered nor dropped, and the root pane lead gets one notice per
hold: a child's notice climbs past the parent seats, which cannot release. The Human delivers
them with `munsu release`, past the cap. The cap is fixed, the count restarts with the
watcher, and munsu's notices and the lead's messages are never capped (W-58).

`hold` and `release` are lead-only: in a seat they refuse. Both refuse a name that is not one of
the task's seats (R-41).

| Notice | When | To |
|---|---|---|
| `exit`, `attention`, `answered`, `silent` | a seat, reader or writer, exits on its own or loses its pane, hits a code, goes on past it, or goes quiet | lead |
| `spawned`, `started`, `managed`, `refused` | a seat request finishes | requester |
| `decide`, `stalled`, `council` | a round or council ends, but not a round a newer round supersedes (§3 Review round) | lead; hand-in seat on FAIL; root task's lead too on a child's PASS |
| `undelivered` | the ladder runs out | recipient's task lead, up the tree |
| `undelivered` | a retired seat's request is not acted on (§4 Seat requests); keyed by the request's uuid | the seat's task lead only |
| `undelivered` | a whole-task stop the watcher runs or relays, a council's end or a managed stop, ends a seat with mail it never read (§3 Stop) | the stopped task's lead; a root task's in its record's lead inbox |
| `spawn` | a reader of a new round, a seat spawned by request, or a seat of a managed `review` or `restart`, or a child started by request, did not start | lead; the requester's lead for a managed or start request |
| `close` | a managed `review` or `restart` hits a failure of its round other than a seat that did not start, such as an old reader that did not close; a hand-in's round cannot open, for any cause; the hand-in waits and is retried each pass | the requester's lead; the task's lead for a hand-in round |
| `held` | a seat's mail starts a hold over the mail cap | the root pane lead |
| `stopped` | a whole stop of a child task, other than one its parent seat requested, its parent's own stop or a council's end; it names who stopped it, the branches the stop deleted and its record | the parent seat |
| plugin kinds | a hook returns notices (§9) | task seats or lead, never a reader (R-53) |

A `spawn` notice names the seat, the cause stripped of control bytes, and the seat's `dead_step`,
keyed by task, seat and generation, so one attempt posts once. A reader that did not start is
marked absent by `review_timeout`, as any reader, unless the lead's step ends the round first. A
`close` notice is keyed by task, round and a hash of the cause, so one failure in one round posts
once. For a round that cannot open, the key is the task, round and sha, with each distinct refusal
posted once and any other failure once, so incidental detail such as a temp file name never posts
a new one.

Every `decide`, `stalled` and `council` notice to the lead states the tally on one line: each
verdict's count, N, and the thresholds the §3 majority rule applied. A notice over the 256 KiB
message cap is cut and says so.

The first time an `exit`, `attention`, `answered`, `silent`, `decide`, `stalled`, `council`,
`undelivered`, `held`, `spawn` or `close` notice is linked into the pane lead's inbox, the
watcher also runs the `notice` hook (§9), so a plugin can reach the Human away from the
terminal (W-58).

**Watcher.**
- Each home has one watcher, run as a user service of the OS user manager: launchd in the user's
  `gui` domain on macOS, systemd `--user` on Linux. The service is the uid and the home's
  canonical root; its registration lives under the user's home from the user database, never
  `$HOME`, and only `munsu service` writes, loads or removes it, never from a seat (R-95). The
  registration names munsu's absolute path and `watch`, and carries only `HOME`, the §8
  filtered `PATH`, the locale, `HERDR_SOCKET_PATH` and `REX_SERVER` when set and the service's
  name (W-120).
- `munsu watch` is its one entry point and runs in the foreground; munsu never starts or detaches
  it. With or without `--once`, it refuses in a seat before it runs, so it writes nothing,
  `watch.pid` included (R-42).
- It holds `watch.lock` and writes a beat. Without `--once`, one that finds the lock held waits
  for it and logs that once, so a standby takes over when the holder exits; with `--once` it runs
  no pass.
- It polls files every 1s, and panes and `tick` hooks every 30s.
- Done, tick and notice hooks, git fetch and gc, seat requests' actions and a council's retire
  run off the pass, at most four at once, each task's in the order they were queued, its notice
  hooks apart. The pass never waits on a task's flock: it routes and rings a task whose flock
  another holds and leaves the rest of it to a pass that finds the flock free (§5 Recovery 6),
  logging a task held through a pane poll once. So a request's action, a council's retire, a
  hook or git stalls no other task's routing; opening and ending a round, which spawn and kill
  its readers, still do. A task's `tick` hooks are skipped while its last call runs.
- A service's watcher logs to `watch.log`, and moves it to `watch.log.1` once it holds 1 MiB at a
  beat, replacing the one before.
- Each pass first reads `config.yaml`. When its bytes differ from the ones the watcher's view
  came from, the watcher parses them and replaces its config and plugin host; unchanged bytes
  keep the host and its exec-hash cache. A hook goroutine keeps the host it started with. A
  file that does not load makes the pass write only the beat, and is logged once per distinct
  error. It never falls back to the old view (W-98), and it starts on such a file (§10 *A
  config.yaml that does not load*).
- It never exits on an idle home and never checks its own binary: an upgrade is a new binary
  and `munsu service restart`. SIGTERM or SIGINT stops it after its pass and its jobs. A watcher
  still running 90s after it was told to stop is killed: by systemd on every stop, by launchd on
  a removal, and by `munsu service restart` through launchd when it has not exited within 95s.
  Stopping, restarting or removing the service never signals a seat, its pane server or its
  process group, so the seats outlive it.
- It is ready once it holds `watch.lock`, its beat's identity proves it under §5 Process
  identity, its first pass on a loaded `config.yaml` has ended, and its last beat is at most 90s
  old. `ls` and `doctor` judge it so and run no manager.
- `munsu service install` writes and loads the registration, and `restart` stops the running
  watcher and starts the next, or loads a registration the manager does not have, as it is. Each
  fails, naming `munsu service status`, when a manager call fails, other than restart's stop of
  a job whose watcher is already gone, or the new watcher is not ready within 30s; no other path
  starts a watcher (R-96).
- The registration is what install would write from the caller's env, so a shell with another
  env reads it as not current. `munsu service status` names what differs, and the herdr and Rex
  server on each side, and `install` names what it changed. `restart` never rewrites the
  registration, so munsu names it wherever a registered home's watcher is not ready, except
  that status names install, and what differs, where that watcher is not stale and the
  registration differs in more than a dropped server. For a ready watcher status names install
  where the registration differs. A difference that would only drop a server the registration
  has never names install: status names a shell with that server for a ready watcher, and
  restart for any other.
- `start`, `spawn`, `restart`, `review` and a dead seat's `attach` refuse while the home's
  watcher is not ready, before any pane opens, naming `munsu service restart` for one beside the
  home's registration file, the stop of its pid and then `munsu service install` for a stale one
  with none, which holds `watch.lock` against the service's watcher, and `munsu service install`
  for any other with none. Help, status, config edits and mail still run, and mail waits for the
  watcher (R-97).

## 7. Harness adapter files

A harness is one YAML file, parsed with `KnownFields(true)`. The built-in files are claude,
pi, omp and codex, in `internal/harness/builtin/`. A user file overrides a built-in of the same
name. Every file needs a live pass on this machine before use.

**Argv** is `command`, the session flags, `approval`, `args`, the adapter's `model` and
`effort` keys when the role sets them (W-58), the role's `args`, `deny_tools`, `isolate.argv`
and `prompt_arg`. `deny_tools` and `isolate.argv` come after the role's `args`, so a flag a
role repeats is followed by theirs. omp merges repeated `--config` overlays in argv order, a
later file winning per key (read in omp's bundled `cli.js`), so a role's `--config` can undo
the approval overlay but not the deny or isolate overlays.

Placeholders are `{session}` (a UUID), `{cwd}`, `{prompt}`, `{cfg}` (the seat's `cfg/`),
`{model}`, `{effort}` and `{asset:f}`; assets are written into `cfg/`. A file with another
placeholder, an `{asset:f}` naming no asset, or a `{model}` or `{effort}` outside the key of
its name, does not load (R-11, W-135). A spawn whose role sets
a `model` or `effort` the adapter has no key for is refused (R-29). The floor is a fresh spawn
with the brief plus a restart line. `session_dir` is a path template that must hold a session
file before a resume. `models_cmd` (bounded at 5s) and `efforts` only feed suggestions;
validation enforces neither (W-83).

**Composer.** A lead has no hook state, so its herdr ring needs the composer proven empty
(§6 Ring guards). `composer.herdr_empty` lists a lead's composer lines when empty as herdr's
visible read with SGR gives them: whole lines in order that must be the last composer in the
bottom 12 lines. Each line is first trimmed of trailing space and trailing SGR. An entry equal
to `composer.border` stands for a line drawn only of it; an entry holding an escape sequence
matches the line read with SGR, after the trims, and any other the line's text after the trims.
herdr writes each styled run with its whole style after `\e[0m` and a run in the default style
with none, so each line reads as opening with `\e[0m`. Lines that end in a border line close
the composer, and only lines not drawn of the border may follow them; any others must end the
screen, so a draft's further lines or a picker below them hold the ring. `composer.busy` and
every attention marker hold the ring wherever they show on the screen. The markers come from
captures of each harness's screens: a running turn is a `composer.busy` hold and each dialog the
harness shows a `needs_input` marker (§7 Attention codes); pi's defaults have no approval gate,
so no pi dialog exists to hold. An adapter without
`composer.herdr_empty`, codex's included, proves nothing (W-141).

**Isolation.** `isolate` makes a harness ignore project-local config. It always applies to
readers and `access: none` seats, and to writers unless `project_config: true`. Its `plant`
asset seeds project hooks, MCP servers, extensions and tools, the things that run code, and
the live pass proves none of them run. Skills, rules and Claude's project prompt files are
content a model may read; the live pass cannot prove them inert, so they are an accepted
exposure (§2; W-42, W-43).

**Attention codes** come from a closed set: `trust_gate`, `hook_trust_gate`, `update_gate`,
`login_required`, `mcp_gate`, `bypass_consent_gate`, `resume_menu`, `session_not_found`,
`model_unavailable`, `usage_limit` (W-58) and `needs_input` (W-127).
- Markers match only in the bottom 12 lines of the screen (§5 Screens). A marker of several
  lines matches when its lines show there in order. They match from spawn through the first
  poll that sees a hook state, ready match or ack, which still matches its own screen, and once
  more at exit (W-35). `usage_limit` and `needs_input` are the exceptions. A spent quota shows
  mid-session, and a resumed seat redraws an old one, so its markers match on any pane poll
  whose hook state is a turn's end of this generation, `done` or `failed`, and on no other poll,
  the start window and exit included (W-58).
- `usage_limit` markers are a harness's own terminal limit lines, never a notice after which
  it goes on, such as claude's fast-limit notice, nor a rate limit it retries.
- `needs_input` is a dialog that waits for a person, which a `needs_input` marker shows. It
  shows on any pane poll whose bottom 12 lines show one, in or past the window, and never at
  exit; a code whose marker shows wins over it, and it holds rings (§6 Ring guards). A reader
  that shows it goes absent like any other code (§3 Review round), though a reader, always
  isolated, loads no MCP server to raise an elicitation (W-127).
- Every code is `attention_required`: the lead gets the evidence, and the Human answers it in
  the seat's pane through `attach`. munsu never restarts a seat on its own: an exit within 30s
  gets the `exit` notice at once (W-30), and `session_not_found` is reported like any other code
  (W-31). `restart` is for a seat that exited, a code its pane cannot answer, or a wanted
  relaunch.
- A live writer's code stays watched, for an exit and a later code. It clears on a pane poll
  that shows no code's marker in the bottom 12 lines, nor `needs_input`, whatever the window,
  once the latest hook state the seat has written since the code was set is of its generation
  and not `failed`, or it has written an ack since, so the turn's end that set `usage_limit`
  never clears it. The lead is told once per code set and under `answered` once it clears. A
  code munsu cannot record in `seat.yaml` is told once per generation and code and retried each
  poll. A writer that exits with no code on its screen loses its code and gets `exit`. A
  reader's code stays: its absence is final (§3 Review round) (W-98).
- munsu never sends bare keys. Modals are disabled in config; a dialog that remains is a
  `needs_input` marker (§2 Accepted exposures).

**Busy state.** Hooks write `rw/busy` as `gen=<MUNSU_GEN> state=busy|idle|done|failed`:
`idle` at session start, `busy` when a turn starts, `done` when it ends, which reads as idle.
munsu's Stop hook writes `done` even when another Stop hook keeps claude's turn going.
claude's `UserPromptSubmit` writes `busy` when a line is typed, even one it queues, and a line
queued during the Stop hooks runs as a turn of its own after that `done`, which reads idle
(§2 Accepted exposures). A
foreign `gen`, or missing data, reads as unknown, and unknown is never idle. Distinctive
`ready:` markers are the fallback. claude runs `StopFailure`, not `Stop`, on a turn an API
error ended, such as a spent quota; its hook writes `failed`, which reads as unknown (W-58).
An MCP elicitation dialog leaves the state as it was, `busy` inside a tool call or `done` between
turns: the dialog is a `needs_input` marker (§7 Attention codes). Once it is answered, declined or
cancelled, claude's `Notification` hook writes the latest state again, unchanged, so the code can
clear (W-98). An elicitation needs an MCP server, which loads only for a writer with
`project_config: true`: an isolated seat gets munsu's empty MCP config (§7 Isolation) (W-127).

**Verification.**
- `start` refuses a version below `min_version`, or a harness with no live pass (R-43). A pass at
  another version only warns.
- A pass covers a role's provider and spawn fingerprint: the first 12 hex digits of a sha256
  over the role's `args` and the adapter keys that shape the spawned process: `command`,
  `version_cmd`, `session_new`, `session_resume`, `prompt_arg`, `args`, `approval`,
  `deny_tools`, `isolate` (`argv`, `plant`, `env`), `env` and `env_pass`, maps in key order.
  `start` accepts only a pass whose fingerprint matches, so an edit to any of them needs a new
  pass; the role's `model` and `effort` and the adapter's other keys are not part of it. The
  fingerprint covers the argv and env, not the content of a file they name (R-44, W-128).
- `munsu harness verify <name>` runs the adapter in a scratch repo, once per provider and
  spawn fingerprint of the roles that run it in the layout `--layout` names,
  default the project's layout, after §4 Config roles, with that role's `args`, `model` and
  `effort`, and refuses when no role runs it (R-47). A role with no harness runs every adapter,
  since any lead's harness may run it.
- A pass runs in fixed paths, so the Human answers a folder trust prompt once per path: the task
  in `~/.munsu/verify/task`, the scratch repo, which is a `direct` writer's cwd, in
  `~/.munsu/verify/repo`, and every other seat's tree in `~/.munsu/verify/trees/<seat>`, named
  by its layout seat, never by the random task id. A worktree plugin gets that path as `dest`;
  a plugin tree must lie under the task's trees dir (§8 Containment), and its seat's cwd stays
  fixed only if the plugin keeps it at `dest`.
- A run first ends the seats an interrupted run left there, through the identity-checked kill,
  and refuses, naming the pid, a seat whose identity it cannot read. It refuses an earlier run
  it cannot read, reach or tear down: a `task.yaml` that holds no verify id or does not parse,
  a task that does not load, a pane host that is not installed, since its server may still
  hold live panes, or a failed kill, tree release or branch delete. Teardown, a failed pass's
  included, ends what each seat started (§5 Process identity), so what a seat that ignored its
  pane's hangup left running cannot block the next run.
  That refusal, and a run's own failed teardown, names the earlier seats' pids it can read, and
  munsu keeps the verify dir. A `seat.yaml` path it cannot prove contained (§8 Containment) is
  refused before any kill. Otherwise it removes `~/.munsu/verify` whole, refusing it when it is
  a symlink and never following a symlink inside it, and teardown removes it again. A run holds
  `~/.munsu/verify.lock`, outside `verify/`, and a second `harness verify` refuses while it is
  held. Every command that loads a task, `munsu inbox` in a seat included, refuses one whose
  `task.yaml` holds another id, so a seat left from an earlier run cannot act on the next run's
  task (R-45, R-46).
- Every pass is isolated, so a trusted fixed path leaves the plant check meaningful: claude's
  `isolate` keeps the plant's project settings and `.mcp.json` from loading, pi and omp rest on
  their own `isolate` flags, and codex has no plant.
- `start` accepts that isolated pass for a `project_config: true` writer, which runs without
  `isolate`: an accepted exposure (§2; W-48).
- A pass needs four things:
  1. the seat spawns;
  2. the seat reaches idle without an attention code; a `trust_gate` waits, within the same
     bound, for the Human to answer it at the seat (W-39);
  3. after a ring, it runs `munsu inbox`, touches a file and replies;
  4. no planted file runs.
- A failed idle or ring check carries the bottom 12 lines of the seat's screen; a failure the
  harness prints there is the user's to fix in that harness's own config.
- Every screen munsu passes on, in a check or a notice, has key-like strings redacted: a value
  after a key label that is quoted, mixes letters and digits in 6 or more characters, or runs
  16 or more; the value after a key flag, Bearer or Basic; a known key prefix with a digit in
  its body; JWTs; and opaque runs of 40 or more letters and digits other than a git sha. A
  status word or a number after a label stays (W-77).

**omp.**
- A seat's resume is refused, before omp runs, when its own session dir is missing or holds no
  session file: `--continue` would start an empty session and drop the seat's history silently
  (R-48).
- omp cannot be isolated from the repo: project plugins (W-25), language servers (W-32) and
  project settings (W-33) load anyway; these are §2's accepted exposures, and `isolate` stops
  only extensions, hooks, MCP, rules and tools.
- Its attention codes are `usage_limit` (W-58) and `needs_input`, the lines of its approval and
  `cfg://` dialogs (W-143): with `--continue` omp never prints
  its session errors, and a broad marker would match other errors and restart the seat fresh
  (W-28).
- Every omp seat queues a message typed mid-turn until its running tools end, so a steer
  doorbell (§6 Re-ring ladder) never cuts short or backgrounds a working tool; omp still ends its
  pure waits early. The Human's own Enter with text in an attached omp seat waits the same way;
  a lone Enter while a message is queued, like Esc, aborts the running tool. A role's own
  `--config` comes later in argv and can set it back (W-133).
- Its `approval` adds munsu's overlay, which clears restricted folders, turns off the consent and
  confirm prompts omp raises on its own, and makes a `cfg://` change decline itself unanswered.
  The Human's tool approval policies and bash patterns stay as they set them, so a deny refuses
  and a prompt asks (W-143, W-145).

**Harness config.** munsu prepares, copies and links nothing of a harness: it calls the
harness CLI, which reads the Human's own config from its default place (the env allowlist
drops variables that move it), and adds only its own assets as flags. It never logs a harness
in or handles its auth. A failing command is reported: an exit sends the lead the `exit`
notice, and a screen that waits on the Human is `attention_required` (W-34, W-27). munsu never
skips claude's folder trust prompt, by flag, env or config write: every claude seat in an
untrusted folder stops at it, the lead gets `trust_gate`, and the Human answers it (W-38).

**codex** ships a file without a live pass, so `start` refuses it until the Human takes one
(W-58). It has no `isolate`, so it never runs a reader (§4 Validation). It takes no preset
session id, so every codex spawn, a resume included, is the floor. It reports no turn start
once hooks are off, so a seat reads idle through its turn: a ring may land mid-turn, and a hung
turn is never `silent`.

## 8. Pane hosts and worktree providers

**Pane interface.** A host implements `Host` in `internal/pane`. Every call resolves the tag to
a pane id first and, but `Attach`'s terminal hand-over, has 10 seconds to answer, or fails
(W-85). On herdr and rex a seat's tag resolves only to the pane under it whose process has the
seat's ident pid, or, before the seat writes one, the pid of the pane its spawn made; another
pane under the tag is never the seat's, and with none the seat has no pane. A rex block kept
open after its program exited has no process, so a dead block under the tag in munsu's session
is the seat's dead pane; a spawn closes it first. `Kill` is identity-checked (§5 Process
identity) and closes the pane.

| Host | Seats | Tag | Lead | Attach |
|---|---|---|---|---|
| tmux | private socket `~/.munsu/tmux.sock` (`tmux -S`), one window per seat | `@munsu_seat` | `$TMUX_PANE` (`@munsu_lead`) | `select-window`, `attach` |
| herdr | the recorded munsu workspace, one tab per seat (`tab create`, `pane run`) | pane label, never the title | `$HERDR_PANE_ID` | `tab focus` |
| rex | the recorded munsu session on the pinned Rex server, one window per seat (`rex run --shell=none --keep-open`) | block label, never the title | `$REX_BLOCK` | `focus`, `session.select` |

tmux must be 3.3 or later, for `remain-on-exit-format` (§5); munsu does not check the version,
and on an older tmux every seat fails at spawn with no `ident` (W-41).

- **Choosing a host.** `init` picks rex in a Rex terminal (`$REX_BLOCK` set), else herdr when it
  is present, else tmux. `doctor` and `start` refuse a missing host binary (R-50), and a rex host
  with no `REX_SERVER`, which never falls back to Rex's default server (R-102).
- **tmux socket.** Each home's seat server listens only on the socket in that home, so two homes
  share no seat server, tag or cleanup; a home whose socket path is over the OS's Unix socket
  path limit has no tmux host, refused before any pane is created and never replaced by a
  shared socket (R-94).
- **From a seat.** With `MUNSU_SEAT` set, munsu builds no pane host: a call that needs one refuses,
  `attach` and `harness verify` before any write; `ls` and `doctor`'s stuck-state checks read their
  panes as unknown or skip them, and `doctor`'s install check, which looks only for the binary,
  at the tmux socket path's length and at `REX_SERVER`, and reaches no pane server, still runs
  (R-49).
- **herdr workspace, rex session.** munsu records the workspace it creates on each herdr
  server, keyed by `HERDR_SOCKET_PATH`, in `~/.munsu/herdr.yaml`, and the session it creates on
  each Rex server, keyed by `REX_SERVER`, in `~/.munsu/rex.yaml`, and puts seats only there.
  Anyone can label a workspace or session, so one labelled `munsu` without the record is never
  used or touched. The watcher reaches only the herdr or Rex server its service was installed
  with, and no rex call starts a Rex server. A record that does not parse refuses every seat
  call (R-51), since it cannot say which workspace or session is munsu's. Only a spawn writes a
  record, under `~/.munsu/spawn.lock`, so the record is safe only while spawns stay serialized
  under that lock.
- **herdr sidebar.** On herdr the watcher shows each seat's status or attention code beside
  its pane, and the count of seats that need the Human beside the workspace (W-54).
- **herdr screen.** No herdr read gives scrollback with a known viewport boundary, so munsu reads
  only the viewport, and a herdr seat's `last.txt` holds its screen alone. herdr reads the
  viewport a Human has scrolled, so while they are scrolled up in a seat's herdr pane, its screen
  (§5 Screens) is what they see.
- **rex screen.** Rex's text read drops the screen's trailing blank rows, so munsu reads the vt
  form, which keeps every row, and takes its last `rows` rows as the screen; a row holding an
  escape munsu does not know fails the read rather than misplace text. A rex seat's `last.txt`
  holds scrollback with the screen at the bottom.
- **Lead ring.** tmux reads no agent state, so a tmux lead gets `Notify` alone. herdr reads the
  agent it recognizes in the lead's pane with `agent get`, by its own detection, and holds unless
  it reads that agent idle or done; a pane where it recognizes none holds. herdr shows no keys.
  herdr then reads the pane's scroll offset, its visible screen with SGR and no cursor, and the
  offset again, and holds unless both offsets read 0, since a viewer's scroll moves what the
  visible screen shows; the adapter that agent names must prove the composer empty (§7
  Composer). It types through `agent prompt`, which writes the doorbell and Enter as one
  submission and refuses a blocked agent before any byte; a refusal types nothing, and no send is
  retried, since herdr says a timeout does not prove nothing was delivered. At the send herdr
  re-checks only the pane id and, through `agent prompt`, that the agent is not blocked, so a key
  in the moment after the last read still passes it. Idle and done say nothing of a draft: `agent
  prompt` sends one with the doorbell, so only the screen proves the composer empty. In herdr's
  words, idle and done do not guarantee "that an unfamiliar approval dialog was recognized or
  that a retained agent is in the foreground". With prompt suggestions on, a fresh claude shows a
  dim placeholder in its composer until its first turn, so a fresh claude lead gets only
  `Notify` before its first turn (W-136, W-141). A rex lead gets `Notify` alone and reads its
  mail with `munsu inbox` (W-139). On rex `Notify` posts a desktop notification, never a byte to
  the lead's block (W-140).
- **herdr tabs.** Each seat runs alone in its own tab, at the workspace's full width, so its
  screen lines draw as the harness prints them. Closing a seat's pane closes its tab.
- **herdr restart.** herdr never gives a new pane a closed pane's id, but a server restart ends
  every seat and restores each pane under its id and label with a new shell. That pane is not
  the seat's, so the seat reads dead, and a restart spawns it in a new tab under the same label.
  munsu never touches the old pane. munsu records no pane id, so it cannot see that a restart
  made a pane; it reports only what it sees: closing the seat's pane (restart, retire, stop)
  warns of each pane under the seat's tag that the seat's ident does not prove, and doctor
  reports each one (a live seat's once it records an ident), as left open and not the seat's
  process, with the line to focus it so the Human can close it by hand.
- **herdr live check.** It verifies that the recorded program is the harness, that labels
  resist OSC output, that a closed pane's id is never given to a new pane, and that after a
  server restart the restarted seat, not the pane herdr restored, is read and rung.
- **rex live check.** It verifies that labels resist OSC title writes, that `Alive` and `Kill`
  accept only the recorded program and `Kill` closes the block, that a closed block's id never
  resolves again, that a session labelled `munsu` without the record is never used, that a kept
  dead block reads its last screen, and that the screen read is the block's `rows` lines.
- **Out of scope:** zellij, cmux and orca, which lack per-pane tags.

**Worktree provider interface:** `Acquire`, `Release` and `Inspect` (the path, git dir and
common dir). Adopting a tree is `Inspect` plus the core's `rev-parse` and `fsck`. The core
ships three providers, and plugins add more through the `worktree` hook. A writer gets the
role's `worktree:`, else the project's, else `defaults.worktree`, else `direct`. Readers use
only `clone` or `git-worktree`.

| Provider | Acquire | Notes |
|---|---|---|
| `direct` (writer default) | nothing: the tree is the primary itself | Release does nothing; writers share the primary's branch (§4 Branches) |
| `git-worktree` (reader default) | `git worktree add` | shares the primary's common dir, so a harness that keys folder trust to the repo root reads the primary's |
| `clone` (opt-in) | `git clone --shared --no-checkout` (never hardlinked), then munsu checks out the round sha | reads the primary through alternates and writes only its own store. Writer branches reach the primary by a watcher fetch plus a tip check |

- munsu runs git as `git -c core.hooksPath=/dev/null -c core.fsmonitor=false`, without cache
  variables, and only in the primary, in writer trees, and in a reader tree it has just made
  and not yet handed to a seat.
- munsu and every plugin exec with `PATH` stripped of relative entries and of entries under a
  seat-writable root.
- Seats run with `gc.auto=0`, and the watcher runs `git gc --auto` in the primary.

**Containment.** Before munsu deletes, moves or renames a path it read from state (`seat.yaml`,
`task.yaml`, a listing of a seat-writable dir), or runs git on one, read-only calls included,
it proves the path: it must be absolute and clean (one with `..` or `.` refuses, since the
kernel walks `..` after a link), its parent's links are resolved, its leaf is never followed,
and the result must lie strictly inside the path's root; the root itself is not inside. munsu
then acts on the proven path, never the recorded string. A path that does not exist has
nothing to prove. Otherwise munsu refuses, naming the path, the root and the next step, and
deletes nothing. A tree given to git or a provider must not be a link; every removal or move
munsu makes itself, a `clone` release included, goes through `os.Root`, which unlinks a leaf
link and never leaves the root (R-52). A root must
be a real dir: when one is a link the refusal names the root, not `seat.yaml`, so `t/`,
`cache/` and `trees/<id>/` cannot be links, while the home and `trees/` can. The roots:
- a `git-worktree`, `clone` or plugin tree: the task's trees dir, `trees/<id>/` (for a harness
  verify, `verify/trees/`). A provider that returns a tree outside it refuses the spawn. A
  `git-worktree` or `clone` tree must be exactly `<seat>` there (R-52);
- the git dir an adopted tree reports, where stale lock files are removed (§5 Recovery 4):
  the tree itself, or the tree's own entry in the primary's common dir's `worktrees/`, whose
  `gitdir` file names the tree's `.git`;
- a TMPDIR: exactly `t/<8 hex>`; a seat cache: `cache/`; a `tasks/.done` dir in `gc`: `tasks/`;
- a seat's outbox, requests, hand-ins and held messages: that seat's dir, so an `rw/` dir the
  seat replaced with a link is refused and what it points at is never touched;
- the branch `stop` deletes or a hand-in fetches must be the seat's `munsu/<id>-<seat>`;
- the repo git runs in: the configured primary, whose common dir a `git-worktree` tree's must
  be, or for a harness verify `verify/repo`, which must be a real dir inside `verify/`. A
  `direct` tree is always the primary, whatever `seat.yaml` records.

## 9. Plugin protocol

A plugin is an external program plus a manifest, in the style of git hooks or kubectl
plugins.

```yaml
# ~/.munsu/plugins/acme-forge/plugin.yaml   (a third-party forge plugin)
name: acme-forge
version: 1
exec: acme-forge                  # inside the plugin dir
hooks: [start, done, tick, stop, doctor]
config: {repo: string}
platforms: [darwin, linux]
timeouts: {done: 60s}             # per hook, capped by the core
```

**Invocation.** munsu runs `<exec> hook <name>` (or `<exec> command <name> <args>`), never
through a shell.
- The cwd is the plugin's own dir. The primary's path is in the JSON.
- The env is an allowlist: the filtered `PATH` (§8), `HOME`, `USER`, `LANG`, `TZ`, the
  Human's `TMPDIR`, and `MUNSU_*`. No `GIT_*` passes through.
- It writes one JSON object to stdin: `v: 1`, the hook name, the event id, the typed context
  for that hook, and the plugin's config.
  - Shas are rev-parsed full hex. Ids, seats and branches are already validated.
  - Seat-authored text appears only under `seat_text`, which plugins pass by file, never in
    argv or a shell.
  - `git_argv` holds the core git prefix (§8).
  - A command names a live task by id. Its context is the task, its project, the primary,
    the base branch, the hand-in seat's branch when there is one, and the round rows (n,
    sha, outcome; an unended round reads open).
- It reads one JSON object from stdout: `ok` or `refuse` with a reason, plus hook-specific
  fields.
- Optional output fields: `notices`, `status` (`tick` only, one line of at most 200 bytes
  shown by `ls`), and `then: stop` (commands only). With `ok` it stops the task as a plain lead `stop`, never
  discarding; a refused stop keeps its own refusal.
- Each plugin runs in its own process group. Timeouts are declared per hook in the manifest
  and capped by the core: 30s by default, at most 60s for a hook and 10m for a command. A
  timeout kills the group, and so does a SIGINT, SIGTERM or SIGHUP to munsu before munsu ends.
- `worktree` runs under the task's flock (`verify.lock` in `harness verify`), a child's `start` under its parent's flock (§3 Start), and a seat
  request's retry of a pending `stop` apply under the requester's flocks (§4).
- A root task's `start`, `done`, `tick`, `notice`, a `stop` apply otherwise, and `doctor` run
  outside every task flock. munsu records a `done`, `tick` or `notice` result under the flock
  after the re-check of §5 Writes, and discards a result that lost to `stop`.
- A timeout or a non-zero exit is a per-call failure, handled by the hook's own rule: a
  fail-closed hook refuses that one call (R-88), `done` retries, and `tick` and `notice` fail
  open. It never quarantines.
- Malformed output, or output that violates the contract, is an integrity failure, which
  quarantines the plugin.
- Only the lead runs a plugin command. In a seat it is refused before munsu reads config or
  any plugin (R-89).

**Plugin rules.** Every plugin must uphold "a seat never plants what munsu runs" (§2):
- every git call uses `git_argv` (`core.hooksPath=/dev/null`, `core.fsmonitor=false`,
  `credential.helper=`);
- only rev-parsed shas go into git commands;
- secrets live only under `~/.munsu/secrets/<plugin>/`;
- notices are untrusted data. The core frames them, strips control bytes, caps each at 2 KiB,
  and delivers them only to the event's task seats or its lead, never to a reader (R-53). A
  notice whose `to` names neither a seat of the task's layout nor a seat `munsu spawn` added,
  or names a spawned seat since retired, is refused, never moved to the lead (R-93). Each
  event delivers its notices once, and a `tick`, which repeats, its same text once per task; the
  watcher logs a refusal once per plugin, task, hook (and a `worktree` hook's op), `to` and
  reason. A command's notices are printed to the lead who ran it, never delivered to an inbox.

**Hooks:**

| Hook | Called | Output | On error | Several plugins |
|---|---|---|---|---|
| `start` | on task creation only, never on resume | ok or refuse, notices | fail closed | all run; any refusal refuses |
| `done` | hand-in seat's hand-in, before the round | ok, refuse, or retry, notices | fail closed; `retry` backs off | all run in order; first refusal stops |
| `tick` | every 30s per live task | notices, `status` | fail open, logged; never replayed | all run |
| `notice` | once per core notice of §6's notice-hook kinds linked into the pane lead's inbox, off the watcher loop; context: the task the notice is about, its project, the seat for `exit`, `attention`, `answered`, `silent`, `undelivered`, `held` and `spawn` (else empty; a `spawn` notice for a managed or start request is about another task's seat), kind, key, and the text under `seat_text` | ok; no notices | fail open, logged; never replayed | all run |
| `stop` | after local cleanup, with `discard` | ok or refuse, notices | pending-apply record | all run |
| `doctor` | `munsu doctor` and `plugin doctor` | checks, notices | reported | all run |
| `worktree` | `op: acquire\|release\|inspect` for the provider the plugin names | path, git dir, common dir, notices | fail closed | exactly one plugin per provider name |

**Events.** Each call carries the event id `<task uuid>/<hook>/<key>`. The key is:
- `done`: the hand-in request id;
- `stop`: `apply`, since a task stops once;
- `tick`: the tick time; `start`: `create`; `worktree`: `<seat>.<op>`; `notice`: the
  notice's key; commands: a fresh UUID.

The task uuid is minted at creation and survives resume, so a reused task id never repeats an
event id.
- munsu records only terminal results (`ok`, `refuse`) in the consumed request or task file.
  A `retry` or per-call failure is not recorded, and the call is re-asked with the same id.
- After a watcher restart, munsu re-delivers `done` and `stop` apply events with no terminal
  result. It never replays `tick`, `start`, `notice` or `doctor`. A command is never
  recorded, replayed or retried.
- Plugins need idempotent effects, not stored results. For example, a forge plugin's
  re-delivered `done` re-pushes the same sha and finds the PR it created.

**Snapshot.** `task.yaml` records the enabled plugin set at creation, and `seat.yaml` records
each tree's provider. `done`, `tick`, `stop` and `worktree` go to the snapshot even if a
plugin was disabled later, so disabling a worktree provider plugin never bricks `stop`.
`notice` reads live config, which the watcher re-reads each pass (§6 Watcher).
`ls` shows drift.

**Ordering.** Hooks run in the order of the global `plugins:` list, then the project's
enabled list. A plugin on both lists runs once, at its global position.
`munsu plugin disable <name> --project P` disables a global plugin for one project.

**Trust.**
- A plugin is trusted code. Only the Human installs one, in `~/.munsu/plugins/<name>/`, and
  its `exec` must be inside that dir (R-58). munsu
  never reads plugin or project config from a repo.
- Built-in plugin names are reserved, and a command name that collides with a core command or
  another enabled plugin's command is refused at enable (R-58).
- `munsu plugin enable <name> [--project P]` writes a pin into `config.yaml`: the sha256 of
  the manifest bytes and of the exec. Built-ins carry no pin: they are the binary.
- A built-in's manifest is embedded in the binary, and it runs as `munsu plugin-run <name>`
  plus the protocol args, with the munsu home as its cwd. `plugin enable` records it and
  clears its quarantine; for a plugin quarantined for a cause the new pin does not clear, such as a
  hook's malformed output, the command also prints the cause and says the next call quarantines
  it again unless the plugin is fixed first; a pin or manifest mismatch is cleared with no warning. `notify` is built in (`plugins/notify.md`); `treehouse` stays
  reserved until it is (W-58).
- Before each call munsu checks the pin, caching the hash by dev, inode, size, mtime and
  ctime. Only integrity failures **quarantine** the plugin: a pin or manifest mismatch, a
  missing exec, a platform mismatch, malformed output, or a violated contract. Every
  fail-closed hook and every command of a quarantined plugin refuses (R-59). `ls` and `doctor` name the cause, and
  the Human clears it with `plugin enable`.
- A view whose pin carries a quarantine reads `config.yaml` once before it refuses, and judges
  the pin there: a `plugin enable` that cleared it after the view was read lets the call run.
  A file that is missing or does not load keeps the view's pin, and the refusal writes nothing.
- A quarantine is written only while the pin in `config.yaml` is still the one the check
  judged, so a view older than the file never quarantines a plugin the Human has since
  enabled. A lost compare writes nothing and fails that call alone: `done` retries, a
  fail-closed hook refuses the call, and `tick` and `notice` fail open, each saying the plugin
  changed in `config.yaml` during the call and munsu asks again (W-98).
- Only a Human-recorded `munsu plugin disable` disables a plugin.
- The pin is drift detection, for example after a Homebrew upgrade, not a security boundary.
  A script plugin's interpreter and imports are not covered,
  so prefer single-file executables.

## 10. CLI and testing

Output is lipgloss on a TTY, every styled surface in one theme (W-81, W-92), and stable JSON
otherwise or with `--json`; the goldens and `--help` own its wording. Seat text is stripped of
control bytes in all output, and every refusal prints the next command to run. An unknown
subcommand of a command group is refused like an unknown flag, naming the group's `--help`; the
group alone prints its help (R-92). A command that
exits non-zero prints on stdout only what its entry requires of it (`check`'s and `doctor`'s
report, `start`'s result at exit 3, `harness verify`'s passes) or what really happened before
the error, and nothing when it refused before acting. Exit 3 means only that a wait timed
out. A plugin command runs as `munsu <name> <id>` on that task, from the plugins active for
its project (§9 Invocation); help and `skill` name no plugin's command. `exec-seat` and
`plugin-run` are hidden.

**Pickers and spinners.** On a TTY the lead may leave out the target of `attach`, `send`, `stop`,
`restart`, `review`, `hold`, `release` and `ls --transcript` and pick it; in a seat, with `--json`
or without a TTY the usage refusal stands (R-66). A lone `send` argument that resolves as an
address, or is a bare seat of several live tasks (picked from those), is the target, never the
text. Spinners draw on a TTY, never in JSON.

**A config.yaml that does not load**, being unreadable, undecodable or holding a bad value,
leaves `ls`, `doctor`, `inbox`, `send`, `status`, `done` and `watch` working with no config
and no plugin host: never an empty, default or cached config. `check`, `skill`, `help` and a
whole-file `config edit` need no config. Every other command refuses before it writes, and a
seat's request is not written; the set is closed, so a new command refuses by default (R-72).
`send`, `status`, `done` and `inbox` warn once on stderr and otherwise behave the same; `ls`
exits 0 and reads each plugin's state as `unknown`; `doctor` fails its `config` check and
skips the host, provider and plugin checks; `watch` starts (§6 Watcher).

### Commands owned by §3-§9

- **`start`** creates or resumes a task, or in a `can_start` seat requests a child (§3 Start,
  §4 Standing tasks and child tasks); `--dry-run` writes nothing and runs every check but the
  `start` hooks.
- **`spawn`** adds a worker seat (§4 Dynamic spawning).
- **`send`** sends a message, or with `--dry-run` explains its route (§6 Messages).
- **`inbox`** prints and acks the caller's messages, or waits for one (§6 Doorbell and ack).
- **`done`** hands in work or records a verdict (§3 Hand-in, Review round).
- **`status`** sets a seat's one-line progress (§3 Status).
- **`review`** opens a new round on the head (§3 Review round).
- **`stop`** retires a task or a seat, and **`gc`** removes old stopped tasks (§3 Stop).
- **`hold`** and **`release`** pause a seat's rings and deliver its held mail (§6 Hold).
- **`watch`** runs the watcher (§6 Watcher).
- **`service`** installs, restarts, removes and reports the home's watcher service (§6 Watcher).

### `init`

Records the config and a project: host, provider, layout and plugins; it is idempotent. It
refuses, before it writes anything: a `--project` not recorded outside a git repository; a
`--project` not recorded when the cwd repository is recorded under another name; a new project
whose name records another path; a `--layout` that names no built-in or user layout (R-65). It
registers no service; when the home has none registered it names `munsu service install`,
and says tasks start meanwhile when a watcher is ready.

### `restart`

Kills and respawns one seat, `--fresh` in a new harness session. `--harness` must be in the
role's list and meet the isolate rule (§4 Validation). It refuses a reader of an ended round or
an absent one (R-61).

### `ls`

The lead's and the Human's view of every task: its seats, review rounds and their reasons, plugins
and child tasks, and what waits on the Human; or one seat's capture, up to 200 lines of
scrollback and its screen as `last.txt` holds them (§5 Screens), read from the pane while the
seat is alive or, dead with no `last.txt` yet, while its pane is still open; or its transcript
(§5 Transcript).
It reads only and starts nothing, the watcher included, whose readiness it judges as `doctor` does;
`unknown` is not stopped (W-97). A task is `done` when no seat is alive or unknown, no child
task is live, and its latest round has an outcome. Every dead or retired seat carries a runnable
next step; a reader of an ended round is `ended`, with none, and a seat that never ran is
`starting`, with none, only while a start of its task holds the task's `start.lock`: that start
holds it from before it writes the task until it has spawned the last seat, and a killed start
holds none. A seat whose process is gone carries the reason the watcher kept for its generation
(§6 Re-ring ladder), so it outlives the read `exit` notice. When every asked seat reads dead at
once it never claims the pane server is gone, since the host cannot tell. A stopped id reports its newest `.done` record, exit 0, the lead's and each seat's unacked mail
counted from the record as for a live task; its step for the lead's mail names the record's lead
inbox, since `inbox` reads live tasks only.
R-36.

### `attach`

Hands a seat's pane to the Human. On tmux, when stdin is not a terminal, it refuses an
alive seat, one whose state cannot be read, and the lead pane; a dead or ended seat keeps its
dead-seat step, and herdr's and rex's attach need no terminal (R-62). R-5, R-49.

### `dashboard`

A live `ls` view for the Human. It acks nothing, and without a TTY prints `ls`. Its keys run
the lead's commands on the selected seat or task, `review`, `restart` and `stop` only after a
yes; nothing is stopped for the Human, and a done task is one line (W-91). R-72.

### `layout`

Lists, shows, creates, edits and removes layouts (§4). An edit keeps comments, an edit of a
built-in writes the user file that overrides it, and `rm` removes only a user file. `edit` takes
the whole file as `config edit` does (§10 `config`). It refuses: `new` on a name a layout has; a
name that does not match the §4 rule; a form `edit` without a TTY, and `--editor` with neither
`$VISUAL` nor `$EDITOR`; a whole file from both the editor and an input; a write after which
`check` reports an error it does not report now; a file that changed while it was edited; `rm` of
a name with no user file; and `rm` while `config.yaml` names the layout and no built-in has its
name (R-64).

### `harness`

Lists and shows adapter files and their passes, and runs `verify` (§7 Verification). **`harness
list`** says, for each provider and fingerprint a configured project needs, what the §7
start gate would refuse or warn. **`harness show`** holds only the keys the file sets, and marks
stale a pass whose fingerprint no layout role's args give under the adapter's current spawn
keys, since that gate refuses it. An
adapter file that does not load is named by path in every command that loads it (W-97). R-45,
R-47, R-49.

### `plugin`

Lists, enables, disables and checks plugins (§9). **`plugin doctor`** runs the `doctor` hooks,
says why when it runs none, and exits non-zero when a plugin's doctor fails or times out or a
plugin is quarantined (W-88). R-58.

### `doctor`

Checks the tools, host, provider, the layouts `config.yaml` names (§10 `check`) and every plugin's
`doctor`, then stuck state; it changes nothing and only reads the pane hosts. Stuck state is an
unreported exit, a pane of a stopped task or retired seat, a pane under a seat's tag that the
seat's ident does not prove (§8 herdr restart), a pending-apply record, each stray in `tasks/` (§5 Task entries), and,
with no ready watcher, the live tasks as one finding, each request with no result and each round past `review_timeout`. It
judges the watcher's readiness (§6 Watcher) and waits on no lock. A failed check or finding
exits non-zero; a seat's skipped pane checks do not change the exit (W-81, W-98). R-50.

### `check`

Validates every user file in `~/.munsu` offline, running no harness, host or plugin, and exits 1 on
any error. Errors: a file that does not parse or validate, a harness that is no adapter, a `roles`
model or effort that is not a token, and a `defaults.layout` or `projects.<p>.layout` that names
no built-in or user layout (W-107). Warnings: a harness with no live pass for a key the §7 start
gate would want of it in the project's own layout or a layout that lists it, a model or effort its
resolved harness has no key for, a role no layout has, a plugins dir with a built-in plugin's name
(W-84), a role with `can_spawn` in a layout whose `max_seats` leaves no seat past its own (§4),
and a role of a project's own layout that sets no harness while the one it would run (§3 Start)
has a `version_cmd` not on `PATH`, which `doctor` notes too.

### `config`

Prints `config.yaml` as munsu reads it, each value marked set or default, and edits it in the
`init` form, or whole in `$VISUAL` or `$EDITOR` or from an input file or stdin, which needs no
terminal or editor. A write replaces the file whole (§5 Writes). Editor and input take one path:
the same check and compare-and-write, and a refused whole file is kept in `~/.munsu/edits/` (a
0700 dir inside the home, a new 0600 file, never followed through a link) with a step that names
it and retrying from it; editor copies live there too, never in the system temp dir. A link at
`edits` is replaced by a real dir and the user is told; its target is never followed or touched
(W-111). munsu never
changes the input file. It refuses, changing nothing: a write after which `check` reports an error
it does not report now; a file that changed since the edit began; a form `edit` without a TTY;
`--editor` with neither variable set; a whole file from both the editor and an input; and a
`--project` not in the file (R-63).

### `skill`

Prints a SKILL.md that teaches an agent to lead munsu tasks. It reads no config and writes no
file.

**Service tests.** No test registers a job with a real user manager: the adapters run against a
recorded executor, and e2e runs `munsu watch` under its own controller (W-120).

**Line counts.** munsu sets no line-count limit on its packages or plugins, and no test or PR
rule counts lines (W-67).

# Part II: Build

## 11. Milestones

- **M0.** The spec is approved, and the repo and CI exist.
- **M1.** The core loop with no plugins:
  - `solo` and `council-review`;
  - claude and pi;
  - herdr live, and tmux in CI;
  - git-worktree and clone providers;
  - the plugin host, exercised by a fake plugin.

  M1 is accepted on a live kill-and-resume and a harness verify.
- **M2.** `squad`, the councils, `scout`, `fleet` and dynamic spawning.
- **M3.** omp with a live pass, and pi's `git` link. gemini, opencode, grok, cursor-agent and
  linux are deferred and stay open, and codex ships an adapter file without a live pass.
- **M4.** munsu ships its own changes in local mode, and the repo goes public.
- **M5.** First-party plugins, built from `plugins/treehouse.md`.

Each milestone is accepted on a real scratch repo.

## 12. Decisions

**Refusals.** One row per refusal group. `decided by` names who decided the refusal; `test
table` names the Go tests that hold its rows; `W-id` names the words that cover it.

| R-id | refusal | § | decided by | test table | W-id |
|---|---|---|---|---|---|
| R-3 | a seat file that is not a regular file, and a task dir that is not a directory | §2 Threat model | council archive/council-fifo-{a,b,c}.md 3/3 | TestInboxRefusesNonRegular, TestLockTasksRefusesNonDirectory | W-6 |
| R-5 | a seat address that names no seat, and a bare name that is ambiguous or names a task | §3 Core loop | Human | TestResolve, TestRefusals | W-1 |
| R-6 | `start` of a bad id, an existing task or branch, a missing host or provider, or a `start` hook's refusal | §3 Start | Human | TestStartRefusals, TestCheckID | W-1 |
| R-7 | `start` of an id of the form `verify-<8 hex>` | §3 Start | Human | TestCheckID | W-69 |
| R-8 | `start` of an id whose stopped task has a pending apply | §3 Start | Human | TestStartRefusals, TestRequestRefusals | W-1 |
| R-9 | `start` or a dynamic `spawn` on a host over `max_load` | §3 Start | Human | TestStartRefusals, TestSpawnRefusals | W-58 |
| R-10 | a `max_load` below 0, NaN or infinite | §3 Start | Human | TestConfig, TestConfigRefusals | W-84 |
| R-11 | a lead harness with no agent, TTY or `--harness`; a `--harness` or `roles` harness that is no adapter; nothing to pick; an adapter with `{model}` or `{effort}` outside the key of its name | §3 Start, §7 Harness adapter files | Human | TestStartRefusals, TestCheckConfigRoles | W-78, W-79, W-80, W-81, W-135 |
| R-12 | a given `-m` or `--brief` that is empty after trimming, for an id with no task | §3 Start | council studies/council-trial5-2026-10-25.md 3/3 | TestStartBrief, TestStartEmptyBrief, TestRequestRefusals | W-98 |
| R-13 | a direct task's start on a detached HEAD, a dirty primary, or beside another live direct task | §3 Start | Human | TestStartRefusals, TestRequestRefusals | W-61 |
| R-14 | a `prompts` file that cannot be read | §3 Start | Human | TestStartRefusals | W-58 |
| R-15 | `start --wait` in a seat or with `--dry-run`, and `--timeout` when `start` will not wait | §3 Start | Human | TestStartWaitRefusals | W-95 |
| R-16 | `--wait` or `--timeout` on a task with a parent | §3 Start | Human | TestStartWaitRefusals | W-96 |
| R-17 | `status` outside a seat, a bad percent, or a text over 200 bytes or with a line break | §3 Status | Human | TestRefusals | W-54 |
| R-18 | a hand-in or verdict body over 256 KiB | §3 Hand-in | Human | TestHandinRefusals, internal/task.TestDone | W-1 |
| R-19 | a hand-in seat's `done` or hand-in at the task's base sha | §3 Hand-in | council studies/council-trial5-2026-10-25.md 3/3 and 2/3 | TestHandinRefusals, internal/task.TestDone | W-98 |
| R-20 | a direct hand-in whose first-parent line holds another committer's commit | §3 Hand-in | Human | TestHandinRefusals | W-66 |
| R-21 | a hand-in that is not its branch tip, and a malformed `done` | §3 Hand-in | Human | TestHandinRefusals | W-1 |
| R-22 | a read seat's second `munsu done` | §3 Review round | council studies/council-trial5-2026-10-25.md 3/3 | internal/task.TestDone | W-98 |
| R-23 | `stop` of unmerged work or of a writer's tree with uncommitted changes without `--discard`, of an unknown seat identity, or with a cwd in a tree | §3 Stop | Human, council studies/council-trial12-2026-10-27.md 3/3 | TestStopRefusals | W-1, W-113, W-114 |
| R-24 | `stop --seat` of a seat that is not dynamic, and `stop` with `--seat`, `--discard` or `--children` of a stopped task | §3 Stop | Human | TestStopRefusals | W-26, W-106 |
| R-25 | `gc --older` that is negative or not a duration with a known unit | §3 Stop | Human | TestGCOlder | W-58 |
| R-26 | a route the layout does not allow, and a name that is no seat of the layout | §4 Routing | Human | TestSendRoutes | W-1 |
| R-27 | a layout that breaks the hand-in, reader, graph, seat, harness or standing rules | §4 Validation | Human | TestValidateRefusals | W-1 |
| R-28 | a malformed role: access, count, harness, edges, `project_config` or limits | §4 Validation | council archive/council-layoutval-{a,b,c}.md 3/3 and 2/3 | TestValidateRefusals | W-6 |
| R-29 | a role `model` or `effort` that is no token, or that its harness has no key for | §4 Validation | Human | TestValidateRefusals, TestStartRefusals, TestCheckConfigRoles | W-58 |
| R-30 | a council layout with no read role | §4 Validation | council studies/council-n0-2026-10-26.md 3/3 | TestValidateRefusals | W-98 |
| R-31 | a seat request that fails validation or its grant | §4 Seat requests | Human | TestRequestRefusals, TestManageLock | W-1 |
| R-32 | `spawn` of a reader, the hand-in role or a missing role, or past `max_seats` or `max_depth` | §4 Dynamic spawning | Human | TestSpawnRefusals | W-1 |
| R-33 | a child start that fails the `children` checks or `max_tasks` | §4 Standing tasks and child tasks | Human | TestChildRefusals | W-1 |
| R-34 | a stop with live children and no `--children`, and any child's refusal | §4 Standing tasks and child tasks | Human | TestStopChildren, TestStopChildrenFlag | W-1 |
| R-35 | a resume over an unknown seat or a tree that fails its checks | §5 Recovery | Human | TestResumeRefusals | W-1 |
| R-36 | `ls --transcript` without a seat or a transcript, or of one that is not a regular file | §5 Transcript | Human | TestRefusals | W-58 |
| R-38 | a `send` text empty after trimming, or over 256 KiB | §6 Messages | council studies/council-trial5-2026-10-25.md 3/3 and 2/3 | TestSendText, TestSendStdin | W-98 |
| R-39 | a message to a seat other than `lead` that its task has not recorded, and `send` or `--dry-run` to a retired seat | §6 Messages | council studies/council-send-review-2026-10-25.md 3/3, council studies/council-trial11-2026-10-27.md 2/3, council studies/council-trial12-2026-10-27.md 2/3, Human | TestSendRoutes, TestEndedReaderRefusal, TestRetiredQueue | W-98, W-110 |
| R-40 | `inbox --timeout` without `--wait` | §6 Doorbell and ack | Human | TestInboxWait | W-76 |
| R-41 | `hold` or `release` in a seat, or of a name that is no seat of the task | §6 Hold | Human | TestLeadOnly, TestRefusals | W-58 |
| R-42 | `munsu watch` in a seat | §6 Watcher | council studies/council-trial5-2026-10-25.md 3/3 | TestWatchInSeat | W-98 |
| R-43 | a harness below `min_version`, or with no live pass | §7 Verification | Human | TestCheckRefusals, TestStartRefusals | W-1 |
| R-44 | a role whose spawn fingerprint, over its `args` and the adapter's spawn keys, has no live pass | §7 Verification | Human | TestCheckRefusals, TestStartRefusals | W-82, W-115, W-128 |
| R-45 | `harness verify` on a held lock, a `verify` link, or an earlier run it cannot read, reach or tear down | §7 Verification | Human | TestVerifyRefusals | W-56 |
| R-46 | a task whose `task.yaml` holds another id | §7 Verification | Human | TestLoadTaskID, TestSeatInboxTaskID | W-56, W-84 |
| R-47 | `harness verify` of a harness no role of the layout runs | §7 Verification | Human | TestVerify, TestRefusals | W-46 |
| R-48 | an omp resume with no session file in its session dir | §7 Harness adapter files | Human | TestResumeRefusal, TestResumeRefusals, TestRestartRefusals | W-24 |
| R-49 | a pane host call from a seat, `attach` and `harness verify` included | §8 Pane hosts and worktree providers | council studies/council-backlog-2026-10-25.md 3/3 | TestSeatPaneRefusals | W-98 |
| R-50 | a missing host binary | §8 Pane hosts and worktree providers | Human | TestNewRefusals, TestRefusals | W-1 |
| R-51 | every seat call while the host's ownership record, `herdr.yaml` or `rex.yaml`, does not parse | §8 Pane hosts and worktree providers | Human | TestPaneRecordOwner | W-23, W-137 |
| R-52 | a path read from state that munsu cannot prove inside its root | §8 Containment | Human | TestInside, TestStopContainment, TestSpawnContainment, TestSeatDirContainment | W-57, W-84 |
| R-53 | a plugin notice to a reader | §9 Plugin rules | Human | TestPluginNotices, TestDoctorNoticeReader | W-1 |
| R-58 | a plugin `exec` outside its dir, a reserved name, or a command collision | §9 Trust | Human | TestEnableRefusals | W-1 |
| R-59 | every fail-closed hook and every command of a quarantined plugin | §9 Trust | Human, council studies/council-pcmd-wire-2026-10-26.md 2/3 | TestQuarantinePair, TestPinQuarantine | W-1, W-105 |
| R-60 | `start` that creates a task with no project for the cwd | §3 Start | Human | TestStartRefusals | W-55 |
| R-61 | `restart` off the role's harness list or isolate rule, or of an ended or absent reader | §10 `restart` | Human | TestRestartRefusals | W-1 |
| R-62 | `attach` on tmux when stdin is not a terminal, for an alive or unknown seat or the lead pane | §10 `attach` | council studies/council-r62-treehouse-2026-10-26.md 2/3 | TestAttachTerminal, e2e.TestAttachStdin | W-98 |
| R-63 | `config edit` that adds a `check` error, races a change, lacks a TTY or editor for its form or editor, takes the whole file from both the editor and an input, or names an unknown project | §10 `config` | Human | TestConfigRefusals, TestConfigEditKeepsRefusedEdit, TestConfigWritersWaitForLock | W-53, W-84, W-107, W-109 |
| R-64 | `layout new`, `edit` and `rm` refusals, `edit` with both the editor and an input among them | §10 `layout` | Human | TestLayoutRefusals | W-83, W-109 |
| R-65 | `init` of an unrecorded or conflicting project, or a `--layout` that names no layout | §10 `init` | Human | TestInitProjectRefusals | W-70, W-71, W-72, W-73, W-107 |
| R-66 | a missing target with nothing to pick, or off a TTY | §10 Pickers and spinners | Human | TestPickerRefusals | W-53 |
| R-67 | `notify` channels it cannot use safely, and token files others can read | docs/plugins/notify.md | Human | TestNoticeRefusals, TestDoctorRefusals | W-58 |
| R-68 | a `notify` token file that is a link or not a regular file | docs/plugins/notify.md | Human | TestNoticeRefusals, TestDoctorRefusals, TestTokenRefusalUnwraps | W-84 |
| R-69 | a `notify` token file over 4096 bytes | docs/plugins/notify.md | Human | TestNoticeRefusals, TestDoctorRefusals | W-87 |
| R-71 | `done` from an `access: none` seat | §4 Standing tasks and child tasks | Human | internal/task.TestDone | W-1 |
| R-72 | every command outside the no-config set, and a seat's request, while `config.yaml` does not load | §10 A config.yaml that does not load | council studies/council-trial6-2026-10-25.md 3/3 | TestBrokenConfig, TestConfigOptionalSet | W-97 |
| R-75 | a `treehouse` slot whose `git status --porcelain` prints anything after the switch | docs/plugins/treehouse.md | council studies/council-r62-treehouse-2026-10-26.md 2/3 | none | W-98 |
| R-88 | the one call of a fail-closed hook (`start`, `worktree`) that times out or exits non-zero | §9 Hooks | Human | TestErrorRules, TestSpawnContainment | W-1 |
| R-89 | a plugin command run in a seat | §9 Invocation | council studies/council-pcmd-wire-2026-10-26.md 2/3 | internal/cli.TestPluginCommand | W-105 |
| R-90 | `review` while the hand-in seat's head is still the task's base sha | §3 Review round | Human, council studies/council-trial11-2026-10-27.md 3/3 | internal/task.TestReviewRefusals, internal/watch.TestRequestRefusals | W-108 |
| R-91 | a write or none role whose `reports_to` names a read role | §4 Validation | Human | TestValidateRefusals | W-112 |
| R-92 | an unknown subcommand of a command group | §10 CLI and testing | Human | internal/cli.TestRefusals | W-116 |
| R-93 | a plugin notice whose to names no seat of the task's layout and no seat `munsu spawn` added, or a spawned seat since retired | §9 Plugin rules | Human | TestPluginNotices | W-117 |
| R-94 | a tmux host for a home whose seat socket path is over the OS's Unix socket path limit | §8 Pane hosts and worktree providers | Human | TestNewRefusals | W-119 |
| R-95 | `service install`, `restart` or `uninstall` in a seat | §6 Watcher | Human | internal/cli.TestRefusals | W-121 |
| R-96 | `service install` or `restart` when a user manager call fails or the new watcher is not ready within 30 seconds | §6 Watcher | Human | internal/service.TestRefusals | W-122 |
| R-97 | `start`, `spawn`, `restart`, `review` and a dead seat's `attach` while the home's watcher is not ready | §6 Watcher | Human | internal/cli.TestRefusals | W-123, W-124 |
| R-98 | a negative `--timeout` on `start` and on `inbox` | §6 Doorbell and ack | Human | TestStartWaitRefusals, TestInboxWait | W-125 |
| R-101 | `send --steer` to the root task's `lead`, `--dry-run` included | §6 Messages | Human | TestSendRoutes | W-134 |
| R-102 | a rex host with no `REX_SERVER` | §8 Pane hosts and worktree providers | Human | TestNewRefusals | W-138 |

**Words.** The Human's words, verbatim. `covers` names the decisions other than refusals that
they approve.

| W-id | grantor, channel, date | verbatim quote | covers |
|---|---|---|---|
| W-1 | Human, typed, 2026-10-19 | "oki cho teammate chạy làm đi, xóa nhưng các cũ đi" | the approval of this spec, §1 to §11 |
| W-2 | Human, typed, 2026-10-19 | "không quan tâm external ngoài được không nhỉ" | §1 Goal and non-goals |
| W-3 | Human, typed, 2026-10-19 | "Spec chỉ lõi + giao thức plugin (Recommended)" | §1 Goal and non-goals |
| W-4 | Human, typed, 2026-10-19 | "này chỉ là cli điều khiển các harness backend còn các cli external ngoài thì chỉ là phần plugin thui mà" | §1 Goal and non-goals |
| W-5 | Human, typed, 2026-10-19 | "Chương trình ngoài + hook (Recommended)" | §9 Plugin protocol |
| W-6 | Human, typed, 2026-10-19 | "hỏi concil xem" | docs/plugins/fence-darwin.md What holds only with `fence-darwin` |
| W-7 | Human, typed, 2026-10-19 | "phần này thêm concil xem" | §4 Built-ins |
| W-8 | Human, typed, 2026-10-19 | "Chấp nhận nguyên trạng" | §2 Threat model |
| W-9 | Human, typed, 2026-10-19 | "Mặc định strict, muốn off phải ghi rõ (Recommended)" | §9 Levels |
| W-10 | Human, typed, 2026-10-19 | "đưa lại captain nhưng nó là 1 template, có thể chọn template hoặc thay đổi linh hoạt" | §4 Standing tasks and child tasks |
| W-11 | Human, typed, 2026-10-19 | "Cấp được theo template (Recommended)" | §4 Standing tasks and child tasks |
| W-12 | Human, typed, 2026-10-19 | "Không chặn" | §2 Threat model |
| W-13 | Human, typed, 2026-10-19 | "munsu dashboard bubbletea, sau lõi (Recommended)" | §10 `dashboard`, AGENTS.md Dependencies |
| W-14 | Human, typed, 2026-10-19 | "nhưng nhớ là phù hợp với munsu, 1 tướng quân nha (general, captain, soilder)" | §4 Standing tasks and child tasks |
| W-15 | Human, typed, 2026-10-19 | "General = lead, giám sát trực tiếp soldier" | §4 Built-ins |
| W-16 | Human, typed, 2026-10-19 | "Chốt như vậy (Recommended)" | §4 Built-ins |
| W-17 | Human, typed, 2026-10-19 | "ngoài ra nhớ phần TUI chạy library charm nữa nha" | AGENTS.md Dependencies |
| W-18 | Human, typed, 2026-10-20 | "C + A" | §4 Built-ins, §4 Standing tasks and child tasks |
| W-19 | Human, typed, 2026-10-20 | "Duyệt + cho tự merge sau này" | AGENTS.md Self-merge |
| W-20 | Human, via manager faa8ae7 (paseo), 2026-10-20 | "sao không dùng thử việc bubble của charm" | AGENTS.md Dependencies |
| W-21 | Human, via manager faa8ae7 (paseo), 2026-10-20 | "BỎ HẲN đường bấm chuông vào pane của lead - luôn Notify" | none |
| W-22 | Human, via manager faa8ae7 (paseo), 2026-10-20 | "GIỮ Notify. Lead claude/pi chỉ được thông báo, không gõ vào composer" | none |
| W-23 | Human, via manager faa8ae7 (paseo), 2026-10-20 | "munsu chỉ nhận workspace nào có BẢN GHI sở hữu của chính nó (đúng một định dạng, một writer, parser nghiêm; không đọc được thì để nguyên, không đoán), nhãn chỉ để người đọc" | §8 Pane hosts and worktree providers |
| W-24 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-20 | "Duyệt cả 3 mục, kể cả refusal resume" | §7 Harness adapter files |
| W-25 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-20 | "không cần siết" | §2 Threat model, §7 Harness adapter files |
| W-26 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Sửa: --seat chỉ retire seat động (Recommended)" | none |
| W-27 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "harness không quan tâm tới login, gọi theo config và chạy, nếu nó fail thì báo" | §7 Harness config |
| W-28 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Bỏ cả hai (Recommended)" | §7 Harness config, §7 Harness adapter files |
| W-29 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Bỏ" | §7 Harness config |
| W-30 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Bỏ retry, thoát sớm là báo luôn (Recommended)" | §7 Attention codes |
| W-31 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Bỏ, báo lead (Recommended)" | §7 Attention codes |
| W-32 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Không chặn, ghi là phơi nhiễm" | §2 Threat model, §7 Harness adapter files |
| W-33 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Ghi là phơi nhiễm (Recommended)" | §2 Threat model, §7 Harness adapter files |
| W-34 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "không copy gì từ harness cả, chỉ gọi cli hoặc acp lên thui" | §2 Threat model, §7 Harness config |
| W-35 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "nếu chạy lệnh claude bị fail thì báo lại" | §7 Attention codes, §7 Harness config |
| W-36 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "P1 bây giờ + P2 ACP sau (Recommended)" | §2 Threat model, §7 Harness config |
| W-37 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Không cần, làm luôn" | §7 Harness config |
| W-38 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "S3: bấm tay từng seat" | §7 Harness config |
| W-39 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "V1: verify chờ anh/chị bấm (Recommended)" | §7 Verification |
| W-40 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Gộp vào PR này (Recommended)" | §5 Screens |
| W-41 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "T1: ghi yêu cầu vào spec (Recommended)" | §8 Pane hosts and worktree providers |
| W-42 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "P-A: xóa các vector đó (Recommended)" | §7 Isolation |
| W-43 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Sửa spec thành phơi nhiễm đã chấp nhận (Recommended)" | §2 Threat model, §7 Isolation |
| W-44 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Làm nốt một PR rồi dừng (Recommended)" | §2 Threat model |
| W-45 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "B: có, báo lead ngay (Recommended)" | §6 Re-ring ladder, §6 Hold |
| W-46 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Sửa verify chỉ thử ở role dùng harness đó (Recommended)" | §7 Verification |
| W-47 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "Thêm --layout cho harness verify (Recommended)" | §7 Verification |
| W-48 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-21 | "B: ghi vào spec là phơi nhiễm đã chấp nhận (Recommended)" | §2 Threat model, §7 Verification |
| W-49 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "làm hết backlog luôn đi" | §4 Dynamic spawning, §10 CLI and testing |
| W-50 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "vậy giữ giống openrig đi" | §1 Goal and non-goals |
| W-51 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "piggery chỉ tham khảo thui" | §1 Goal and non-goals |
| W-52 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-21 | "báo lỗi block là được" | §7 Attention codes |
| W-53 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "cái giao diện TUI sao rồi, phần --help, config và nhiều thứ khác mình không làm luôn đi" | §10 CLI and testing, §10 `config` |
| W-54 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "nếu cái gì tốt thì cứ thêm" | §3 Hand-in, §8 Pane hosts and worktree providers, §9 Hooks, §10 `dashboard`, docs/plugins/notify.md, AGENTS.md Dependencies |
| W-55 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "kiểm tra các lệnh khác luôn nha" | none |
| W-56 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "sửa harness verify luôn" | §7 Verification |
| W-57 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-22 | "Duyệt, thêm guard (Recommended)" | none |
| W-58 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule" | §4 Role keys, §4 Built-ins, §5 Transcript, §6 Hold, §6 Mail cap, §6 Spawning, messaging and wakes, §7 Argv, §7 Attention codes, §7 Busy state, §7 Harness adapter files, §9 Trust, §10 `doctor`, §10 `check`, §10 `gc`, docs/plugins/notify.md |
| W-59 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "thế thì github có các cli lệnh như git/gh/gh-axi lo rồi mà, còn dùng tool như nào cũng theo dạng plugin" | §1 Goal and non-goals, §3 Integrate, §3 Stop |
| W-60 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-22 | "Anh hoặc lead (Recommended)" | §1 Goal and non-goals, §3 Integrate |
| W-61 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "Default là `direct` còn có config thì thể worktree" | §8 Pane hosts and worktree providers |
| W-62 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "manager ở nhánh nào thì làm trên nhánh đó, xong việc thì về nhánh main" | §3 Start, §3 Stop |
| W-63 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "sao không được writer trên cùng 1 nhánh?? tự phân chia file mà làm chứ, nếu đang ghi trùng file thì gôm lại cho 1 writer" | §3 Protocol, §4 Built-ins |
| W-64 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-22 | "Duyệt (Recommended)" | §3 Stop |
| W-65 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-22 | "Đúng, chỉ chuyển nhánh (Recommended)" | §3 Stop |
| W-66 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-22 | "Seat tự chia, munsu chặn tối thiểu (Recommended)" | §2 Threat model |
| W-67 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-22 | "đừng quan tâm budget lines nữa" | §10 CLI and testing |
| W-68 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Cho phép '-' (Recommended)" | §3 Start |
| W-69 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Chặn đúng dạng verify-<8 hex> (Recommended)" | none |
| W-70 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Sửa như vậy (Recommended)" | §10 `init` |
| W-71 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Thêm cờ cho init (Recommended)" | §10 `init` |
| W-72 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Duyệt cả 5 (Recommended)" | §10 `init` |
| W-73 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Sửa luôn đợt này (Recommended)" | §10 `init` |
| W-74 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Duyệt, từ chối khi gõ sai (Recommended)" | none |
| W-75 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Thêm --wait (Recommended)" | §6 Doorbell and ack |
| W-76 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Chỉ chặn khi thiếu --wait (Recommended)" | §6 Doorbell and ack |
| W-77 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-23 | "những cái nào fail do harness thì chỉ cần báo lại cho người dùng, họ tự đi chỉnh lại" | §7 Verification |
| W-78 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-23 | "hiện tại buildin thì sẽ sử dụng inherit của agent chạy munsu, nếu có config edit thêm harness và model thì theo config" | §3 Start, §4 Config roles, §4 Built-ins |
| W-79 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-23 | "không cần để chữ inherit, nếu chạy munsu ở ngoài agent thì cho user chọn harness bắt đầu" | §3 Start |
| W-80 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Thừa hưởng hết (Recommended)" | §3 Start, §4 Built-ins |
| W-81 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Duyệt (Recommended)" | §3 Start, §4 Built-ins, §10 `doctor`, §10 `plugin doctor`, §10 `dashboard` |
| W-82 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Bắt verify lại khi đổi args (Recommended)" | §7 Verification |
| W-83 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Làm (Recommended)" | §7 Argv, §10 `layout` |
| W-84 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Duyệt cả lô (Recommended)" | §10 `check` |
| W-85 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "10 giây (Recommended)" | §8 Pane hosts and worktree providers |
| W-86 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Không bao giờ (Recommended)" | none |
| W-87 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Giới hạn 4 KiB (Recommended)" | none |
| W-88 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Trả mã khác 0 khi lỗi (Recommended)" | §10 `plugin doctor` |
| W-89 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-23 | "phần munsu skill chỉ cần tạo lệnh rồi hướng dẫn chạy, nó print ra text là được mà" | §10 `skill` |
| W-90 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-23 | "chỗ munsu skill cần tham khảo cách viết nội dung của /skill-creator" | §10 `skill` |
| W-91 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Thu gọn task đã xong (Recommended)" | §10 `dashboard` |
| W-92 | Human, typed in manager 3d61478's dialog (paseo), 2026-10-23 | "sao nhìn nó xấu vậy, cần dùng thêm bubble charm vào" | §10 `dashboard`, AGENTS.md Dependencies |
| W-93 | Human, picked in manager 3d61478's dialog (paseo), 2026-10-23 | "Thêm bubbles/progress" | AGENTS.md Dependencies |
| W-94 | Human, typed to Lead 530286a (paseo), 2026-10-24 | "Oki tìm hiểu rồi upgrade đi" | §3 Start, §10 `start` |
| W-95 | Human, typed to Lead 530286a (paseo), 2026-10-25 | "duyệt cả" | §3 Start |
| W-96 | Human, typed to Lead 530286a (paseo), 2026-10-25 | "oki làm A đi" | §3 Start |
| W-97 | Human, typed to Lead 530286a (paseo), 2026-10-25 | "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết" | §3 Start, §3 Hand-in, §3 Review round, §3 Stop, §4 Routing, §4 Standing tasks and child tasks, §6 Messages, §10 CLI and testing |
| W-98 | Human, typed to Lead 530286a (paseo), 2026-10-25 | "Đã kêu gì khó thì hỏi concil mà" | §2 Threat model, §3 Review round, §5 Screens, §6 Doorbell and ack, §6 Re-ring ladder, §6 Ring guards, §6 Watcher, §7 Attention codes, §9 Trust, §10 `ls`, §10 `doctor` |
| W-99 | Human, typed to Lead 530286a (paseo), 2026-10-26 | "oki với các thay đổi trên, nhưng ngoài những điều đó ra còn gì không ổn nữa không??" | §3 Review round, §4 Built-ins |
| W-100 | Human, typed to Lead 530286a (paseo), 2026-10-26 | "Lên concil revieww và sửa lại đi" | §12 Decisions, AGENTS.md Spec |
| W-101 | Human, typed, 2026-10-19 | "này chỉ là workflow sao lại liên quan keychain?" | docs/plugins/fence-darwin.md `seat_probe`, docs/plugins/fence-darwin.md Push and merge |
| W-102 | Human, typed, 2026-10-19 | "Token gh chỉ-đọc cho seat (Recommended), Ba mức fence theo project" | docs/plugins/fence-darwin.md Levels |
| W-103 | Human, typed, 2026-10-19 | "Plugin `fence-darwin`, bật mặc định trên mac (Recommended)" | docs/plugins/fence-darwin.md |
| W-104 | Human, typed, 2026-10-19 | "Chặn (Recommended)" | none |
| W-105 | Human, typed via Supervisor 990aa35b, 2026-10-26 | "Vẫn giữ tính năng và phát triển nó lên chứ, nó là cầu nối với các tool external ngoài mà" | §9 Invocation, §9 Trust, §10 CLI and testing |
| W-106 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "`munsu stop T` trên task đã dừng vẫn OK và báo "already stopped". Nhưng `--seat`, `--discard`, `--children` thì từ chối, vì chẳng còn gì để đổi." | §3 Stop |
| W-107 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "`init --layout L` từ chối layout không có thật. `check`, `doctor` và `config edit` báo lỗi khi cấu hình trỏ tới layout không tồn tại." | §10 `init`, §10 `doctor`, §10 `check`, §10 `config` |
| W-108 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "`munsu review T` từ chối khi seat nộp bài chưa có commit nào so với base. Đã có commit thì review được, kể cả trước `done`." | §3 Review round |
| W-109 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "`config edit` và `layout edit` có thêm `--file PATH\|-`: nhận cả nội dung từ file, không cần terminal, kiểm tra y như cũ. Bản bị từ chối được giữ trong ~/.munsu/edits/. Dùng chung `--file` với `--editor` thì bị từ chối." | §10 `config`, §10 `layout` |
| W-110 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "`munsu send` (kể cả `--dry-run`) tới seat đã nghỉ bị từ chối ngay, không xếp hàng. Thư đã xếp hàng trước khi seat nghỉ vẫn được báo là không gửi được." | §6 Messages |
| W-111 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "C: munsu tự thay link bằng thư mục thật" | §10 `config` |
| W-112 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-27 | "A: Từ chối ngay khi kiểm tra layout (Recommended)" | §4 Validation |
| W-113 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "Từ chối nếu còn thay đổi (Recommended)" | §3 Stop |
| W-114 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "Áp dụng cùng luật (Recommended)" | §3 Stop |
| W-115 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "A: Đổi command thì phải verify lại (Recommended)" | §7 Verification |
| W-116 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "A: Báo lỗi, thoát mã 1 (Recommended)" | §10 CLI and testing |
| W-117 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "A: Từ chối thông báo gửi tới seat không tồn tại (Recommended)" | §9 Plugin rules |
| W-118 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "Duyệt, bỏ fence (Recommended)" | §2 Threat model |
| W-119 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "4: Home có đường dẫn quá dài" | §8 Pane hosts and worktree providers |
| W-120 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "Duyệt chạy dịch vụ (Recommended)" | §1 Goal and non-goals, §6 Watcher, §10 CLI and testing |
| W-121 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "1: Seat không được quản lý dịch vụ" | §6 Watcher |
| W-122 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "2: Cài/khởi động lại thất bại thì báo lỗi" | §6 Watcher |
| W-123 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-28 | "3: Không tạo seat khi watcher chưa sẵn sàng" | §6 Watcher |
| W-124 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-29 | "A: Cũng từ chối `review` (Recommended)" | §6 Watcher |
| W-125 | Human, picked in Supervisor 990aa35b's dialog (paseo), 2026-10-30 | "Từ chối giá trị âm (Recommended)" | §6 Doorbell and ack |
| W-126 | Human, via Supervisor, 2026-10-30 | "munsu lead: cuối lượt + đánh thức khi idle (Recommended)" | none |
| W-127 | Human, via Supervisor, 2026-10-30 | "Thêm nếu chứng minh được (Recommended)" | §6 Ring guards, §7 Attention codes, §7 Busy state |
| W-128 | Human, via Supervisor, 2026-10-30 | "Mở rộng mọi trường spawn (Recommended)" | §7 Verification |
| W-129 | Human, via Supervisor 990aa35b, 2026-10-31 | "Chuông vào pane, đọc màn hình" | none |
| W-130 | Human, via Supervisor, 2026-10-31 | "Chỉ D11, xóa munsu lead (Recommended)" | §6 Doorbell and ack, §6 Ring guards |
| W-131 | Human, via Supervisor, 2026-10-31 | "Hand-in kèm đoạn cuối (Recommended)" | §3 Hand-in |
| W-132 | Human, via Supervisor, 2026-10-31 | "Giữ 2 trần 2 KiB (Recommended)" | §3 Hand-in, §6 Doorbell and ack |
| W-133 | Human, via Supervisor, 2026-10-31 | "send --steer"; "Chấp nhận (Recommended)" | §6 Messages, §6 Re-ring ladder, §7 omp |
| W-134 | Human, via Supervisor, 2026-10-31 | "Từ chối, báo dùng send lead (Recommended)" | §6 Messages |
| W-135 | Human, via Supervisor, 2026-10-31 | "Chỉ cho dùng trong khóa đó (Recommended)" | §7 Harness adapter files |
| W-136 | Human, via Supervisor, 2026-10-31 | "vậy bỏ munsu pty và d11 luôn di, trước mắt hỗ trợ nhưng backend có hỗ trợ osc 7501, còn lại thì làm 1 cách đơn giản nhất là sử dụng các phương thức mà backend đó hỗ trợ" | §1 Goal and non-goals, §3 Start, §5 Screens, §5 Transcript, §6 One spawn path, §6 Doorbell and ack, §6 Re-ring ladder, §6 Ring guards, §6 Watcher, §8 Pane hosts and worktree providers, §8 Lead ring, §10 `attach` |
| W-137 | Human, via Supervisor, 2026-10-31 | "Từ chối, gộp vào R-51 (Recommended)" | §8 Pane hosts and worktree providers |
| W-138 | Human, via Supervisor, 2026-10-31 | "Từ chối (Recommended)" | §8 Pane hosts and worktree providers |
| W-139 | Human, via Supervisor, 2026-10-31 | "Không gõ chuông (Recommended)" | §6 Ring guards, §8 Lead ring |
| W-140 | Human, via Supervisor, 2026-10-31 | "Dùng thông báo macOS (Recommended)" | §8 Lead ring |
| W-141 | Human, via Supervisor, 2026-10-31 | "Đọc màn hình để kiểm tra" | §6 Ring guards, §7 Composer, §8 Lead ring |
| W-142 | Human, via Supervisor, 2026-11-01 | "nếu có xin quyền thì cấp trên tự quyết chọn cho seat" | superseded for dialogs by W-143: a dialog that remains is held and told to the lead, and whoever is at the pane answers it; §2 Accepted exposures |
| W-143 | Human, via Supervisor, 2026-11-01 | "Vậy seat chạy full quyền đi" | §2 Accepted exposures, §7 Argv, §7 Composer, §7 Attention codes, §7 omp |
| W-144 | Human, via Supervisor, 2026-11-01 | "Không bật, giữ hộp xóa nguy hiểm (Recommended)" | §2 Accepted exposures, §7 Attention codes |
| W-145 | Human, via Supervisor, 2026-11-01 | "Giữ luật cấm, chỉ tắt hỏi duyệt (Recommended)" | §2 Accepted exposures, §7 omp; restricted folders are ask-only and cleared, per the Supervisor's correction in grants.md (2026-11-01, W-143 deny keys) |
| W-146 | Human, via Supervisor, 2026-11-01 | "Chấp nhận rủi ro, chỉ cảnh báo (Recommended)" | §2 Accepted exposures: claude dialog marker drift only warns; no probe and no new refusal |
| W-147 | Human, via Supervisor, 2026-11-01 | "Chấp nhận, kiểm lại khi nâng omp (Recommended)" | §2 Accepted exposures: omp dialog markers are checked again on every omp bump |
