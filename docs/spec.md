# munsu v2: core spec, revision 8, 2026-10-19

munsu is a CLI that drives coding-agent harnesses in terminal panes. The core runs tasks,
seats, layouts, messaging, review rounds and recovery entirely on the local machine.
Everything that talks to an outside system is a plugin, for example a forge, an OS fence or a
worktree provider. This spec covers only the core and the plugin protocol (§9); first-party
plugins have their own specs in `plugins/`. There is no MVP: all of it is in scope, and
milestones (§11) set build order only. No code is written before the Human approves.

The repo is `minhtri2710/munsu` (MIT, private until M4), the binary is `munsu`, and its home
is `~/.munsu`. The old system is archived as `minhtri2710/munsu-legacy`, checked out at
`~/Work/munsu-legacy`; old-code paths point there. Reference paths point at `origin/main` of
the clones in `~/Work`.

piggery and openrig adapt their built-in harnesses in code, and openrig's YAML preset is
launch-only. munsu's adapter file also carries sessions, readiness and attention codes. A file is trusted only after a live pass.

# Part I: Core

## 1. Goal and non-goals

The core starts agent seats from adapter files in tmux or herdr panes. Writers work in the
project's own checkout by default, or each in its own tree when config says so. The core
relays messages, runs review rounds, and recovers after a crash.

Without plugins, munsu is purely local:
- writers commit;
- `munsu done` records the sha;
- a round of readers decides on it;
- the Human, or a lead outside the fence, integrates the branch with git, gh and gh-axi.

Plugins add outside integrations through the protocol in §9.

Non-goals:
- hard-coded ranks (captains are a layout template, §4);
- remote homes, AFK mode, wake leases, stow and self-update;
- a task authority, since state is derived from git and the panes;
- backlog awareness;
- Windows;
- MCP, a web UI or a daemon.

Install with `go install github.com/minhtri2710/munsu@latest`, which needs `GOPRIVATE` until
M4. To uninstall, run `munsu stop` on every task, then `rm -rf ~/.munsu`.

## 2. Threat model

Seats run agents on untrusted input, so the core treats every seat as untrusted. Plugins are
trusted code that runs unfenced as the Human when the watcher or the lead runs them (§9).

**The core guarantees these on its own:**
- munsu reads seat files with `O_NOFOLLOW`, refuses any that is not a regular file, and
  writes into seat dirs only by CreateTemp plus rename.
- Every request is validated against `layout.yaml`. Nothing is spawned or started from a
  seat's own process.
- The seat env is an allowlist (§6), so the Human's credentials and harness markers never
  reach a seat by inheritance.
- munsu makes no pane host call from a seat (§8).
- Process identity is checked before any signal.
- Seat text and plugin notices are framed as data for every agent that reads them, and are
  stripped of control bytes wherever munsu prints them: inbox, `ls` screens, notices. That
  includes the unfenced lead agent, and captains, which hold start and manage power. A seat
  acting as a child's lead never reaches that child's readers. A managed `review` cannot
  re-roll a FAIL.
- **A seat never plants what runs unfenced.** munsu runs git with hooks and fsmonitor off
  (§8), never execs from a seat-writable path, never runs a seat-written file, and passes
  seat text only as data. Every plugin must uphold the same rule (§9).
- The opt-in rules below, `off`, and the reader opt-in (W2) are enforced by the core from
  config, never by trusting a plugin.

**The core does not guarantee confinement.** Unless an isolation plugin (§9) reports
`fenced: true` for it, a seat runs as the Human: it can read every credential, act on every
remote, and write `~/.munsu`, plugins included. An unconfined seat therefore starts only on
an explicit opt-in:
- writers: the project's `fence: off`, or the Human's recorded `munsu plugin disable` of the
  isolation plugin ("Tắt plugin = fence: off"). A quarantined plugin is not disabled (§9).
- readers: always the per-role opt-in, a role's `fence: off` or the project's
  `fence_roles: {<role>: off}`, on every platform (W2).

The refusal names the command that records the opt-in: `munsu init --project <p> --fence off`
for a writer, `munsu init --project <p> --fence-role <role>=off` for a reader.

`fence`, `fence_roles` and the role `fence:` key are core keys. `off` is the core's value;
the isolation plugin declares every other level (§9 Isolation contract). Whenever no
isolation plugin is active for a project, because none exists for the platform or the Human
disabled it, `init` prints the reader opt-in line for its project and `doctor` prints it once,
naming every such project; neither changes `doctor`'s exit code. The line names the writers'
`--fence off` step only while one of the projects it names has not set `fence: off`. When an isolation plugin is
active and the project records `fence: off` or a `fence_roles` entry `off`, `init` prints the
unfenced opt-in line instead.
`fence` and each `fence_roles` value are `off` or a level of the project's active isolation
plugin. `check` reports any other value as an error, except two warnings: a level of an
isolation plugin the global or project lists name but that is not active for the project (a
seat does not get that level until the plugin is active), and any other value while a plugin
those lists name has a manifest munsu cannot read, so its levels are unknown.

**What the core guarantees only while every seat reports `fenced: true`.** These rest on the
isolation contract (§9), which a conforming plugin enforces:
- a request's location identifies its requester, and seats act only through their own `rw/`,
  so readers' verdicts cannot be forged and requests cannot be spoofed across seats;
- seats cannot write `~/.munsu`, plugins, pins or other tasks' state;
- seats cannot read the deny-read set: other seats' `cfg/`, mail, `work/` and `files/`, and
  plugin secrets.

What else holds under a given plugin is stated in that plugin's spec.

**One unfenced seat taints the whole home.** A seat on an `off` project, on a platform with
no isolation plugin, or under a reader opt-in anywhere can write `~/.munsu`: every project's
config, layouts, adapter files, `verified.yaml`, plugins and pins, and every task's state,
including other seats' `rw/` (forged verdicts and requests). `ls` and `doctor` print
"unconfined seat present: isolation guarantees void for the whole home" whenever any seat
runs unfenced.

Accepted exposures:
- **Process environments.** Seats may read other processes' env through `ps`.
- **Pane servers.** An unfenced seat can reach any tmux or herdr server the Human runs. The
  seat env points `TMUX_TMPDIR` and `HERDR_SOCKET_PATH` at the seat's own TMPDIR (§6), which
  stops only accidental calls; only an isolation plugin closes it (§9 `socket_dirs`).
- **Review.** It guards against honest error, not a hostile writer. A reader runs the
  writer's code, and isolation (§7) closes only the cheapest route.
- **Harness config.** Every seat runs its harness on the Human's own config (§7), and writes
  it as the harness does: sessions, settings, login state. Seats share it with each other and
  with the Human's own sessions, and a seat can change what the Human's harness later runs.
  The isolation contract (§9) gives no write root there, so an isolation plugin either leaves
  that config writable, and "a seat never plants what runs unfenced" does not hold for it, or
  blocks it and breaks the harness; M5 decides (words: §12, "P1 bây giờ + P2 ACP sau
  (Recommended)").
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
  (§3), which any seat can forge. Real write enforcement waits for `fence-darwin` (M5) (words:
  §12, "Seat tự chia, munsu chặn tối thiểu (Recommended)").

## 3. Core loop

Seats are addressed as `<id>/<seat>`. Inside a seat, a bare `<seat>` means its own task. From
the lead, a bare name must be unique among live tasks, or it is refused with the candidates.

**Start.** `munsu start <id> (-m T | --brief F) [--layout L] [--project P] [--harness H] [--dry-run] [--wait] [--timeout D]`.
- The id matches `^[a-z0-9][a-z0-9.-]{0,39}$`, with no `..`, `.-`, `-.` or `--`, no trailing
  `.` or `-`, and no `.lock`. It has no `_` (key separator). The refusal suggests a valid id.
  An id of the form `verify-<8 hex>` is reserved for `munsu harness verify` and refused; other
  `verify-` ids, such as `verify-login`, are valid (words: §12, the task id records).
- **Harness.** On creation, each role's `harness`, `model` and `effort` come from the first
  that sets it: the layout's role, `projects.<p>.roles.<role>` in `config.yaml`, then
  `defaults.roles.<role>` (§4). A role still without a harness takes the lead's harness, from
  the first that applies:
  1. `--harness H`;
  2. for a child task, the requesting seat's harness;
  3. the nearest ancestor process of `start` whose command matches an adapter's `command[0]`
     by the §5 program rule: the first token, or the second when an interpreter runs a script.
     munsu reads no environment variable for it, since an agent's children inherit variables
     other agents set;
  4. on a TTY, the adapter the Human picks among the installed ones with a live pass at their
     version.

  A role with no model or effort passes no flag for it. `layout.yaml` holds the resolved
  values, so resume, rounds and `restart` never resolve them again, and `--harness` applies
  only when `start` creates the task (words: §12, the inherit records).
- `start` refuses if any of these hold:
  - the task exists;
  - a `munsu/<id>-<seat>` branch exists (a seat name is `<role>-<n>`);
  - a stopped task with that id has a pending apply (§3 Stop) (words: pending Human approval
    of this spec);
  - the host or provider is missing;
  - the host is busy: with the global `max_load` set, its 1-minute load average per CPU is
    over it or cannot be read (`host_busy`) (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"). `spawn` of a
    dynamic seat refuses the same way; resume, `restart` and a round's readers never check
    it, so rounds always spawn (§4). An unset key checks nothing, and loading `config.yaml`
    refuses a `max_load` below 0, NaN or infinite, with a next step (words: §12, "Duyệt cả lô
    (Recommended)");
  - a `start` hook refuses (§9);
  - a role's harness has no live pass for the role's args fingerprint (§7 Verification); the
    refusal names `munsu harness verify H --layout L --project P` (words: §12, the args
    record);
  - a role needs the lead's harness, and `start` runs under no agent, without a TTY and without
    `--harness`; the refusal names `--harness H`;
  - `--harness` names no adapter;
  - a `-m` or `--brief` that is given but empty after trimming whitespace, for an id with no
    task, which a seat's `start` request carries as `brief_given`; an existing task resumes, and the
    refusal reaches a seat as a refused request (words: §12, the trial 5 council record);
  - on a TTY, no installed adapter has a live pass to pick; the refusal names
    `munsu harness verify` (words: §12, the inherit records);
  - for a direct task, one with a `direct` writer (§8): the primary has a detached HEAD, so
    there is no branch to work on; `git status --porcelain` prints anything, untracked files
    included; or another live task has a `direct` writer in the same primary. Any number of
    writers may share one task's checkout. These run with the base, so `--dry-run` shows them,
    and the last runs again once `task.yaml` is written, under `~/.munsu/spawn.lock` taken after
    the task flock, so two starts on one primary never both pass; that refusal removes the new
    task dir. Resume never checks them (words: §12, "Default
    là `direct` còn có config thì thể worktree").
- Under the task flock it writes these files:
  - `task.yaml`: a task uuid, project, base branch and base sha, lead (the caller's pane or
    `parent: <task>/<seat>`), and the enabled plugin set (§9 Snapshot). The base branch is the
    project's `base:`, else the primary's checked-out branch; a direct task always takes the
    primary's checked-out branch and its sha (words: §12, "manager ở nhánh nào thì làm trên
    nhánh đó, xong việc thì về nhánh main");
  - `brief.md`: the protocol, then the task;
  - `layout.yaml`;
  - `roles/<role>.md`: the role's prompt, then, under a `## <file>` heading, each
    `config.yaml` `prompts: [{file, roles}]` file that names the role, read from
    `~/.munsu/prompts/<file>` (a plain name). A file that cannot be read refuses start
    (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"). Resume keeps the prompts written at creation.
- It acquires a tree for each writer and spawns each writer and `access: none` seat. Readers
  spawn only when a round opens. The first prompt is a constant line telling the seat to read
  `$MUNSU_BRIEF`.
- Task ids are global across projects. Running `start` on an existing task resumes it (§5),
  from any project; `start <id> -m T` for an id that exists is refused naming the project that
  holds it, and suggests resuming it or picking another id. A resume with `--project` naming
  another project than the task's warns that `--project` changes nothing, as it does for
  `--layout` and `--harness`; the cwd's project is not a `--project` and never warns. `start`
  hooks do not run on resume.
  They are pure checks plus `plugin_data`, with no side effects. A pane-led task rebinds its
  lead to the caller's pane. A task with `parent:` keeps its parent.
- **Wait.** A lead `start` of a layout with `council:` waits, on create and on resume, once the
  task runs. It polls this task's lead inbox as `munsu inbox <id> --wait` does (§6 Doorbell and
  ack), holds no flock, and ends at the first unacked message, which it prints and acks.
  `--wait` makes any other layout wait the same way, `--wait=false` opts out, and `--timeout D`
  (default 5m) bounds the wait. `--dry-run` never waits.
  - A task with a `parent:` never waits: its notices go to the parent seat's inbox (§4 Starting
    a child), not to a box the lead reads, so a wait there would run to the timeout. `start`
    prints the parent seat as `result_to` (a line naming its inbox in text mode) in place of
    `next`. Resuming it with `--wait` or `--timeout` is refused, naming that seat.
  - Text mode prints the start line before it blocks. If the messages hold the council notice,
    it says the council concluded and munsu stops the task now (§4 council). If they hold the
    `decide` or `stalled` notice (§4 Rounds) of the latest round they hold one for, and that
    round is the task's latest and its outcome in the task's rounds is PASS or STALLED (a later
    round, open or ended, keeps `next`), it prints one dim line in place of `next`: after PASS
    the lead integrates the branch as the notice says, then stops the task; after STALLED it
    opens a new round with `munsu review <id>` or stops the task; waiting on the inbox helps
    neither. Otherwise, and after a timeout, it prints the `next` step; a FAIL outcome keeps
    it, since the hand-in seat hands in again. `--json` prints one object at the end: the
    start result, `messages`, and `next` unless the council notice or such a PASS or STALLED
    notice was read (words: §12, the outcome next-step record). Each message carries `acked`,
    which is true for one this call did not claim: acked before it, or by a concurrent reader
    (§6 Doorbell and ack). Every message printed is acked.
  - Exit 0 once a message printed. After `--timeout` it exits 3 with the start result and
    `next` still on stdout and `no message arrived` with `munsu inbox <id> --wait` on stderr. A
    refused start, or a task that stops or goes mid-wait, exits 1. Ctrl-C acks nothing.
  - Resuming a concluded council whose notice is unacked returns that notice at once and acks
    it.
  - Refused before anything is written or resumed: `--wait` in a seat, where `start` is a
    request and the doorbell and `munsu inbox` carry the result; `--wait` with `--dry-run`;
    and `--timeout` when `start` will not wait, which is `--wait=false`, `--dry-run`, a layout
    without `council:` and no `--wait`, or a seat (words: §12, the start wait record); and
    `--wait` or `--timeout` on a task with a parent (words: §12, the parented start record).

**Protocol.** `start` prepends the embedded `protocol.md` to every brief:
- on `: munsu message waiting`, run `munsu inbox` and read any file it names;
- writers commit and never push, update with `git merge --no-ff`, never rebase, and never
  rewrite a commit they have handed in;
- in a direct task only the hand-in seat commits. Every other writer edits only the files the
  hand-in seat assigned it and never runs a git command that writes (add, commit, merge,
  stash, checkout, switch, reset, rebase) (words: §12, "sao không được writer trên cùng 1
  nhánh?? tự phân chia file mà làm chứ, nếu đang ghi trùng file thì gôm lại cho 1 writer");
- readers end with `munsu done PASS|FAIL|BLOCKED -m reasons`, where BLOCKED means the
  environment failed;
- seats report progress with `munsu status` (below);
- a hand-in or verdict body may end with `## Next` and `## Remember` sections (§3 Hand-in);
- captains run `munsu ls` after a restart;
- questions go to `munsu send lead`, never to an ask-the-user tool.

**Status.** `munsu status [-m T] [--percent N]`, run in a seat, replaces that seat's
`rw/status` whole: one line of text of at most 200 bytes and a percent from 0 to 100; with
neither it clears the status. It refuses outside a seat, a percent outside 0..100, a text over
200 bytes, and a text with a line break (words: §12, "nếu cái gì tốt thì cứ thêm"). The seat can
also write the file by hand, so every reader keeps only its first line within the cap, stripped
of control bytes, and drops a bad percent. `ls`, the `dashboard` and the herdr sidebar (§8) show
it.
*Borrowed from herdr-projects `src/progress.rs:20-58` (`origin/legacy`).*

**Hand-in.** `munsu done -m summary` writes `rw/done`, and the watcher consumes it into
`handin/<request id>`. A `-m` body of at most 256 KiB is copied whole to
`seats/<s>/files/<request id>.md`, and every notice that carries it holds a 2 KiB preview
plus that path. Verdict and synthesis bodies, including a scout's report, take the same path
and cap, and reach the lead through the `decide` or `council` notice. A body over the cap
refuses `done` with a message to shorten it or attach a file (words: pending Human approval
of this spec).
- A body's `## Next` section lists one action per line. `ls --json` carries the first nine
  lines of each seat's latest body, and the `dashboard` lists them under the selected seat; a
  key 1-9 puts that line in the send text area for that seat, which `ctrl+s` sends.
- A body's `## Remember` section holds lessons for later seats, and only the task's lead gets
  it. Every notice to the lead that carries a body, and the round's `decide`, `stalled` or
  `council` notice for the hand-in seat's body that opened the round, adds that section, framed
  as data and capped at 2 KiB, with one line saying the lead or the Human may curate it into
  `~/.munsu/prompts/<file>`. Every preview and text a seat gets leaves it out. Seats never write
  there, and neither does munsu.
  *Borrowed from herdr-projects `skill/THREAD.md:10,21` and `src/thread.rs:263-300`
  (`origin/legacy`).*
- A hand-in seat's sha equal to the current round's is a duplicate; the watcher tests it
  again under the task flock before it opens a round, so two hand-ins of one sha that come due
  in one pass open one round. A worker's hand-in is always checked and reported, since a
  direct worker's sha is the primary's HEAD.
- A hand-in seat's `munsu done` refuses, and writes nothing, while its HEAD is the task's base
  sha: "HEAD <sha> is the task's base sha, so there is nothing to review; commit your work,
  then run munsu done again, or tell the lead with munsu send lead". The watcher refuses a
  hand-in seat's hand-in with that sha before step 1, to the seat and the lead, with no hook
  run and no round started. A worker is exempt, and a HEAD equal to the latest round's sha is
  not refused (words: §12, the trial 5 council record).
- A writer's hand-in notifies the seat it reports to, unless it is the hand-in seat.
- For the hand-in seat, the watcher:
  1. checks the sha is the tip of the seat's branch (§4 Branches) in the primary, importing it
     first from a clone tree;
  2. for a direct hand-in seat, refuses when a commit in
     `git log --first-parent <base sha>..<sha>` has a committer other than the hand-in seat's
     identity (§6). Commits a `git merge` brings in from another branch are off that line, so a
     worker's branch is merged with `--no-ff`, never fast-forwarded. This is the only
     multi-writer check munsu makes (words: §12, "Seat tự chia, munsu chặn tối thiểu
     (Recommended)");
  3. runs the `done` hooks, if any. A refusal here or in step 1 or 2 goes to the seat and the
     lead, and no round starts. A `retry` backs off from 30s, doubling up to 10m, and after 1h
     the lead is told. Each attempt of a hook that fails (a non-zero exit or a timeout) and
     so retries is logged to `watch.log`: the plugin, `<id>/<seat>`, the exit status or timeout,
     a bounded tail of its stripped stderr and the time of the next try (words: §12, the trial 5
     record);
  4. starts the next round on the sha.

**Review round.** For round n+1, the watcher:
1. appends `n+1 sha open` to `round`, after ending round n if it is still open (below);
2. kills the previous readers;
3. makes a fresh reader tree for each reader and checks out the round sha in it (§8);
4. spawns each reader as `<role>-<i>.r<n+1>`.

A reader ends with `munsu done PASS|FAIL|BLOCKED -m reasons`.
- A read seat's first `munsu done` is final, the chair's included. It is written by `link(2)`
  of a synced temp file onto `rw/done`, so a second one is refused, with the step
  `munsu send lead`, while the first waits for the watcher or once the seat's `verdict` is
  recorded; a seat recorded absent is told so instead. A writer's `done` still replaces one the
  watcher has not consumed (words: §12, the trial 5 council record).
- A second verdict that still reaches the watcher while the round is open, because it came
  between the watcher's consume and its record, is recorded `late` and tells its seat "your later
  verdict <V> for round N was ignored; a reader's first verdict is final", or, for a seat
  recorded absent, "your verdict <V> for round N was ignored: you were recorded absent
  (<reason>)". Only a seat whose round is still open is told: a reader of an ended round and a
  chair, whose round ended before it spawned, are not posted to (words: §12, the trial 5
  council record).
- N is the number of readers, P the PASS count and F the FAIL count.
- A reader is absent if it said BLOCKED, exited without a verdict, hit `attention_required`,
  or passed `review_timeout` (default 45m). Absence is final.

| Outcome | When |
|---|---|
| PASS | P > N/2 |
| FAIL | F ≥ N − floor(N/2) |
| STALLED | neither, and every reader has voted or is absent |

The first outcome is written once under the flock.
- Readers are killed, late verdicts are ignored, and ended rounds never respawn.
- A round still open when the next opens, by `munsu review` or by a hand-in on a new sha, ends
  first by this table with every reader that has no verdict counted absent. Its outcome line and
  `n+1 sha open` are one write under the task flock; each such reader that was spawned then
  gets the verdict `ABSENT superseded by round n+1`. A late vote is ignored because its round is
  no longer the current one. A round already ended gets no second line. The lead gets no `decide` or `stalled` for the superseded round (words: §12, the
  superseded round record).
- The lead gets `decide`/`stalled`. A FAIL also goes to the hand-in seat with every reason. A
  STALLED notice names the next step: a new round with `munsu review <id>`, or `munsu stop <id>`.

**Integrate.** A PASS tells the lead which branch and sha passed, and to integrate them with
its own git, gh or gh-axi: push, PR, merge. For a direct task it says the sha is already on
the task branch in the primary. munsu itself never pushes, and the core does not check the
branch tip at merge time (words: §12, "Anh hoặc lead (Recommended)").

**Stop.** `munsu stop <id> [--seat S] [--discard] [--children stop|reparent]`.
- Unmerged work needs `--discard`. Work is merged once
  `merge-base --is-ancestor <sha> <base branch>` holds in the primary, with the base branch
  ref resolved at stop time. A squash or rebase merge done by hand still needs `--discard`.
  Council and standing tasks need no `--discard`. A direct writer's work is on the task's base
  branch, so it is always merged and never needs `--discard`.
- The unmerged refusal names each branch. A worker with no commit of its own, whose branch
  forks from an unmerged hand-in tip, also says so and names the hand-in seat's branch.
- `--discard` drops only the stopped task's unmerged work, never a live child's (§4 Stopping
  with children). A child's refusal under `--children stop` names the child and its step, then
  ends with "; then run munsu stop <id> <the caller's flags> again", added once by the
  top-level stop (words: §12, the trial 6 council record).
- An unknown seat identity refuses the stop. munsu names the seat and deletes nothing.
- Otherwise it:
  1. saves each screen;
  2. kills each seat whose identity matches;
  3. refuses while a process has its cwd in a tree, never counting the primary;
  4. releases the trees;
  5. deletes local branches and caches without following links;
  6. runs the `stop` apply hooks, passing `discard`;
  7. writes `stop-reason` (`stop`, `discard`, `council`, `parent` or `request`) in the task dir
     and moves the task to `tasks/.done/<id>.<UTC seconds>`.
- For a direct task, the primary keeps every file, commit and branch: stop releases nothing
  there, and `restart` and `--fresh` never reset it. When the primary is dirty, stop prints
  that the uncommitted changes stay for the Human. With `--discard` it prints
  "commits <base sha>..<tip> stay on <branch>; undo by hand (git revert)" when there are any.
  Last, it runs `git switch --no-overwrite-ignore <home>` in the primary, where home is the
  project's `base:` (default `main`), only when the task branch is not home, the primary is
  still on the task branch, and `git status --porcelain` is empty; the flag makes the switch
  fail rather than overwrite an ignored file that home tracks. Otherwise, or when the switch
  fails, it does
  not switch, finishes the stop, and prints why plus `git -C <primary> switch <home>`. It never
  merges, forces, stashes, resets or rewrites history (words: §12, "Duyệt (Recommended)",
  "Đúng, chỉ chuyển nhánh (Recommended)").
- A failed apply leaves a pending-apply record (plugins, `discard`, event ids) in the `.done`
  dir. `stop <id>` finds it and retries only the apply.
- `stop` is idempotent.
- `ls <id>` finds a stopped task through its newest `.done` record, matching the id whole.
- `stop-reason` is `council` for the watcher's stop of a concluded council (§4), `parent` for a
  child stopped by its parent's `--children stop`, `request` for a lead's managed stop (§4),
  `discard` for `--discard`, else `stop`; `ls <id>` reports it.
- `--seat` retires one dynamic seat, but never the hand-in seat. Seat indices are never
  reused.
- `munsu gc [--older D] [--dry-run]` removes each `tasks/.done/<id>.<UTC seconds>` dir
  stamped more than D ago (default 720h, 30 days) whose `task.yaml` names that id, and prints
  what it removed. It never removes one holding a pending-apply record, a name of another
  form, or a link. A negative D refuses (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").

## 4. Layouts

A task has one layout. Built-in layouts are embedded, and `~/.munsu/layouts/<name>.yaml`
overrides one with the same name. Layouts are parsed with `go.yaml.in/yaml/v3` and
`KnownFields(true)`. `layout new`, `edit` and `rm` take names that match
`^[a-z0-9][a-z0-9-]{0,39}$` (§10). Role names match
`^[a-z][a-z0-9]{0,15}$`, and `lead`, `munsu` and `chair` are reserved.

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
  as flags; munsu writes no harness config for them
  (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi");
- `worktree`: overrides the project's provider;
- `project_config: true`: writers only, and turns isolation off;
- `hand_in: true`: the seat whose hand-ins open rounds;
- `fence`: a core key (§2); only `off` has core meaning.

**Config roles.** `config.yaml` sets a role's `harness`, `model` and `effort` where layouts
leave them out, by role name across every layout, in the defaults or per project:

```yaml
defaults:
  roles:
    reviewer: {harness: [pi, claude], effort: high}
projects:
  app:
    roles:
      soldier: {harness: claude, model: opus}
```

A layout's own value wins, then the project's entry, then the defaults'. `check` reports an
entry whose harness is no adapter, or whose `model` or `effort` is not a token (below), as an
error, so `config edit` refuses to write it and `start` refuses it; a role name no layout has
is a warning (words: §12, the inherit records).

**Routing** is derived from the layout.
- `reports_to` edges work both ways and default to `lead`.
- A pane lead reaches every seat. A seat acting as a child's lead reaches only that child's
  writers.
- Readers report only to `lead`.
- `send --dry-run` explains a route. A refused route names `munsu layout show <layout>`, which
  shows the `reports_to` edges; a role that sets none reports to `lead`.

*Borrowed from piggery's `why <from> <to>`.*

**Branches.** A `direct` writer has no branch of its own: it works on the task's base branch
in the primary. Every other writer's branch is `munsu/<id>-<seat>`. A hand-in seat's own
branch forks from the base. A worker's branch forks from the hand-in seat's, which in a direct
task is the base branch, and the hand-in seat merges worker branches from the primary.

**Seat requests.** With `MUNSU_SEAT` set, `spawn`, `start`, `review`, `restart` and `stop`
write `rw/req/<uuid>.yaml` (`kind: spawn|start|manage`) and the watcher acts.
- One consumer validates every request:
  - the filename is a UUID;
  - the file is opened with `O_NOFOLLOW` and refused unless it is a regular file;
  - it is at most 64 KiB;
  - `KnownFields` parses it into the kind's struct;
  - the requester's grant is checked against `layout.yaml`.
- The requester is the seat whose `rw/` holds the request. That identifies it only under an
  isolation plugin (§2, §9).
- The request is consumed by a move under the flock. The result is written into the consumed
  file last, and the requester gets `spawned`, `started`, `managed` or `refused`.
- The command prints the request file and `next`, `munsu inbox --wait --timeout 5m`, where that
  result arrives.
- After a crash, a consumed request with no result gets `refused` ("interrupted").
- Request text only ever reaches a brief.
- A `manage` request from a role without the verb in `can_manage` is refused as
  `role <role> may not manage <verb> on task <id>`, naming its target task. One that names a
  task that does not exist is refused as `task <id> does not exist`, not as a descent failure.
  One that carries a `discard` or `children` key, whatever its value, is refused as "--discard
  and --children are the lead's (never manageable); ask the lead with munsu send lead", with no
  YAML or Go text.
- A refusal of a seat's request never gives a step the seat cannot run in munsu's own words. A
  refusal whose step only the lead can run keeps its reason in a seat's text and ends "ask the
  lead with munsu send lead". These are the unmerged-work `munsu stop <id> --discard` step, the live-children
  `--children` step, the `max_seats` `munsu stop <id> --seat S` step, the `set limits.max_seats`
  layout edit, the `munsu attach` check of an unknown seat identity, a stopped task's pending
  apply, a project or project path that `config.yaml` does not hold or a pane host that is not
  installed, a direct task's primary that is on a detached HEAD, unclean or shared with another
  direct writer, the fence opt-in of a role, a harness below `min_version` or without a live
  pass, a worktree provider that is missing, a layout that does not validate, a role prompt or
  prompts file that is missing or unreadable, an unreadable load average under `max_load`, a
  seat's pane that cannot be closed, and a stop that a seat's tree, a process in it, `lsof` or a
  stop apply blocks. A lead's request keeps
  its step. Every other refusal keeps its own step. A plugin's refusal text and a git error reach
  the seat as they are.
- A request whose work is recorded and then fails to start answers `spawned`, `started` or
  `managed`, and a `restart` answers `refused`, with the seats that did not start and "the lead
  has the cause and the step", never the error text, whose steps the seat may not be able to
  run. The cause and the step go to the lead of the requester's task as a `spawn` notice (§6).

**Dynamic spawning.** `munsu spawn <id> <role> [-m T]` is run by the lead, or by a seat whose
role lists `<role>` in `can_spawn`.
- `-m T` writes the seat's own `seats/<s>/brief.md`, the task brief then T. `$MUNSU_BRIEF`
  names it whenever it exists, else the task brief.
- Recorded writers and dynamic seats, plus the summed reader counts, plus a chair, must fit
  in `max_seats`. Reader slots stay reserved, so rounds always spawn.
- `max_depth` caps the spawn chain.
- Readers, the chair and the hand-in role cannot be spawned.

*Borrowed from piggery manifests and openrig `rig grow`.*

**Validation** runs in `start` and `--dry-run`, and fails closed:
- at most one `hand_in: true` role, with count 1 and `access: write`;
- any write role means exactly one hand-in role and at least one read role;
- read roles have no `reports_to`, `can_spawn` or `project_config`, need an `isolate`
  harness, and use only the core providers `clone` or `git-worktree`, never `direct`;
- the graph has no cycles, and every seat fits in `max_seats`;
- every harness is verified;
- a role's `model` or `effort` is a token of at most 64 bytes, starting with a letter or digit,
  of letters, digits and `._:/@[]-`, and every harness in its list has that adapter key
  (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi");
- `council:` appears only on writer-less layouts;
- standing layouts use only `access: none` roles. `can_start`, `can_manage` and `children:`
  appear only there, and `can_manage` needs `can_start` and holds only review, restart and
  stop.

**Built-ins** set no `harness`, `model` or `effort` on any role, so every seat runs the lead's
harness unless `config.yaml` sets the role's. One `defaults.roles.reviewer.harness: [pi, claude]`
gives every built-in's reviewers a mix of families (words: §12, the inherit records).
- `solo`: a `soldier` and one `reviewer`.
- `council-review`: a `soldier` and three `reviewer`s.
- `squad`: the example above, without the soldier's `harness`. Every seat reports to the lead, so the general supervises the
  soldiers directly and spawns extra ones. By default the soldiers share the sergeant's
  checkout: the `sergeant` partitions the files among the soldiers for their briefs, gives a
  file two soldiers would touch to one of them, commits their work, then hands in. A soldier
  with its own tree gets a branch, which the sergeant merges with `--no-ff` when the general
  says so (one at a time, undone on a failed check).
- `council`: N `advisor` readers vote on the base sha, then `stop`. It runs in one of two
  modes:
  - `vote`: the majority goes to the lead;
  - `synthesis`: a chair weighs every text, does not vote, and sends one text. A chair that
    does not start is absent, so the lead gets every advisor's text instead.
  *Borrowed from piggery `manifests/prompts/council/chair.md`.*

  The watcher runs the `stop` once the lead acks the `council` notice, so the result is read
  before the task moves to `tasks/.done`. A refused stop is logged and tried again. `munsu start`
  acks the notice by default (§3 Start). Every message and preview of a seat's text ends with
  `[whole text: <path>; once <id> stops: <rel> under the record path munsu ls <id> prints]`,
  where `<rel>` is `seats/<seat>/files/<req>.md` for a preview and `seats/<seat>/inbox/<name>`
  for an inbox message: the path is live until the task stops, and after a stop the same file
  sits at `<rel>` under the `tasks/.done/<id>.<UTC seconds>` record that `munsu ls <id>`
  prints, so a report over 2 KiB stays reachable once the council is stopped.
- `scout`: `council` in `vote` mode with one `scout` reader and no writer, so no hand-in and
  no new core code. Its prompt says PASS means "answered" and FAIL or BLOCKED means "could not
  answer", never approval, and the report goes in `munsu done PASS -m`. To act on it, the
  lead starts a new task with the report as the brief.
- `advisor`: `council` in `vote` mode with one `advisor` reader, so the lead gets one go or
  no-go on a decision, PASS for "go ahead" and FAIL for "do not"
  (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").
  *Borrowed from piggery `manifests/advisor.yaml` and `manifests/prompts/advisor/advisor.md`.*

Review on a hand-in always uses the majority rule.

**Standing tasks and child tasks.** Captains are a template built from `standing`,
`can_start`, `can_manage`, `reports_to` and `labels`. No code path knows the words general,
captain, sergeant or soldier.
- **Standing tasks.** `standing: true` means no hand-in and no rounds, running until `stop`.
  An `access: none` seat runs in its own `work/` dir, needs an `isolate` harness, refuses
  `done`, and is exempt from `silent`.
- **Starting a child.** In a `can_start` seat,
  `munsu start <id> --layout L -m T [--project P]` sends `kind: start`. The watcher checks:
  - the id;
  - that the layout is in `children.layouts`;
  - that the project is in `children.projects`, which defaults to the parent's project;
  - at most `children.max` live descendants in the root's tree (default 4);
  - at most `max_tasks` tasks in the home (default 16), counting every task there, finished
    ones awaiting a stop included. It bounds a seat's child start only: a lead `start` and a
    resume are never refused by it. Its refusal, like `children.max`'s, ends with "ask the lead
    to stop one with munsu send lead" (words: §12, the trial 6 council record);
  - a depth of at most the minimum `children.depth` over all ancestors (default 1).

  An existing id that descends from the requester is resumed, not refused. Children on one
  primary with `direct` writers refuse from the second (§3 Start), so children that run in
  parallel need a `worktree:` setting, such as `git-worktree`, for their project or roles.
- **Child data.** A child records `parent:`, plus any `plugin_data` the hooks return. That
  data is written once and survives resume, restart and reparent.
- **Descent** is by seat. A target qualifies only if its `parent:` links reach exactly the
  requesting seat. The same rule governs `<child>/<seat>` addressing.
- **The child's lead** is the parent seat. Its notices go to the captain's inbox, and the
  captain reports up with `send lead`.
- **`can_manage`** is any subset of review, restart and stop, over descendants only.
  - Flags are closed: `restart` takes `--fresh` and `--harness`, and `stop` takes `--seat`.
  - The watcher runs the lead command's own code, including the `restart` rules (§10).
  - `review` runs only after STALLED, or after the head has moved.
  - `--discard`, `--children` and plugin subcommands are never manageable.
  - A `stop` refused for unmerged work reads "<branch> not merged into <base>; merge it, or,
    if it was squash-merged (a squash reads as unmerged), drop the branch with munsu stop <id>
    --discard".
- **Stopping with children.** A task or `--seat` with live children needs
  `--children stop|reparent`.
  - Every child is prechecked, and any refusal refuses the whole command.
  - `stop` recurses. `--discard` never propagates, so a child with unmerged work refuses the
    whole command: the refusal names the first such child and its own `--discard` step, then
    the parent command to run again after it (words: §12, the trial 6 council record).
  - `reparent` makes the root pane the child's lead and keeps its `plugin_data`.
- **Labels.** `labels:` in config renames roles for display. `init` writes
  `labels: {lead: general}`, so every home shows one general: the pane lead. The built-in role
  names carry the rest of the rank theme (captain, sergeant, soldier), in YAML only.

```yaml
name: fleet
standing: true
roles:
  captain: {count: 1, access: none, prompt: captain.md, reports_to: lead,
            can_start: true, can_manage: [review, restart, stop]}
children: {layouts: [solo, council-review, squad, scout], max: 4, depth: 1}
```

## 5. State and recovery

```
~/.munsu/config.yaml           defaults (host, worktree, layout, roles), labels, max_tasks, max_load, prompts,
                               plugins (enabled, disabled, pins); per project: path, base, host,
                               worktree, layout, roles, cache_env, fence, fence_roles, plugin keys
~/.munsu/plugins/<name>/       plugin.yaml and executable (Human-installed)
~/.munsu/secrets/<plugin>/     each plugin's secrets, 0700
~/.munsu/harnesses/, layouts/  user adapter files and layouts
~/.munsu/prompts/              user prompt files that config prompts adds to roles (§3)
~/.munsu/verified.yaml         live passes: harness, version, provider, isolation level, args fingerprint, date
~/.munsu/watch.*               probe, lock, pid, log, and needs: the pane hosts showing "N need you" (§8)
~/.munsu/verify/, verify.lock  harness verify's task, trees and scratch repo (§7); its lock
~/.munsu/t/<8hex>/             seat TMPDIRs (short: some OSes cap socket paths at 104 B)
~/.munsu/cache/, trees/        per-seat caches; git-worktree and clone trees (direct uses the primary)
~/.munsu/tasks/<id>/           task.yaml (uuid, plugin set, plugin_data), layout.yaml,
                               brief.md, round, status/<plugin>
  seats/<s>/                   seat.yaml (provider, wrap and probe results), ident, last.txt,
                               transcript, hold, brief.md, verdict, handin/, req/, inbox/,
                               files/, held/, released/
  seats/<s>/cfg/, rw/, work/   seat-writable: munsu's assets and omp sessions; outbox/ ack/ req/ done busy status;
                               an access: none cwd
  seats/lead/                  the lead's outbox/, inbox/, ack/
```

**Writes.** Each task has one writer at a time, under its flock.
- The watcher re-checks that the task exists, so a racing `stop` wins.
- Ancestor flocks are taken before descendant ones. Inbox links take no flock.
- Whole files go through tmp, fsync and rename.

**Process identity.** munsu records each seat's pid, start time and harness program. `Alive`
and `Kill` compare all three, following piggery's `sameProgram` rule across `exec`. A
mismatch reads as dead and is never signalled: its pane stays open, with a warning naming it,
and a host error reads as unknown.
*Borrowed from piggery `internal/driver/local/recover.go:14-40`.*

**Screens.** Before any kill and on exit, the watcher saves the last 200 lines to `last.txt`.
On tmux a seat's pane stays after its process exits, so the `exit` notice carries the
harness's last screen: the pane sets its own `remain-on-exit` before it execs the seat, so the
Human's tmux config still applies everywhere else. The watcher closes the dead pane after
the notice, and `stop`, `restart` and a respawn under the same tag close one left behind. herdr
closes a pane with its process and has no setting to keep it, so a herdr `exit` notice carries
no screen (words: §12, "Gộp vào PR này (Recommended)").
`ls` shows every round and its reasons.

**Transcript.** A tmux seat's pane pipes all its output into the seat's `transcript` with
`pipe-pane` before it execs the seat. tmux runs `/usr/bin/head -c` for it with only the
munsu-chosen path, quoted, so each spawn appends at most 64 MiB: at the cap `head` exits, the
pipe closes and tmux stops piping, so a chatty seat cannot fill the disk under `~/.munsu`. A
respawn appends again, the file is never trimmed, and it moves with the task to `tasks/.done`,
where it stays greppable. `head` buffers, so a live seat's transcript may lag by a few KiB
until the pane exits. `ls <id>/<seat> --transcript` prints its last MiB in place of the
screen, stripped of control bytes, and refuses without a seat, without a transcript, or when
the transcript is not a regular file.
It is a flag because a transcript can run to megabytes, and a raw `cat` of it would replay
seat-written escape sequences into the Human's terminal (words: §12, "làm 1-9 thêm các giá trị
đáng giá vào luôn đi"). herdr has no server-side pipe: `herdr terminal session observe` is a
client stream that munsu would have to keep running, so a herdr seat keeps no transcript.
*Borrowed from openrig `packages/cli/src/commands/transcript.ts:18`, which has since replaced
`pipe-pane` with a bounded `capture-pane` trail (`packages/daemon/src/domain/transcript-rotation.ts:1-6`).*

**Recovery.** `munsu start <id>` resumes under the flock. A standing task resumes its own
seats first, then its live descendants depth-first.
1. The seat set comes from the layout, `round` and the dynamic seats. Readers of ended
   rounds, and `attention_required` seats, wait for `restart`.
2. Alive seats are left alone, and an unknown seat refuses the respawn.
3. Each tree is adopted through its recorded provider's `Inspect`, then checked with
   `rev-parse HEAD` and `fsck --connectivity-only`. `access: none` seats skip this step.
4. Lock files older than boot are removed.
5. Dead seats respawn. A captain's restart line tells it to run `munsu ls` first.
6. The watcher handles leftover files, and re-delivers `done` and `stop` apply events with no
   terminal result (§9). It does so on the first pass whose `config.yaml` loads, beat pass or
   not, before that pass's file pass; until one loads it waits (§10 *A config.yaml that does not load*).

A starting watcher marks a dead reader of an open round absent, and `restart` then refuses it. A
dead writer is not at risk: its exit is noticed, and it can be restarted afterwards. So while no
watcher runs and a live task has a dead reader of an open round, or a dead council chair, that
nothing has reported (it has no verdict, unconsumed `rw/done`, attention code or exit notice in
the lead inbox), `start`, `send`, `spawn`,
`review` and `restart` start no watcher. Each prints a warning that names the restart step of
every such reader, and says the watcher starts with the restart that leaves none, or with
`inbox --wait`, which always starts it. A watcher that already runs costs no host probe. `doctor`
and `ls` give the watcher step as `restart the dead readers first (a starting watcher marks a
dead reader of an open round absent), then ` and the `inbox` step under the same rule, and
`doctor` lists its seat findings before every `no_watcher`. A `start` that starts no watcher for this reason
waits as `--timeout 0` does, the council default and an explicit `--wait` alike, since nothing could
deliver a message: it checks the inbox once, prints and acks what is there and exits 0, and
exits 3 as a timeout does when nothing is there; either way it prints the warning, and its next
step is the restart steps, not `munsu inbox <id> --wait`, which would start the watcher: the
exit-3 line reads `no message yet; restart the dead readers first: <steps>` and claims no timeout. Exit 0 still means a message was printed.

## 6. Spawning, messaging and wakes

**One spawn path.** Every host runs the constant `munsu exec-seat <task> <seat>`: tmux with
`new-window`, herdr by typing `exec munsu exec-seat …` into a new pane. Nothing that depends
on the seat is ever typed. The hidden `exec-seat`:
1. refuses to run inside a fence, using the `watch.probe` check;
2. builds the env from an allowlist:
   - `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TERM`, `LANG`, `LC_*` and `TZ`;
   - munsu's variables, and a per-seat dir for each `cache_env` name. With `GOMODCACHE`, the
     seat also gets `GOPROXY=file://<Human's GOMODCACHE>/cache/download,<Human's GOPROXY>`
     and `-modcacherw`; a missing private module fails closed;
   - the adapter's `env`, `env_pass` and isolate env;
   - after those, so munsu's value wins, `TMUX_TMPDIR` set to the seat's TMPDIR and
     `HERDR_SOCKET_PATH` to `<TMPDIR>/herdr.sock`, where no server runs: a seat's own tmux or
     herdr call finds none instead of the Human's. Both are core keys, so a plugin's `env`
     naming either is refused (§9);
   - `GIT_CONFIG_NOSYSTEM=1`, with `GIT_CONFIG_GLOBAL` pointing at a munsu-made gitconfig
     that carries the Human's identity and aliases, with `credential.helper` reset;
   - for a writer, `GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_NAME` and
     `GIT_COMMITTER_EMAIL` set to its own identity, `munsu <id>/<seat>` and
     `<seat>@<id>.munsu.invalid`. git's env beats every config, the repo's own included, so the
     hand-in check (§3) can tell the seats' commits apart.

   Everything else is dropped, including harness markers such as `CLAUDECODE`.
3. applies the composed `spawn_wrap` result from watcher-owned `seat.yaml`, read with
   `O_NOFOLLOW` (§9);
4. writes `ident`;
5. execs.

The spawner checks `ident` against the host's pane pid. A seat whose process has already
exited by then is not a spawn failure: the watcher reports it as an exit.

*Borrowed from firstmate `bin/fm-harness.sh:47-156`, generalised to an allowlist.*

**Messages.** `munsu send <to> <text|->` writes into `rw/outbox/`. A caller without
`MUNSU_SEAT` is the lead. The watcher checks the route, then `link(2)`s the message into the
recipient's own `inbox/`. Notices are messages from `munsu`, and their key makes the link
once-only. A key is the kind, the task id and its parts, joined by `_`. `send` refuses a text
that is empty after trimming whitespace, naming `munsu send <to> -` to pipe one, and a text over
256 KiB, the cap `done` has, reading stdin only one byte past it; `--dry-run` skips the first
refusal and keeps the second (words: §12, the trial 5 council record). `send`, `--dry-run`
included, and the watcher refuse a seat other than `lead` that its task has not spawned: the
seat has no `seat.yaml`. The refusal names `munsu ls <id>`, which lists the task's seats, and for
a dynamic seat recorded but never spawned, `munsu start <id>`; the watcher logs it once, removes
the file and makes no seat dir. A retired seat and a reader of an ended round have a seat, so
they are accepted; an index never spawned (`soldier-9`) and a reader of a round not yet open
(`reviewer-1.r2` while round 1 is open) are refused. A reader whose round is recorded but whose
spawn has not yet written its `seat.yaml` is refused the same way until it has, and a retry
succeeds. munsu writes no notice of its own into a reader of an ended round, the chair
excepted, and logs it once; a message the lead sends one is still accepted. `send` also takes a bare seat name that has a `seat.yaml`, a reader of an ended round
included, as it takes the qualified form (words: §12, the unspawned seat record). A name that
is no seat of the layout is refused naming `munsu ls <id>`, and, for `<role>-<i>` of a reader
role, saying that its readers are named `<role>-<i>.r<round>` (words: §12, the trial 5 record).

**Doorbell and ack.** The watcher types one constant line into the pane:
`: munsu message waiting, run munsu inbox`, then Enter. It contains no `;` and carries no
body.
- `munsu inbox [<id>] [--all] [--wait]` prints messages and acks each one.
- An ack is a claim. A reader takes a message's preview, then creates its ack exclusively,
  and an unacked message is printed only by the reader that created the ack. A reader that finds
  the ack made in between, by a concurrent `inbox`, `--wait` or `start` wait, skips the
  message, or with `--all` lists it `acked: true`, so a message is printed unacked once. A
  `--wait` that claimed nothing keeps waiting. A crash between the claim and the print loses
  that print: the message stays acked and `--all` lists it (words: §12, the inbox claim
  record).
- `munsu inbox --wait` polls the same inbox dirs once a second, reading only them and the task
  records that say whether the task still runs; it types into no pane and rings nothing. It
  returns at once if an unacked message waits, else when one lands, then prints and acks as
  above. A lead's wait first calls the same start as the lead calls of §6 Watcher, once, after
  it has found a live box and before it reads or acks, so a stopped watcher comes back; a seat's
  wait never does, a wait with no live task starts nothing and keeps its error, an error from
  the start ends the wait with exit 1 before any ack, and a watcher that dies during a wait
  costs that wait its timeout. `munsu start` reuses this wait for one task's lead box (§3
  Start) and does not start the watcher again. With `--all` only
  a message the wait claims ends it. It ends with an error if the task is stopped or gone, and
  after `--timeout` (default 10m) it exits 3, printing nothing on stdout and `no message
  arrived` with its next step on stderr (words: §12, the inbox wait record). `--timeout`
  without `--wait` is refused before anything is read; `--wait --timeout 0` reads once (words:
  §12, the inbox timeout record).
- Each body is framed as seat-authored data, stripped of control bytes, and capped at 2 KiB
  plus the file path.
- A message is delivered only once its ack exists.

**Re-ring ladder.**
- Unacked messages are rung again at 90s, three times.
- Then `undelivered` goes to the recipient's own task lead, up the tree to the root pane. It
  never goes back to the same seat, and at most once per seat per hour. Its key is the task
  id, the seat, the seat's generation and the first 12 hex digits of the sha256 of the sorted
  names of the unacked mail, so a restarted watcher links the same key and runs no `notice`
  hook again, and new mail gives a new key (words: §12, the trial 5 council record).
- A busy hold escalates after `silent_after`.
- A dead endpoint, including a retired seat and a reader of an ended round, escalates at once.
  For a reader of an ended round the notice reads "it belongs to ended round N, which never
  runs again; its mail stays in <home>/tasks/<id>/seats/<seat>/inbox/ (the real path) and is
  not carried to a new round, so send it again to the new round's reader". The notice for a
  live seat says "Look with munsu ls <id>/<seat>", since a lead is often not on a terminal.
  Only a pane lead gets `Notify`.
- In a reader of an ended round only mail the lead sent, named by a uuid, is rung, escalated
  and counted by `ls`: the refusals and notices munsu wrote into it while its round was open
  are not waiting for it.

**Ring guards.** No pane is rung before its first hook state or ready marker, while an
attention marker shows, while its composer is proven pending, or while its seat is on hold
(below). The lead pane is never rung: it always gets `Notify`, whatever the adapters. The lead
pane is never scanned for attention.
*Borrowed from firstmate `bin/fm-task-inbox-lib.sh:325-389`.*

This is a design choice, not a gap (Human, 2026-10-20). munsu does not know which harness runs
in the lead pane, so it can never prove the lead's composer empty, and a user adapter's
composer markers would get a claude lead typed into mid-turn. Composer markers are also read
off the screen, so a UI change breaks them.

**Hold.** `munsu hold <id>/<seat>` puts a seat on hold so the Human can type in its pane, and
`munsu hold --off <id>/<seat>` ends it. While a seat is held, the watcher never rings its live
pane, and its unacked mail waits without climbing the ladder, which starts over when the hold
ends. A held seat whose pane is dead, or that is retired, is still a dead endpoint and
escalates at once (words: §12, "B: có, báo lead ngay (Recommended)").
Its messages stay in its inbox, and `ls` shows the hold. A hold is set only by hand (words:
§12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").
*Borrowed from openrig `packages/cli/src/commands/seat.ts:304-351`.*

**Mail cap.** A seat may send 10 messages a minute. The watcher moves the rest into
`seats/<s>/held/`, neither delivered nor dropped, and the root pane lead gets one notice per
hold, naming that dir: a child's notice climbs past the parent seats, which cannot release. The Human delivers them with `munsu release <id>/<seat>`, which moves them to
`released/`; the watcher delivers those past the cap. The cap is fixed, the count restarts
with the watcher, and munsu's notices and the lead's messages are never capped (words: §12,
"làm 1-9 thêm các giá trị đáng giá vào luôn đi").
*Borrowed from piggery `internal/core/limits.go:20-69`.*

`hold` and `release` are lead-only: in a seat they refuse and name `munsu send lead`. Both
refuse a name that is not one of the task's seats (words: §12, "làm 1-9 thêm các giá trị đáng
giá vào luôn đi").

| Notice | When | To |
|---|---|---|
| `exit`, `attention`, `silent` | a seat exits on its own, hits a code, or goes quiet | lead |
| `spawned`, `started`, `managed`, `refused` | a seat request finishes | requester |
| `decide`, `stalled`, `council` | a round or council ends, but not a round a newer round supersedes (§3 Review round) | lead; hand-in seat on FAIL |
| `undelivered` | the ladder runs out | recipient's task lead, up the tree |
| `spawn` | a reader of a new round, a seat spawned by request, or a seat of a managed `review` or `restart`, or a child started by request, did not start | lead; the requester's lead for a managed or start request |
| `close` | a managed `review` or `restart` hits a failure of its round other than a seat that did not start, such as an old reader that did not close | the requester's lead |
| `held` | a seat's mail starts a hold over the mail cap | the root pane lead |
| plugin kinds | a hook returns notices (§9) | task seats or lead, never a reader (words: pending Human approval of this spec) |

A `spawn` notice names the seat, the cause (the error text, stripped of control bytes) and the
seat's `dead_step`. It is keyed by task, seat and generation, so one attempt posts once. A reader
that did not start is not marked absent at once: with no ident it has no pane to poll, so the
pane pass marks it absent with `review_timeout` once its round passes it, as for any reader, or
the lead's step ends the round first. A chair that does not start keeps its absent path and
posts no `spawn` notice, since the council notice carries the cause. A managed `review` or
`restart` posts one per seat that did not start, and another failure of the round, such as an old
reader that did not close, a `close` notice of its own, which names the task and the cause and
ends "check it with munsu ls <id>"; it is keyed by task, round number and a hash of the cause, so
the same failure in one round posts once and the same text in two rounds posts twice. A `start`
request for a child posts one `spawn` notice per seat of the child that did not start, as above;
each goes to the lead of the requester's task, since the result to the requester carries neither
(§4 Seat requests).

Every `decide`, `stalled` and `council` notice to the lead states the tally on one line after
its first sentence: the count of each verdict (PASS, FAIL, BLOCKED, ABSENT, and readers with
no verdict), N, and the thresholds the §3 majority rule applied. The hand-in seat's `decide`
does not carry it. A FAIL `decide` to the lead says in one clause that the hand-in seat got the
reasons too. A synthesis council's notice that carries the chair's synthesis then lists
each advisor's verdict with the first line of its reason, or ABSENT with its cause, and the
chair's message carries the same tally line. A notice that would pass the 256 KiB message cap is cut, says so
and points to `munsu ls <id>`.

The first time an `exit`, `attention`, `silent`, `decide`, `stalled`, `council`,
`undelivered`, `held`, `spawn` or `close` notice is linked into the pane lead's inbox, the watcher also runs the `notice`
hook (§9), so a plugin can reach the Human away from the terminal (words: §12, "làm 1-9
thêm các giá trị đáng giá vào luôn đi").

**Watcher.**
- Only callers without `MUNSU_SEAT` start it, detached with `setsid`. `munsu watch`, with or
  without `--once`, refuses in a seat before it runs, so it writes nothing, `watch.pid`
  included, and names `munsu send lead` (words: §12, the trial 5 council record).
- It exits at once if it cannot create `watch.probe`.
- It holds `watch.lock` and writes a heartbeat.
- A lead call that finds a different binary version restarts it.
- It polls files every 1s, and panes and `tick` hooks every 30s.
- Each pass first reads `config.yaml`. When its bytes differ from the ones the watcher's view
  came from, the watcher parses them and replaces its config and plugin host; unchanged bytes
  keep the host and its exec-hash cache. A hook goroutine keeps the host it started with. A
  file that does not load makes the pass write only the beat and run the idle exit; the
  watcher logs "config.yaml does not load: <error>; the watcher acts on nothing until it
  does; fix it with munsu config edit --editor, then run munsu check" once per distinct error,
  and the first pass that loads again logs "config.yaml loads again", so a later break logs
  again even with the same error. It never falls back to the old view (words: §12, the trial 5 council record).
  `munsu watch` starts on a `config.yaml` that does not load: it holds the lock, writes the beat,
  logs that line and acts on nothing (§10 *A config.yaml that does not load*).
- It exits after a pass that began with no name under `tasks/` without a leading dot, so that
  pass sends the sidebar clear, once its `notice` hooks finish and `tasks/` is still idle. The
  names are counted raw, so a task dir still being written or one that fails to load keeps it
  up, and so does a `tasks/` it cannot read. It frees `watch.lock` and never deletes it, and
  keeps `watch.pid` and `watch.beat`.
- After it frees `watch.lock` it reads `tasks/` once more and, if a task appeared, starts a
  successor the way a lead call does. A task dir is made before its lead call probes the lock:
  the probe either saw the lock held, so the re-read sees the dir, or saw it free, so the call
  starts the watcher itself. A duplicate finds `watch.lock` held and exits.
- A lead call that finds `watch.beat` naming a process that no longer exists starts a watcher.
- `start`, `spawn`, `send`, `review` and `restart` start it except while a dead reader of an open round is unreported
  (§5 Recovery), and `inbox --wait` always does, once per call, after it has found a live box and
  before it reads or acks (§6 Doorbell and ack). A seat's call, plain `inbox`, `ls`, the
  dashboard and `doctor` never do (words: §12, the watcher liveness record).

## 7. Harness adapter files

A harness is one YAML file, parsed with `KnownFields(true)`. The built-in files are claude,
pi, codex, opencode, grok, omp, cursor-agent and gemini. A user file overrides a built-in of
the same name. Every file needs a live pass on this machine before use.

**Argv** is built in this order:
1. `command`
2. the session flags
3. `approval`
4. `args`
5. the adapter's `model` and `effort` keys, each only when the role sets it
   (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi")
6. the role's `args`
7. `deny_tools`
8. `isolate.argv`
9. `prompt_arg`

`deny_tools` and `isolate.argv` come after the role's `args`, so a flag a role repeats is
followed by theirs. omp merges repeated `--config` overlays in argv order, a later file winning
per key (read in omp's bundled `cli.js`), so a role's `--config` cannot undo the deny or
isolate overlays (Supervisor 3d61478, 2026-10-23: a tightening, no new refusal).

Placeholders are `{session}` (a UUID), `{cwd}`, `{prompt}`, `{cfg}` (the seat's `cfg/`),
`{model}`, `{effort}` and `{asset:f}`; assets are written into `cfg/`. A spawn whose role sets
a `model` or `effort` the adapter has no key for is refused
(words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"). The floor is a fresh spawn with the
brief plus a restart line.
`session_dir` is a path template that must hold a session file before a resume; only omp sets
it. `models_cmd` lists the models a harness offers, as a JSON `{"models": [{"selector"}]}`
object or a table whose first two columns are provider and model under a header line, bounded
at 5s, and a failure lists none. `efforts` lists the effort tokens it takes. Both only feed the
suggestions of `layout edit` and `config edit`; validation enforces neither (words: §12, the
layout commands record).
*Borrowed from openrig `domain/agent-app-presets.ts:44-53`.*

**Isolation.** `isolate` makes a harness ignore project-local config. It always applies to
readers and `access: none` seats, and to writers unless `project_config: true`. Its `plant`
asset seeds project hooks, MCP servers, extensions and tools, the things that run code, and
the live pass proves none of them run. Skills, rules and Claude's project prompt files are
content a model may read; the live pass cannot prove them inert, so they are an accepted
exposure (§2; words: §12, "P-A: xóa các vector đó (Recommended)",
"Sửa spec thành phơi nhiễm đã chấp nhận (Recommended)").
*Borrowed from piggery `internal/driver/local/claude.go:171-185`.*

**Attention codes** come from a closed set: `trust_gate`, `hook_trust_gate`, `update_gate`,
`login_required`, `mcp_gate`, `bypass_consent_gate`, `resume_menu`, `session_not_found`,
`model_unavailable` and `usage_limit`
(words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").
- Markers match only in the bottom 12 lines. They match from spawn through the first poll that
  sees a hook state, ready match or ack, which still matches its own screen, and once more at
  exit (words: §12, "nếu chạy lệnh claude bị fail thì báo lại"). `usage_limit` is the
  exception: a spent quota shows mid-session, and a resumed seat redraws an old one, so its
  markers match on any pane poll whose hook state is a turn's end of this generation, `done` or
  `failed`, and on no other poll, the start window and exit included
  (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").
- Every code is `attention_required`: the lead gets the evidence, and the Human runs `attach`,
  then `restart`. munsu never restarts a seat on its own: an exit within 30s gets the `exit`
  notice at once (words: §12, "Bỏ retry, thoát sớm là báo luôn (Recommended)"), and
  `session_not_found` is reported like any other code (words: §12, "Bỏ, báo lead (Recommended)").
- munsu never sends bare keys. Modals are disabled in config.

*Borrowed from openrig `domain/runtime-adapter.ts:74-111`.*

**Busy state.** Hooks write `rw/busy` as `gen=<MUNSU_GEN> state=busy|idle|done|failed`: `idle`
at session start, `busy` when a turn starts, `done` when it ends, which reads as idle. A
foreign `gen`, or missing data, reads as unknown, and unknown is never idle. Distinctive
`ready:` markers are the fallback. claude runs `StopFailure`, not `Stop`, on a turn an API
error ended, such as a spent quota; its hook writes `failed`, which reads as unknown
(words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").
*Borrowed from firstmate `bin/fm-busy-lib.sh:1-60`.*

**Verification.**
- `start` refuses a version below `min_version`, or a harness with no live pass. A pass at
  another version only warns.
- A pass covers a role's provider, isolation level and args fingerprint: the first 12 hex
  digits of the sha256 of the role's `args` joined by NUL bytes. `start` accepts only a pass
  whose fingerprint matches, so changing a role's `args` needs a new pass; `model` and `effort`
  are not part of it. The fingerprint covers the argv, not the content of a file the args name
  (words: §12, the args record).
- `munsu harness verify <name> [--layout L]` runs the adapter in a scratch repo, once per
  provider, isolation level and args fingerprint of the roles that run it in layout L, default
  the project's layout, after the config roles (§4), with that role's `args`, `model` and
  `effort`, and refuses when no role runs it. A role with no harness then runs every adapter,
  since any lead's harness may run it.
- A pass runs in fixed paths, so the Human answers a folder trust prompt once per path: the
  task in `~/.munsu/verify/task`, the scratch repo, which is a `direct` writer's cwd, in
  `~/.munsu/verify/repo`, and every other seat's tree in `~/.munsu/verify/trees/<seat>`, named
  by its layout seat, never by the random task id. A worktree plugin gets that path as `dest`;
  a plugin tree must lie under the task's trees dir (§8 Containment), and its seat's cwd stays
  fixed only if the plugin keeps it at `dest`. A run first ends the seats an interrupted run
  left there, through the identity-checked kill, and refuses, naming the pid, a seat whose
  identity it cannot read. It refuses an earlier run it cannot read, reach or tear down: a
  `task.yaml` that holds no verify id or does not parse, a task that does not load, a pane host
  that is not installed, since its server may still hold live panes, or a failed kill, tree
  release or branch delete. Teardown, a failed pass's included, first ends each seat's process
  group while its recorded identity proves the pid is still the seat's process, so what a seat
  that ignored its pane's hangup left running in a tree cannot block the next run; a pid that
  is gone or that another process holds is never signalled. That refusal, and a run's own failed teardown, names the earlier
  seats' pids it can read and tells the Human to end them, `rm -r` the verify dir and run
  again; munsu keeps the verify dir then. A `seat.yaml` path it cannot prove contained (§8
  Containment) is refused before any kill, naming that `seat.yaml` to correct before running
  again. Otherwise it removes `~/.munsu/verify` whole, refusing it when it is a symlink and
  unlinking, never following, a symlink inside it, and teardown removes it again. A run holds
  `~/.munsu/verify.lock`, outside `verify/`, and a second `harness verify` refuses while it is
  held. Every command that loads a task, `munsu inbox` in a seat included, refuses one whose
  `task.yaml` holds another id, so a seat left from an earlier run cannot act on the next run's
  task through them (words: §12, "sửa harness verify luôn"; §12, "Duyệt cả lô
  (Recommended)").
- A trusted fixed path leaves claude's plant check meaningful: every pass is isolated, and
  claude's `isolate` passes `--setting-sources user --strict-mcp-config`, so the plant's
  project settings and `.mcp.json` never load, trusted or not; a role's args come before
  those flags (§7 Argv). pi and omp rest on their own `isolate` flags, and codex has no plant.
- A pass is always taken isolated, and `start` accepts it for a `project_config: true` writer,
  which runs without `isolate`: an accepted exposure (§2; words: §12, "B: ghi vào spec là phơi
  nhiễm đã chấp nhận (Recommended)").
- A pass needs four things:
  1. the `seat_probe` hooks pass;
  2. the seat reaches idle without an attention code; a `trust_gate` waits, within the same
     bound, for the Human to answer it at the seat (words: §12, "V1: verify chờ anh/chị bấm
     (Recommended)");
  3. after a ring, it runs `munsu inbox`, touches a file and replies;
  4. no planted file runs.
- A failed idle or ring check carries the bottom 12 lines of the seat's screen, and the refusal
  says that a failure the harness prints there, such as a login, API key, model or quota error,
  is the user's to fix in that harness's own config, which munsu never changes. When only
  `seat_probe` failed, no seat ran and there is no screen, so the refusal says to fix the failed
  check above instead. Every screen
  munsu passes on, in a check or a notice, has key-like strings redacted: a value after a key
  label that is quoted, mixes letters and digits in 6 or more characters, or runs 16 or more;
  the value after a key flag, Bearer or Basic; a known key prefix with a digit in its body;
  JWTs; and opaque runs of 40 or more letters and digits other than a git sha. A status word
  or a number after a label, such as "not set" or "64000", stays (words: §12, the harness
  failure record).

```yaml
name: claude
version_cmd: [claude, --version]
min_version: "2.1.300"
command: [claude]
session_new: [--session-id, "{session}"]
session_resume: [--resume, "{session}"]
approval: [--permission-mode, bypassPermissions]
deny_tools: [--disallowedTools, AskUserQuestion, Agent, SendMessage, CronCreate,
             ScheduleWakeup, Monitor, RemoteTrigger, EnterWorktree, ExitWorktree,
             EnterPlanMode, ExitPlanMode, PushNotification]
isolate:
  argv: [--setting-sources, user, --strict-mcp-config, --mcp-config, "{asset:empty-mcp.json}"]
  plant: "{asset:claude-plant/}"
args: [--settings, "{asset:claude-busy.json}"]
model: [--model, "{model}"]
effort: [--effort, "{effort}"]
efforts: [low, medium, high, xhigh, max]
prompt_arg: [--, "{prompt}"]
env: {DISABLE_AUTOUPDATER: "1", CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION: "false"}
composer: {border: "", pending: []}
attention:
  trust_gate: ["Yes, I trust this folder"]
  login_required: ["Not logged in · Run /login"]
  session_not_found: ["No conversation found"]
  usage_limit: ["You've hit your session limit", "You've hit your weekly limit",
                "You've hit your Opus limit", "You've hit your Sonnet limit",
                "You've hit your Fable limit", "You've hit your usage limit",
                "You've hit your limit", "You're out of usage credits", "You're out of extra usage"]
```

claude's `usage_limit` markers are its own limit lines, not its `You've hit your fast limit`
notice, after which it goes on at standard speed.

**pi** has the same shape:
- `--session-id` for both session flags;
- `--exclude-tools ask_user_question`;
- isolate `--no-approve --no-mcp`;
- busy state from `-e {asset:pi-busy.ts}`;
- `--model {model}` and `--thinking {effort}`, `efforts` `off minimal low medium high xhigh
  max`, and `models_cmd: [pi, --list-models]`;
- `usage_limit` markers from the terminal quota errors its bundle prints, such as "You have hit
  your ChatGPT usage limit" and `insufficient_quota`, never a rate limit it retries.

**omp** has the same shape as pi:
- sessions live in the seat's own dir: `session_new` is `--session-dir {cfg}/sessions`, and
  `session_resume` adds `--continue`. A seat's resume is refused, before omp runs, when that
  dir is missing or holds no session file: `continue` would start an empty session and drop
  the seat's history silently. The refusal prints `munsu restart <id>/<seat> --fresh`.
  (words: §12, "Duyệt cả 3 mục, kể cả refusal resume")
- the ask tool is denied in every seat by `--config {asset:omp-deny.yml}` (`ask.enabled:
  false`); the live pass proves the tool is gone.
- isolate adds `mcp.enableProjectConfig: false`, `disabledProviders` for the project-config
  discovery providers and `startup.checkUpdate: false`.
- omp cannot be isolated from the repo. Three routes run the repo's code in any omp seat,
  readers included, and are accepted exposures (§2) that the plant leaves out:
  - the project's plugins (`<repo>/.omp/plugins`), which omp always loads and has no switch
    for (words: §12, "không cần siết");
  - the language servers a repo's `.lsp.json` declares, started when a seat writes a file
    (words: §12, "Không chặn, ghi là phơi nhiễm");
  - the project's settings (`.omp/config.yml`, `.claude/settings.json`), which load before
    `disabledProviders` applies, so a key such as `shellPath` runs the repo's script (words:
    §12, "Ghi là phơi nhiễm (Recommended)").

  isolate stops only extensions, hooks, MCP, rules and tools.
- busy state from `-e {asset:omp-busy.ts}`; `agent_end` writes `done` only when the agent will
  not continue.
- `--model {model}` and `--thinking {effort}`, `efforts` as pi's plus `auto`, and
  `models_cmd: [omp, models, --json]`.
- only `usage_limit` markers, "You have hit your ChatGPT usage limit" and `insufficient_quota`
  (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"). No other code has one: with
  `--continue` omp never prints its session errors, and a broad marker such as "not found."
  would match other errors and restart the seat fresh (words: §12, "Bỏ cả hai (Recommended)").

**Harness config.** munsu prepares, copies and links nothing of a harness: it calls the
harness CLI, which reads the Human's own config from its default place (`~/.claude`,
`~/.pi/agent`, `~/.omp/agent`; the env allowlist drops variables that move it), and munsu adds
only its own assets as flags. It never logs a harness in or handles its auth. A failing command
is reported: an exit sends the lead the `exit` notice, and a screen that waits on the Human,
such as a trust or login prompt, is `attention_required` (words: §12, "không copy gì từ harness
cả, chỉ gọi cli hoặc acp lên thui", "harness không quan tâm tới login, gọi theo config và chạy,
nếu nó fail thì báo").
munsu never skips claude's folder trust prompt, by flag, env or config write: every claude seat
in an untrusted folder stops at it, the lead gets `trust_gate`, and the Human attaches and
answers it (words: §12, "S3: bấm tay từng seat").

| Harness | Key argv and env | Isolate | Readers |
|---|---|---|---|
| omp | `--auto-approve --cwd {cwd}`, `OMP_SKIP_SETUP=1` | `--no-extensions --no-skills --no-rules --config {asset:omp-isolate.yml}` | after a plant pass |
| gemini | `-y`, `GEMINI_CLI_SYSTEM_SETTINGS_PATH={asset}` | `--skip-trust` | after a plant pass |
| codex | `--dangerously-bypass-approvals-and-sandbox --disable hooks -c notify=[…]` | none | write-only |
| opencode | `OPENCODE_CONFIG_CONTENT={"permission":{"*":"allow"}}`, `--prompt` | none yet | write-only |
| grok | `--always-approve` | none yet | write-only |
| cursor-agent | `--trust --yolo --workspace {cwd}` (never `-w`) | none yet | write-only |

The gemini, opencode, grok and cursor-agent rows are open work, deferred past M3 (Human,
2026-10-20): none of them ships a file yet. codex ships a file without a live pass, so `start`
refuses it until the Human takes one
(words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"):
- sessions: codex mints its own session id and takes no preset one, and resuming one needs
  that id from codex's own state, which munsu never reads. Every codex spawn, a resume included,
  is the floor.
- busy state: `-c notify=["/bin/sh", "-c", …]` writes `done` when a turn ends, through an inline
  `/bin/sh`, never a file in `cfg/`. codex reports no turn start once hooks are off, so a seat
  reads idle through its next turn: a ring may land mid-turn, and a hung turn is never `silent`.
- the tools that start agents, apps and goals are off by `-c` (`agents.enabled=false`,
  `features.apps=false`, `features.goals=false`), and `-c check_for_update_on_startup=false`
  turns off the update modal.
- `--model {model}` and `-c model_reasoning_effort="{effort}"`.
- markers for `trust_gate`, `update_gate`, `login_required`, `model_unavailable` and
  `usage_limit`.

*Borrowed from piggery `internal/driver/local/profiles.go:53-54` and openrig
`domain/native-resume-probe.ts:52-85,177-235,413-436`.*

## 8. Pane hosts and worktree providers

**Pane interface:**
- `Spawn` (on tmux it also starts the seat's transcript, §5)
- `Alive` (alive, dead or unknown)
- `Read`
- `Ring`
- `Notify`
- `Kill` (identity-checked; closes the pane; a dead tmux pane holds no process to check)
- `Attach`, and `AttachCmd`, the shell line `Attach` runs, which `harness verify` prints for a
  `trust_gate`
- `Adopt` (the lead pane)

Every call resolves the tag to a pane id first. Every call but `Attach`'s terminal hand-over
has 10 seconds to answer; one that does not is a failed call (words: §12, "10 giây
(Recommended)").

| Host | Seats | Tag | Lead | Attach |
|---|---|---|---|---|
| tmux | private socket `tmux -L munsu`, one window per seat | `@munsu_seat` | `$TMUX_PANE` (`@munsu_lead`) | `select-window`, `attach` |
| herdr | the recorded munsu workspace (`pane split`, `pane run`) | pane label, never the title | `$HERDR_PANE_ID` | `workspace focus`, `pane zoom` |

tmux must be 3.3 or later, for `remain-on-exit-format` (§5); munsu does not check the version.
On an older tmux every tmux seat fails at spawn: it writes no `ident`, and the spawn reports
that, without the seat's screen (words: §12, "T1: ghi yêu cầu vào spec (Recommended)").

- **Choosing a host.** `init` picks herdr when it is present. `doctor` and `start` refuse a
  missing host binary.
- **From a seat.** With `MUNSU_SEAT` set, munsu builds no pane host: the call refuses with
  "a seat cannot reach munsu's pane server; read a seat's screen with munsu ls <id>/<seat>,
  or ask the lead with munsu send lead". `attach` and `harness verify` refuse that way
  before any write, `ls` and `doctor`'s stuck-state checks read their panes as unknown or
  skip them, and `doctor`'s install check, which only looks for the binary, still runs (words:
  §12, the herdr seat record).
- **herdr workspace.** munsu records the workspace it creates on each herdr server, keyed by
  `HERDR_SOCKET_PATH`, in `~/.munsu/herdr.yaml` (format `munsu-herdr/1`), and puts seats
  only there. Its `munsu` label is for readers: anyone can label a workspace, so a workspace
  labelled `munsu` without the record is never used or touched. A record that does not parse
  refuses every seat call, since it cannot say which workspace is munsu's; the Human removes
  it once no munsu seat runs.
  Only a spawn writes the record, and every spawn holds `~/.munsu/spawn.lock`, so the
  record is safe only while spawns stay serialized under that lock.
- **herdr sidebar.** On herdr the watcher shows each seat's status (§3) beside its pane, as
  `herdr pane report-metadata <pane> --source munsu` with the tokens `summary` (the status
  text, or `needs you: <code>` for an attention code) and `progress` (the percent), and
  "N need you" as the `summary` token of the recorded workspace through
  `herdr workspace report-metadata`. It sends a value only when it changes, and a failed call
  logs one line and is not tried again until the value changes. tmux has no sidebar and shows
  nothing (words: §12, "nếu cái gì tốt thì cứ thêm").
  *Borrowed from herdr-projects `crates/flow/src/flow/sidebar.rs:21-50`.*
- **herdr live check.** It verifies that the recorded program is the harness, that labels
  resist OSC output, and that pane ids are never reused.
- **Out of scope:** zellij, cmux and orca, which lack per-pane tags.

**Worktree provider interface:** `Acquire`, `Release` and `Inspect` (the path, git dir and
common dir). Adopting a tree is `Inspect` plus the core's `rev-parse` and `fsck`. The core
ships three providers, and plugins add more, such as `treehouse`, through the `worktree` hook.
A writer gets the role's `worktree:`, else the project's, else `defaults.worktree`, else
`direct`. Readers use only `clone` or `git-worktree`.

| Provider | Acquire | Notes |
|---|---|---|
| `direct` (writer default) | nothing: the tree is the primary itself | Release does nothing; writers share the primary's branch (§4 Branches) |
| `git-worktree` (opt-in) | `git worktree add` | shares the primary's common dir |
| `clone` (reader default) | `git clone --shared --no-checkout` (never hardlinked), then munsu checks out the round sha | reads the primary through alternates and writes only its own store. Writer branches reach the primary by a watcher fetch plus a tip check |

- munsu runs git as `git -c core.hooksPath=/dev/null -c core.fsmonitor=false`, without cache
  variables, and only in the primary, in writer trees, and in a reader clone it has just made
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
link and never leaves the root (words: §12, "Duyệt, thêm guard (Recommended)"). A root must
be a real dir: when one is a link the refusal names the root, not `seat.yaml`, so `t/`,
`cache/` and `trees/<id>/` cannot be links, while the home and `trees/` can. The roots:
- a `git-worktree`, `clone` or plugin tree: the task's trees dir, `trees/<id>/` (for a harness
  verify, `verify/trees/`). A provider that returns a tree outside it refuses the spawn. A
  `git-worktree` or `clone` tree must be exactly `<seat>` there (words: §12, "Duyệt cả lô
  (Recommended)");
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
hooks: [start, spawn_wrap, done, tick, stop, doctor]
config: {repo: string}
platforms: [darwin, linux]
isolation: false                  # true only for an isolation plugin (below)
levels: []                        # an isolation plugin's levels, loosest first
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
  - Commands also get the round rows (n, sha, outcome) and the hand-in seat's branch.
- It reads one JSON object from stdout: `ok` or `refuse` with a reason, plus hook-specific
  fields.
- Optional output fields: `notices`, `plugin_data` (`start` only, written once into the
  task), `status` (`tick` only, one line of at most 200 bytes shown by `ls`), and
  `then: stop` (commands only).
- Each plugin runs in its own process group. Timeouts are declared per hook in the manifest
  and capped by the core: 30s by default, at most 60s for a hook (`seat_probe` included,
  whose hang-counts-as-refused steps must fit inside it) and 10m for a command. A timeout
  kills the group.
- Hooks run outside the task flock. munsu records the result under the flock after the
  task-exists re-check, and discards a result that lost to `stop`.
- A timeout or a non-zero exit is a per-call failure, handled by the hook's own rule: a
  fail-closed hook refuses that one call (a `seat_probe` timeout refuses that spawn only),
  `done` retries, and `tick` and `notice` fail open. It never quarantines.
- Malformed output, or output that violates the contract (for example forbidden env keys), is
  an integrity failure, which quarantines the plugin.
- When a seat runs a plugin command, the plugin runs inside that seat's fence.

**Plugin rules.** Every plugin must uphold "a seat never plants what runs unfenced" (§2):
- every git call uses `git_argv` (`core.hooksPath=/dev/null`, `core.fsmonitor=false`,
  `credential.helper=`);
- only rev-parsed shas go into git commands;
- secrets live only under `~/.munsu/secrets/<plugin>/`;
- notices are untrusted data. The core frames them, strips control bytes, caps each at 2 KiB,
  and delivers them only to the event's task seats or its lead, never to a reader (words:
  pending Human approval of this spec).

**Hooks:**

| Hook | Called | Output | On error | Several plugins |
|---|---|---|---|---|
| `start` | on task creation only, never on resume | ok or refuse, `plugin_data` | fail closed | all run; any refusal refuses |
| `spawn_wrap` | before each spawn | others: `env`, `gitconfig`; isolation: wrapper argv prefix, `fenced`, `level` | fail closed: no spawn | others in order, the isolation plugin last |
| `seat_probe` | before each seat is trusted, and in `harness verify` | pass or fail with evidence | fail closed | all must pass |
| `done` | hand-in seat's hand-in, before the round | ok, refuse, or retry | fail closed; `retry` backs off | all run in order; first refusal stops |
| `tick` | every 30s per live task | notices, `status` | fail open, logged; never replayed | all run |
| `notice` | once per core notice of §6's notice-hook kinds linked into the pane lead's inbox, off the watcher loop; context: the task the notice is about, its project, the seat for `exit`, `attention`, `silent`, `undelivered`, `held` and `spawn` (else empty; a `spawn` notice for a managed or start request is about another task's seat), kind, key, and the text under `seat_text` | ok; no notices | fail open, logged; never replayed | all run |
| `stop` | after local cleanup, with `discard` | ok or refuse | pending-apply record | all run |
| `doctor` | `munsu doctor` and `plugin doctor` | checks | reported | all run |
| `worktree` | `op: acquire\|release\|inspect` for the provider the plugin names | path, git dir, common dir | fail closed | exactly one plugin per provider name |

**`spawn_wrap` composition.** Non-isolation plugins return only `env` and `gitconfig`
entries. The core merges them and refuses a collision or any plugin that sets `GIT_CONFIG_*`,
`PATH` or `HOME` (words: pending Human approval of this spec). `gitconfig` entries are
appended to the munsu-made gitconfig after its `credential.helper` reset. The isolation
plugin then gets the composed context and returns a wrapper prefix, and the core execs
exactly that prefix plus the argv. The composed result and the `seat_probe` result are stored
in watcher-owned `seats/<s>/seat.yaml`, never in `rw/` or `cfg/`.

**Isolation contract.** An isolation plugin declares `isolation: true` and its `levels`,
loosest first. At most one is enabled per project, and it must implement `seat_probe`; enable
refuses otherwise (words: pending Human approval of this spec). Only it may return `fenced`
and `level`. The core enforces the §2 opt-in from the final `fenced` value plus config.

**Levels.** The core resolves each seat's level and passes it in the context. The level is
the strictest of:
- the project's `fence:`;
- the role's `fence:`;
- the child's `fence_floor`, which the core records once in `task.yaml` at a child's `start`
  from the requesting seat's reported level;
- for readers, the plugin's strictest level, unless the reader opt-in applies.

A floor wins over the opt-in, raising the seat, and `ls` reports it. A reader is never looser
than the hand-in role unless its explicit per-role opt-in applies; a floor still wins over
that. A `spawn_wrap` result whose `level` differs from the resolved level blocks the spawn
(words: pending Human approval of this spec).

The core gives `spawn_wrap` and `seat_probe` one closed, typed context, with canonical
(symlink-resolved) paths:
- write roots: `rw/`, `cfg/`, TMPDIR, each cache dir, and the tree or `work/`;
- the deny-read set: other seats' `cfg/`, `inbox/`, `work/` and `files/` (`files/`: (words:
  pending Human approval of this spec)), the lead's `inbox/`, and `~/.munsu/secrets/`;
- each tree's git dir and common dir, and the seat's branch ref;
- the ancestors of the tree, the primary, the common dir and the home;
- the socket dirs: the seat TMPDIR, the tmux dirs, and the dir of the spawner's
  `HERDR_SOCKET_PATH` when it is set;
- the `watch.probe` path and the watcher pid, which may name a watcher that has since exited;
- the composed env;
- the resolved level.

An isolation plugin must deny writes to the home outside the write roots, deny reads of the
deny-read set, and try to create `watch.probe` in `seat_probe`.

**Events.** Each call carries the event id `<task uuid>/<hook>/<key>`. The key is:
- `done`: the hand-in request id;
- `stop`: `apply`, since a task stops once;
- `spawn_wrap` and `seat_probe`: `<seat>.<MUNSU_GEN>`;
- `tick`: the tick time; `start`: `create`; `worktree`: `<seat>.<op>`; `notice`: the
  notice's key; commands: a fresh UUID.

The task uuid is minted at creation and survives resume, so a reused task id never repeats an
event id.
- munsu records only terminal results (`ok`, `refuse`) in the consumed request or task file.
  A `retry` or per-call failure is not recorded, and the call is re-asked with the same id.
- After a watcher restart, munsu re-delivers `done` and `stop` apply events with no terminal
  result. It never replays `tick`, `start`, `notice` or `doctor`.
- Plugins need idempotent effects, not stored results. For example, a forge plugin's
  re-delivered `done` re-pushes the same sha and finds the PR it created.

**Snapshot.** `task.yaml` records the enabled plugin set at creation, and `seat.yaml` records
each tree's provider. `done`, `tick`, `stop` and `worktree` go to the snapshot even if a
plugin was disabled later, so disabling a worktree provider plugin never bricks `stop`.
`spawn_wrap`, `seat_probe` and `notice` read live config, so a fence change applies at the
next spawn; the watcher re-reads `config.yaml` each pass for that (§6 Watcher).
`ls` shows drift.

**Ordering.** Hooks run in the order of the global `plugins:` list, then the project's
enabled list. A plugin on both lists runs once, at its global position.
`munsu plugin disable <name> --project P` disables a global plugin for one project.

**Trust.**
- A plugin is trusted code. Only the Human installs one, in `~/.munsu/plugins/<name>/`, and
  its `exec` must be inside that dir (words: pending Human approval of this spec). munsu
  never reads plugin or project config from a repo.
- Built-in plugin names are reserved, and a command name that collides with a core command or
  another enabled plugin's command is refused at enable (words: pending Human approval of
  this spec).
- `munsu plugin enable <name> [--project P]` writes a pin into `config.yaml`: the sha256 of
  the manifest bytes and of the exec. Built-ins carry no pin: they are the binary.
- A built-in's manifest is embedded in the binary, and it runs as `munsu plugin-run <name>`
  plus the protocol args, with the munsu home as its cwd. `plugin enable` records it and
  clears its quarantine; for a plugin quarantined for a cause the new pin does not clear, such as a
  hook's malformed output, the command also prints the cause and says the next tick quarantines
  it again unless the plugin is fixed first; a pin or manifest mismatch is cleared with no warning. `notify` is built in (`plugins/notify.md`); `fence-darwin` and
  `treehouse` stay reserved until they are (words: §12, "làm 1-9 thêm các giá trị đáng
  giá vào luôn đi").
- Before each call munsu checks the pin, caching the hash by dev, inode, size, mtime and
  ctime. Only integrity failures **quarantine** the plugin: a pin or manifest mismatch, a
  missing exec, a platform mismatch, malformed output, or a violated contract. Every
  fail-closed hook of a quarantined plugin refuses, so a quarantined isolation plugin blocks
  spawns (words: pending Human approval of this spec). `ls` and `doctor` name the cause, and
  the Human clears it with `plugin enable`.
- A view whose pin carries a quarantine reads `config.yaml` once before it refuses, and judges
  the pin there: a `plugin enable` that cleared it after the view was read lets the call run.
  A file that is missing or does not load keeps the view's pin, and the refusal writes nothing.
- A quarantine is written only while the pin in `config.yaml` is still the one the check
  judged, so a view older than the file never quarantines a plugin the Human has since
  enabled. A lost compare writes nothing and fails that call alone: `done` retries, a
  fail-closed hook refuses the call, and `tick` and `notice` fail open, with "plugin X changed
  in config.yaml during the call; munsu asks again" (words: §12, the trial 5 council record).
- Only a Human-recorded `munsu plugin disable` disables a plugin. Quarantine never counts as
  the opt-in.
- The pin is drift detection, for example after a Homebrew upgrade, not a security boundary.
  Under an isolation plugin the boundary is its write deny over `~/.munsu`, and an unfenced
  seat can re-pin anything (§2). A script plugin's interpreter and imports are not covered,
  so prefer single-file executables.

`munsu plugin list|enable|disable|doctor`.

## 10. CLI and testing

| Command | Does |
|---|---|
| `munsu init [--project NAME] [--host tmux\|herdr] [--worktree direct\|git-worktree\|clone\|P] [--layout L] [--fence LEVEL] [--fence-role ROLE=LEVEL]... [--plugin NAME]...` | config, project, host, provider (default `direct`), layout, fence, plugins; idempotent; with `--project`, `--host`, `--worktree` and `--layout` write that project, else the defaults (§10 `init`) |
| `munsu start <id> ... [--harness H] [--wait] [--timeout D]` | create or resume a task (`--dry-run` validates); without `--project`, the project whose path is the cwd's repo, else it refuses naming the cwd, but only when it creates a task: a start with no brief of an existing id resumes it in the task's own project, and `--project` there warns and changes nothing; `--harness` for roles that resolve to none (§3 Start); prints the task's seats, a council's first readers included; a lead start of a council layout then waits for the task's first lead message and prints and acks it (`--wait` makes another layout wait, `--wait=false` opts out, `--timeout D` defaults to 5m, `0` or a negative one checks once and returns at once, and exit 3 means it passed, §3 Start); a task with a parent never waits, and `--wait` or `--timeout` on it is refused (words: §12, the parented start record); unless `--dry-run`, it prints the next step `munsu inbox <id> --wait --timeout 5m` unless the council notice, or the `decide` or `stalled` notice of the task's latest round, when it is PASS or STALLED, was read, in every mode and after a timeout, where a read PASS or STALLED notice leaves one dim line naming the step instead (words: §12, the outcome next-step record), and for a task with a parent `result_to` names the parent seat whose inbox gets the result instead (words: §12, the start wait record); a role that took its harness from `--harness`, the parent seat, process ancestry or the pick, and whose version command fails (its program is missing), is refused naming the role, the harness, where it came from and the fix: `harness:` on the role in the layout, or `--harness` (words: §12, the trial 3 record); in a seat, request a child that prints `next` (§4 Seat requests), and `--wait` or `--timeout` there is refused; a lead's `-m` or `--brief` that is given but empty or only whitespace, for an id with no task, is refused saying the brief is empty, and in a seat the watcher refuses the request the same way; an existing task resumes (words: §12, the trial 5 record and the trial 5 council record); it starts the watcher only as §5 Recovery says, and when it starts none for a dead reader it waits as `--timeout 0` does (the council default and `--wait` alike): it checks once, prints and acks what is there, exits 3 when nothing is, and prints the warning either way, with the restart steps as its next step in place of `munsu inbox <id> --wait` |
| `munsu spawn <id> <role> [-m T]` | add a seat of a worker role, never a reader or the hand-in role; a role the layout lacks, in a layout with no worker role, is refused saying none can be spawned (words: §12, the trial 5 record); it starts the watcher only as §5 Recovery says |
| `munsu send <to> <text\|-> [--dry-run]` | send, or explain a route; a seat other than `lead` that the task has not spawned is refused, `--dry-run` included, naming `munsu ls <id>` (§6 Messages; words: §12, the unspawned seat record); a text empty after trimming whitespace is refused, `--dry-run` excepted, and so is one over 256 KiB, `--dry-run` included (§6 Messages; words: §12, the trial 5 council record); it runs on a `config.yaml` that does not load and warns (§10 *A config.yaml that does not load*); it starts the watcher only as §5 Recovery says |
| `munsu inbox [<id>] [--all] [--wait] [--timeout D]` | print and ack messages; a lead's `--wait` starts the watcher once, after it has found a live box and before it reads or acks, a seat's never does, and an error from that start exits 1 with nothing acked (words: §12, the watcher liveness record); plain `inbox` starts none; on a TTY a message panel wraps at spaces only and stays within the terminal width; a token wider than the panel is printed whole on its own row, without borders, so a path stays copyable; a message's preview drops the newlines that end its text, and the stored file keeps them; each message carries `acked`, true for one this call did not claim: acked before it, or by a concurrent reader (listed by `--all`), so every message printed is acked; `--wait` first blocks until a box holds an unacked message (`--timeout`, default 10m; `0` or a negative value checks once and returns at once; exit 3 with nothing on stdout if none waits or arrives; an error prints on stdout only the messages it acked before failing, else nothing, words: §12, the trial 3 record); a lead's read or wait of an id with no live task but a `tasks/.done` record, and a `start --wait` cut short by a stop, exit 1 with `task <id> stopped (<why>, as `ls` shows it); its lead mail is in <record>/seats/lead/inbox/` (a wait adds `stopped waiting: `, and a record without a reason drops the parenthesis), where an id with neither keeps `no task <id>; start it with munsu start <id> -m TEXT`; it runs on a `config.yaml` that does not load and warns (§10 *A config.yaml that does not load*) |
| `munsu done [PASS\|FAIL\|BLOCKED] [-m T]` | hand in, verdict or synthesis; a hand-in seat refuses while HEAD is the task's base sha, and a read seat's first call is final (§3 Hand-in, Review round; words: §12, the trial 5 council record); it runs on a `config.yaml` that does not load and warns (§10 *A config.yaml that does not load*) |
| `munsu status [-m T] [--percent N]` | in a seat, report its progress in one line (§3 Status); it runs on a `config.yaml` that does not load and warns (§10 *A config.yaml that does not load*) |
| `munsu review <id>` | new round on the head; over a round still open, it ends that round first (§3 Review round) and prints `round n ended OUTCOME, superseded by round n+1`; JSON adds `superseded: n` only then, and both print before an error that follows the recorded round; a seat's review request that ends a round answers `managed round n ended OUTCOME, superseded by round n+1`, and one that fails after its round is recorded answers `managed` with that detail (`round n opened`, or the ended-round line), then `; <seats> did not start, and the lead has the cause and the step` (§4 Seat requests), not `refused` and not the error text (words: §12, the superseded round record); it starts the watcher only as §5 Recovery says |
| `munsu restart <id>/<seat> [--fresh] [--harness H]` | kill and respawn one seat; it starts the watcher only as §5 Recovery says |
| `munsu stop <id> [--seat S] [--discard] [--children stop\|reparent]` | retire a seat or a task |
| `munsu ls [<id>[/<seat>]] [--json] [--transcript]` | task tree, a panel per task: seats, review rounds, plugins and child tasks; unacked, attention, fence, hold, held mail, seat status and progress, plugin status; a seat's screen or transcript; the next commands for what waits on the Human, once at the bottom. The JSON gains `watcher`: `running`, `stopped` or `unknown`, by `doctor`'s `watch.beat` rule and never by trying `watch.lock`; with a live task and a stopped watcher a note says no watcher runs and the step is `munsu inbox <id> --wait`, or `munsu inbox --wait` with several live tasks, which the JSON carries as `watcher_next` (absent otherwise), prefixed with `restart the dead readers first (a starting watcher marks a dead reader of an open round absent), then ` while any live task has a dead reader of an open round or a dead council chair that nothing has reported (§5 Recovery), and `unknown` shows nothing; from inside a seat (`MUNSU_SEAT` set) it asks no pane host (§8 From a seat): a seat with a pane reads `unknown` with no `dead_step`, its screen is `last.txt`, and `ended` and `retired` still come from files; an `unacked` count in a reader of an ended round counts only uuid-named mail (§6 Re-ring ladder) (words: §12, the trial 5 council record); `ls` starts nothing (words: §12, the watcher liveness record). Each task carries `state` (`live` or `stopped`) and `done` (it has a seat, none alive or unknown, no live child task, and its latest round has an outcome), and each dead or retired seat carries `dead_step`, the runnable next step (`check it with munsu ls <id>/<seat>` when its state cannot be read); a reader of an ended round has no pane by design, so its `state` is `ended`, not `dead`, with no `dead_step`, and the header does not count it dead. `ls <id>` for an id with no live task but a `tasks/.done/<id>.<UTC seconds>` record reports it stopped, exit 0: when it stopped, why it stopped (`stopped with munsu stop`, `stopped with munsu stop --discard`, `council concluded; its notice was read`, `stopped with its parent task, munsu stop <parent> --children stop` with the parent's id, or `stopped at a lead's request`; a record without `stop-reason` shows none), the latest round's outcome, and the record's path; an id with neither refuses as before. `ls <id>`, live or stopped, carries `older`, the id's other `tasks/.done` records with each one's stop time and path, newest first (`[]` when there are none, absent from a bare `ls` and from `ls <id>/<seat>`), and the TTY prints one `older <time> <path>` line for each. A dead reader of an open round with no verdict reads `revive it with munsu restart <id>/<seat> before the watcher records its exit; after that the reader is absent for good: ` and the round step, because the watcher marks an exited reader absent and `restart` then refuses it. A reader that never wrote an `ident` reads `revive it with munsu restart <id>/<seat>; it never started, so its round waits for review_timeout, or ` and the round step, since the watcher never records an exit for it. When two or more seats were asked and every one reads dead at once, the task carries `all_dead: true` and `all_dead_next` (`restart the writers with munsu restart <id>/<seat>`, and for the readers the round step) and a note says every seat reads dead at once, as when the pane server is gone: the host cannot tell a lost pane server from seats that all exited, so munsu reports what it sees and does not claim the server is gone. A council's chair whose notice is posted reads `ended`, not `dead`. A writer seat carries `tree` and `branch`, each omitted when empty (`direct` has no branch), and the TTY prints them under the seat; `ls <id>` of a stopped task shows each round's `reasons` read from the record dir, as the live view does. On a `config.yaml` that does not load, `ls` exits 0 (§10 *A config.yaml that does not load*) |
| `munsu attach <id>/<seat>` | take over a seat; on a host whose attach hands over the terminal (tmux) and without a terminal on stdin and stdout it refuses an alive seat, or one whose state cannot be read, naming `munsu ls <id>/<seat>` to read the screen and `munsu send <id>/<seat>` to talk to it, or for the lead pane telling to run `munsu attach <id>/lead` from a terminal, while a dead or ended seat keeps its dead-seat step even when its pane stays; herdr's attach (workspace focus, pane zoom) needs no terminal (words: §12, the trial 4 record); a bare name that is a live task's id, in `attach`, `send` or any command that takes a bare seat, is refused naming `<id>/<seat>` and `munsu ls <id>` (words: §12, the trial 5 record); in a seat it refuses with the pane-server message of §8, before any host call (words: §12, the herdr seat record) |
| `munsu hold [--off] <id>/<seat>` | stop or resume ringing a seat while the Human types in it |
| `munsu release <id>/<seat>` | deliver a seat's messages the mail cap held |
| `munsu dashboard` | live `ls` view: seat tree, the selected seat's screen, events and notices panes; keys run `attach`, `send` (`s`, a multi-line text sent with `ctrl+s`; `1`-`9` fill it with the selected seat's `## Next` line), `review`, `restart` (`R`) and `stop` (`x`), each of the last two after a yes; `/` filters; `pgup` and `pgdn` scroll the screen; a click selects a seat. A done task is one dim line in place of its seats (`done, awaiting stop`, or for a council `done, reading its inbox stops it`) with its latest round's outcome; `x` on it asks the same yes, then runs `munsu stop <id>`, and the other action keys note `x`. `s` and `1`-`9` on a dead seat name its `dead_step`, and say the message waits in its inbox only when that step revives the seat; on an `ended` seat they say it belongs to an ended round and will not run again, and name the step `attach` names for it; the send form shows that `ctrl+s` sends and `esc` cancels. `attach` (enter) on a seat with no pane says the seat is dead and names the step `restart` would accept: `munsu restart`, or for a reader of an ended round `munsu review <id>`, or for a council `munsu inbox <id>` or `munsu stop <id>`. Nothing is stopped for the Human (words: §12, the done line record) |
| `munsu watch [--once]` | the watcher; it exits once no task is live, and refuses in a seat (§6 Watcher; words: §12, the trial 5 council record); it starts on a `config.yaml` that does not load (§10 *A config.yaml that does not load*) |
| `munsu layout list\|show\|new\|edit\|rm [--from L] [--editor] [--yaml]` | layouts; write and remove user layouts |
| `munsu harness list\|show\|verify [--project P] [--layout L] [--yaml]` | adapters and live passes; `verify` in a seat refuses with the pane-server message of §8, before it writes `verify.lock` or `verify/` (words: §12, the herdr seat record) |
| `munsu plugin list\|enable\|disable\|doctor [--project P]` | plugins; `list` also shows a dir under `~/.munsu/plugins/` with a `plugin.yaml` that `config.yaml` names nowhere, as `installed` with the step `munsu plugin enable <name>`, or as `broken` with the error its manifest or exec gives (words: §12, the trial 5 record) |
| `munsu doctor` | tools, host, provider, every plugin's `doctor`, then stuck state; a task with two or more probed seats, every one reading dead, is one finding `all_seats_dead` with the `ls` step, whether or not any of them was reported, and no `dead_seat`; otherwise each dead seat never reported is a `dead_seat` whose step is the one `ls` gives it (`dead_step`); on a `config.yaml` that does not load it runs the tool checks and stuck state and fails the `config` check (§10 *A config.yaml that does not load*); on one that loads it fails a `prompts` check for each `prompts` entry whose file `check` rejects; in `--json` a failed check carries `fix`, its next command, omitted when empty; the seat findings come before every `no_watcher`; `no_watcher` names the same step as `ls`, `munsu inbox <id> --wait` or `munsu inbox --wait`, with the `ls` prefix `restart the dead readers first (...), then ` while any live task has such a dead reader (§5 Recovery), and names what waits for the watcher in that task's files, by count and only when non-zero: seat hand-ins (`rw/done`), outbox messages and unconsumed requests (`rw/req`); from inside a seat it skips `dead_seat` and `orphan_pane` with the note "pane checks skipped: a seat cannot reach munsu's pane server" and its exit does not change (words: §12, the trial 5 council record) |
| `munsu check [--json]` | validate every user file in `~/.munsu` offline |
| `munsu gc [--older D] [--dry-run]` | remove old stopped tasks (§3 Stop); `D` is hours, as `720h`, and `5d` refuses with `unknown unit d; give hours, e.g. 720h`; a refusal of `--older` quotes the value as typed; the JSON lists the tasks under `would_remove` for a dry run and `removed` for a real one, never both, with `dry_run`; an error prints on stdout only the tasks removed before it, else nothing (words: §12, the trial 3 record) |
| `munsu config show\|edit [--project P] [--editor] [--yaml]` | print `config.yaml`; edit the defaults or one project's keys, or the whole file |
| `munsu skill` | print a SKILL.md that teaches an agent to lead munsu tasks: the workflow, the rules, the `fleet` alternative, and the command list and examples from the help; plain text, with or without a TTY or `--json`; it reads no config and writes no file |

**`restart`.** `--harness` must be in the role's list and meet the isolate rule. `restart`
refuses readers of an ended round and absent readers.

**Pickers and spinners.** On a TTY the lead may leave out the target of `attach`, `send`,
`stop`, `restart`, `review`, `hold`, `release` and `ls --transcript`, and pick it from the
live tasks or seats; in a seat, with `--json` or without a TTY the usage refusal stands. A
lone `send` argument that resolves as an address, or is a bare seat of several live tasks
(picked from those), is the target, never the text: `send` asks for a non-empty text, and
with `--dry-run` asks nothing.
`start`, `spawn`, `restart` and `review` draw a spinner on a TTY, never in JSON.

**`doctor`** reads state and changes nothing; it only reads the pane hosts. It reports a seat
that exited and was never reported, a pane tagged as a seat of a stopped task or a retired
seat, a pending-apply record, and, while no watcher runs, every live task, each consumed
request with no result and each round open past `review_timeout`. It judges the watcher by
the `watch.beat` ident under the §5 identity rule and takes no lock; an unknown watcher is not
a missing one. With no host set, which is the case before `munsu init`, it reports one failed
`host` check with the next step `munsu init`. Each failed check and each finding prints its next command, and `doctor` exits
non-zero when any check fails or it finds any; the reader opt-in and unconfined-seat lines never
change the exit (words: §12, "Duyệt (Recommended)", the doctor exit record).

**A config.yaml that does not load.** A `config.yaml` that is unreadable, does not decode or holds a
bad value leaves `ls`, `doctor`, `inbox`, `send`, `status`, `done` and `watch` working, with
`Env.Config` and `Env.Plugins` nil: never an empty, default or cached config. Every other command
refuses before it writes, as `open` does; in a seat the refusal is "config.yaml does not load, so
munsu takes no request now; tell the lead with munsu send lead", and a seat's `start`, `spawn`,
`review`, `restart` or `stop` request is not written. `TestConfigOptionalSet` pins the set, so a
new command is closed by default; `dashboard` refuses, and `check`, `skill`, `help` and `config
edit --editor` need no config.
- `send`, `status`, `done` and `inbox` warn once on stderr, the error passed through the control-byte
  stripper. The lead: "warning: config.yaml does not load: <error>; the watcher acts on nothing
  until it does; fix it with munsu config edit --editor, then run munsu check". A seat: "warning:
  config.yaml does not load, so munsu delivers and consumes nothing until the lead fixes it; what you
  wrote waits until then". Their behaviour and exit codes are otherwise unchanged.
- `ls` exits 0. The JSON gains `config_error` (absent when the config loads). Role names are shown
  raw, and each plugin row reads state `unknown` with the cause "config.yaml does not load". The TTY
  prints one Failed line and the step once: the lead's fix above, or in a seat "tell the lead with
  munsu send lead".
- `doctor` exits 1 with a failed check `config` carrying that step. It skips the host, provider,
  plugin and fence checks with the note "host, provider, plugin and fence checks skipped:
  config.yaml does not load" and runs no plugin `doctor` hook; tool checks and stuck state run.
- `watch` starts (§6 Watcher).

**`layout`.** `new <name> [--from L]` copies L's bytes, default `solo`, to
`~/.munsu/layouts/<name>.yaml` with `name:` set and every comment kept. `edit <name>` asks, on a
TTY, per role: the harnesses among the installed adapters, count, access, hand-in, model (with
`models_cmd`'s suggestions), effort (`efforts` or the default) and prompt, and can copy a role's
prompt to `layouts/<layout>-<role>.md` to customize it; it edits the YAML in place, so comments
stay, and an edit of a built-in writes the user file that overrides it. `edit --editor` takes
the `config edit --editor` path. `rm <name>` removes the user file only. After a write it prints
`munsu harness verify H --layout L --project P` for each project and each harness the layout's
roles then run, every adapter with a live pass standing in for a role with none. `layout list`
and `layout show` mark a role with no harness `lead`. It refuses:
`new` on a name a layout has; a name that does not match the §4 rule; `edit` without a TTY
unless `--editor`, and `--editor` with neither `$VISUAL` nor `$EDITOR`; a write after which
`check` reports an error it does not report now; a file that changed while it was edited; `rm`
of a name with no user file; and `rm` while `config.yaml` names the layout and no built-in has
its name (words: §12, the layout commands record).

**`check`** validates `config.yaml` with its `prompts` and `roles` entries, the user layouts with their
prompt files and harnesses, the adapter files, `verified.yaml` and the plugin manifests. It
runs no harness, host or plugin. A role whose harness is no adapter is reported at its layout
file and role. A file that does not parse or validate is an error, and so is
a `roles` entry whose harness is no adapter or whose `model` or `effort` is not a token, and so
is a project `fence` or `fence_roles` value that is not `off` or a level of the project's active
isolation plugin, unless it is a level of a named isolation plugin that is not active for the
project, or a named plugin's manifest cannot be read, which are warnings (words: §12, the fence
level record); a harness with no live pass, a `model` or `effort` that the harness its role resolves to (the layout's, else the config's) has no key for, named by its config key (`start` refuses it, so a write that adds it must not fail), a `prompts` or `roles` role no layout has, or a dir in `~/.munsu/plugins/` with a
built-in plugin name, which munsu ignores, is a warning (words: §12, "Duyệt cả lô
(Recommended)"). Any error exits 1.

**`init`.** With `--project`, `--host`, `--worktree` and `--layout` write that project's keys,
recording the project from the cwd repository when it is not yet, and the TTY form asks
nothing about the name or the defaults; without it they write the defaults. `--fence` and
`--fence-role ROLE=LEVEL` write the fence of the project `init` targets (`--project`'s, else
the cwd repository's), never the defaults; each level is `off` or a level of the isolation
plugin active for the project once the call's `--plugin` values are enabled. `init` records the
fence only after those plugins are enabled, so a plugin that fails to enable leaves no fence.
They are the explicit opt-in of §2 without editing the YAML. `init`
refuses, before it writes anything: a `--project` not recorded outside a git repository; a
`--project` not recorded when the cwd repository is recorded under another name; a new project
whose name records another path; `--fence` or `--fence-role` with no project, with a level the
project does not take, or with an empty role or level (words: §12, the init records).

**`config`.** `show` prints `config.yaml` as munsu reads it: on a TTY, the defaults and each
project's effective host, provider, layout and fence, each marked `[set]` or `[default]`, and,
once, the projects whose writers cannot start with the next step; with `--yaml`, the YAML on a
TTY or not; otherwise one JSON object of the same view: `path`, `defaults` and `projects`. Each
key that can take a default (host, worktree and layout, the defaults' `max_tasks`, `max_load`,
`plugins` and `disabled_plugins`, and a project's `fence`) is `{value, source}` with source `set`, `default` or `unset`; the
other keys hold their recorded values. Per project it adds `writers_blocked`. `edit` asks, on a TTY, in the same form as `init`: the defaults' host,
provider and layout, or a project's host, provider, layout and `fence`, each of which may take
the default, plugins to enable through `plugin enable`, and the `roles` entries (§4): per role
name, the harnesses, model and effort, or none. `edit --editor` opens a temp copy
of the file in `$VISUAL` or `$EDITOR`, even when the file does not parse. Either writes
`config.yaml` whole (§5 Writes) unless `check` with the new file in place reports an error it
does not report with the current one; then it refuses with those errors and changes nothing,
and a refused `--editor` copy is kept and named. `--editor` also refuses that way when the
file changed since the edit began (words: §12, "Duyệt cả lô (Recommended)"). `edit` refuses
without a TTY unless `--editor`, a `--project` not in the file, and `--editor` with neither
variable set.

**`harness list`** runs each adapter's `version_cmd` on a TTY and prints a row per adapter: the
version, or `not installed`; `min_version`; for each provider, the levels it passed at the
installed version; and the count of passes at other versions. For each provider, level and args fingerprint a
configured project's layout needs, what the §7 start gate would refuse or warn is printed once,
below the table, with its next step, and a not-installed adapter that a project needs names the
binary to install. A user adapter file is marked `(user)`, or `(user, shadows built-in)`, beside
its name. With `--json` it prints an array of `{name, source}`, the source being `built-in`,
`user` or `user, shadows built-in`. **`layout list`** prints a table on
a TTY: each layout's source (built-in, user, or a user file shadowing a built-in), writer
seats, harnesses and roles; with `--json`, an array of `{name, source}` the same way. **`harness show`** and **`layout show`**
print the keys that have values on a TTY (`layout show`: the roles in a table without the
columns no role sets, then limits, watch and children, each marked `[set]` or `[default]`).
With `--yaml` they print the YAML on a TTY or not, and otherwise one JSON object with the
YAML's keys; either holds only the keys the file sets, no zero values, except that a layout
always holds its effective `watch.review_timeout`; `--yaml` wins over `--json`. A user layout
that `check` would refuse still shows, exit 0, with the errors `check` reports for it, minus the
file path: an `errors` list in the JSON (absent when there are none, and never in `--yaml`) and
an Errors panel on a TTY. A built-in layout shows none. `harness show` and `harness verify` of
a name that is no adapter say to put one at `~/.munsu/harnesses/<name>.yaml`. An adapter file
that does not load names its path in every command that loads it (`harness show` and `verify`,
`start`, `check`), as `check` names a layout file; a built-in adapter names itself (words: §12,
the trial 5 record).
`harness verify` shows a spinner on a TTY. When **`plugin doctor`** runs no check, it says why
in one line on a TTY: no plugin is enabled, the named one is not, or none of them has a
`doctor` hook. It exits non-zero on the same rule as `doctor`, over its plugin rows: a plugin's
doctor that fails or times out, or a quarantined plugin (words: §12, "Trả mã khác 0 khi lỗi
(Recommended)").

**`dashboard`.** Every second it reads the `ls` snapshot, the tail of `watch.log` (events) and
the unacked notices in each lead's inbox (notices). It acks nothing. Without a TTY it prints
`ls`. It draws the same tree as `ls`, under the title a line with the `ls` watcher note and step when
the watcher is stopped with a live task, a cursor beside the selected seat's lines, and marks each
seat `●` alive, `○` unknown, `✕` dead or `◌` otherwise, with the state's name; a
seat that needs the Human or runs unfenced says so in a badge on the line under its name, before
its progress. A live seat whose hook state is
busy shows a spinner for its mark, and the selected seat's `## Next` lines (§3 Hand-in) show
under it, numbered for their keys. A live seat the watcher can call silent (§6) counts down to
`silent_after` from its `last.txt` time, then says `silent`; an open round counts down to
`review_timeout` from its `round` file time, then says `past review_timeout`. `/` filters the
tree as typed to the tasks whose id matches and the seats whose `<id>/<seat>` matches; enter
keeps the filter and esc clears it. Pane titles show the scroll position and the filter, and
the footer lists the keys, in groups on a wide screen. A click on any of a seat's lines selects
it, and e and n show or hide the events and notices panes. It asks the terminal for its
background and themes light or dark. `ls` draws each seat as its mark, name, state, role, harness and fence, then what needs the Human, then its progress bar and status,
then its hold, held mail and unacked mail.

A command that exits non-zero prints on stdout only what this section requires of it (`check`'s and `doctor`'s report, `start`'s result at exit 3, `harness verify`'s passes) or what really happened before the error, and nothing when it refused before acting.

Plugins add their own commands. `exec-seat` and
`plugin-run` are hidden. Output is lipgloss on a TTY, and stable JSON otherwise or with
`--json`. Seat text is stripped of control bytes in all output, and every refusal prints the
next command to run.

Help groups the commands as tasks, seats, review and admin, each with examples. On a TTY a
usage error shows the command's examples, and every error names its `--help`. `--version`
prints the module version and VCS commit, or the linker's when the build has no VCS stamp.

Dependencies: `cobra` (with its `pflag` flag types), `charm.land/lipgloss/v2` (with its
`table`, `tree` and `list` for the info views, and help and errors),
`charm.land/huh/v2` (the `init` and `config edit` forms on a TTY, the task and seat pickers
when a TTY command lacks its argument, and the `dashboard`'s stop and restart confirm),
`charm.land/bubbletea/v2` (`dashboard`), `charm.land/bubbles/v2` (the `dashboard`'s
scrolling panes, `send` text area, filter input, spinner, timers and key help, the CLI
spinner for `start`, `spawn`, `restart`, `review` and `harness verify`, and the seat progress
bar of `ls` and the `dashboard`, whose `progress` brings `github.com/charmbracelet/harmonica`),
`golang.org/x/term` and `go.yaml.in/yaml/v3`. Charm:
`Words: Human, typed, 2026-10-19: "ngoài ra nhớ phần TUI chạy library charm nữa nha"`. Bubbles:
`Words: Human, typed, 2026-10-20: "sao không dùng thử việc bubble của charm"`. The text area,
spinner, timers, filter, confirm, click and `ls` table:
`Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "nếu cái gì tốt thì cứ thêm"`.
The info views' look, one theme for every styled surface, and the progress bar:
`Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-23: "sao nhìn nó xấu vậy, cần dùng thêm bubble charm vào"`,
`Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt (Recommended)"` (the prototype) and
`Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Thêm bubbles/progress"`.

The Words rule goes in AGENTS.md: a commit that adds or widens a refusal, including a new
`refuse` path in a first-party plugin, carries a `Words:` trailer.

**CI.** Until M4 the repo uses plain PRs plus CI, run on ubuntu and macos:
- `gofmt -l .`;
- `go vet ./...`;
- `go test -race ./...`;
- on macos, tmux.

**Tests.**
- **E2e.** A fake adapter, tmux, a local bare remote and a fake plugin cover:
  - the local loop with no plugins, including the merged check against the base branch;
  - the full loop with a fake plugin on every hook, pushing to the local bare remote;
  - recovery, including a fleet and a kill between a plugin's exit and its recorded result;
  - a failed `stop` apply retried from the pending-apply record;
  - the doorbell ladder;
  - every hook's ordering, error rule and replay, and `spawn_wrap` composition;
  - a repo carrying `.munsu/` files, which are ignored.
- **herdr.** The same suite runs when herdr is installed.
- **Table tests.** Each refusal gets one blocking row and one row for the nearest valid case.
  Quarantine has its own pair: a quarantined isolation plugin refuses a writer spawn, and a
  Human-disabled one allows it as "unfenced, full credentials".
- **Acceptance.** Each milestone is accepted on a real scratch repo.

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
- **M3.** omp with a live pass, and pi's `git` link (Human, 2026-10-20). gemini, opencode,
  grok, cursor-agent and linux are deferred and stay open. codex ships an adapter file without a
  live pass, so `squad` keeps refusing until the Human takes codex's live pass.
- **M4.** munsu ships its own changes in local mode, and the repo goes public.
- **M5.** First-party plugins, built from `plugins/fence-darwin.md` and `plugins/treehouse.md`.

## 12. Decisions

**Words records.**

Core:
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-23: "những cái nào fail do harness thì chỉ cần báo lại cho người dùng, họ tự đi chỉnh lại"`
  (the harness failure record): a verify failure the harness causes is reported with its screen,
  redacted, and a next step that leaves the fix to the user (§7 Verification).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Cho phép '-' (Recommended)"`
  and `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Chặn đúng dạng verify-<8 hex> (Recommended)"`
  (the task id records): ids may hold `-` with no doubled or trailing separator; `start`
  refuses an id of the `verify-<8 hex>` form, which `munsu harness verify` uses (§3 Start).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Sửa như vậy (Recommended)"`,
  `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Thêm cờ cho init (Recommended)"`,
  `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt cả 5 (Recommended)"`
  and `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Sửa luôn đợt này (Recommended)"`
  (the init records): `init --project` writes that project's host, provider and layout;
  `--fence` and `--fence-role` are the non-interactive opt-in; `init` refuses an unrecorded
  `--project` outside a repository or in a repository recorded under another name, a new
  project whose name records another path, and a fence flag with no project, an unknown level,
  or an empty role or level (§10 `init`).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt, từ chối khi gõ sai (Recommended)"`
  (the fence level record): `check` reports a `fence` or `fence_roles` value that is not `off` or
  a level of the project's active isolation plugin as an error, so `config edit --editor`
  refuses a new one, except the two warning cases of §2 (§10 `check`).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Thêm --wait (Recommended)"`
  (the inbox wait record): `munsu inbox --wait` blocks until a message arrives, bounded by
  `--timeout`, and types into no pane (§6 Doorbell and ack).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Chỉ chặn khi thiếu --wait (Recommended)"`
  (the inbox timeout record): `munsu inbox` refuses `--timeout` without `--wait`, and
  `--wait --timeout 0` reads once and exits 3 when nothing waits (§6 Doorbell and ack).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-24: "Oki tìm hiểu rồi upgrade đi"`
  (the start next-step record): `start` prints the task's seats, a council's first readers
  included, and, once it starts or resumes a task, the next step `munsu inbox <id> --wait
  --timeout 5m`, since the lead pane is never rung (§6, §10 `start`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "duyệt cả"`
  (the start wait record, which amends the start next-step record): a lead `start` of a layout
  with `council:` waits on that task's lead box by default, on create and on resume; `--wait`
  makes another layout wait and `--wait=false` opts out; `--timeout D` defaults to 5m and
  `start` exits 3 when it passes with the start result on stdout; the next step prints only
  while the council notice has not been read. Refusals, each before anything is written or
  resumed: `--wait` in a seat; `--wait` with `--dry-run`; `--timeout` when `start` will not
  wait (§3 Start, §6 Doorbell and ack, §10 `start`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "oki làm A đi"`
  (the parented start record, which amends the start wait record): a task with a parent never
  waits, since its results go to the parent seat's inbox (§4 Starting a child); `start` prints
  that seat as `result_to`, and resuming it with `--wait` or `--timeout` is refused (§3 Start,
  §10 `start`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the outcome next-step record, which amends the start wait record): the Lead decided, on the
  first self-test trial, that `start` drops `next` after a PASS or STALLED round outcome notice,
  and that `acked` is documented as already acked before the call (§3 Start, §10 `start`,
  `inbox`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the watcher exit record): a council of three Architects chose, unanimously, that the watcher
  exits after a pass with no task under `tasks/`, once its notice hooks finish; it re-reads
  `tasks/` after releasing `watch.lock` and starts a successor if a task appeared; a lead call
  starts it again (§6 Watcher, §10 `watch`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the trial 2 record): from the second self-test trial the Lead decided that `ls` shows a
  reader of an ended round as `ended` with no `dead_step`, that every seat request (`start`,
  `spawn`, `review`, `restart`, `stop`) prints `next`, and that the fence opt-in errors name the `munsu init` command (§3 Start,
  §10 `ls`, `start`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the trial 3 record): from the third self-test trial the Lead decided that a failing command
  prints nothing on stdout when it refused before acting, and otherwise only what it did
  (`inbox`, `gc`); that the STALLED notice names `munsu review <id>` and `munsu stop <id>`; that
  a refused route names `munsu layout show <layout>` in place of `send --dry-run`, which prints
  the same refusal; that a missing adapter of a fallback harness names the role, the harness,
  its source and the fix; and that `munsu skill` teaches `spawn`'s worker roles, `hold --off
  <id>/<seat>`, the watcher's 1s file pass and 30s pane poll, the mail cap and `release`, a new
  round after STALLED, `check` against `doctor`, `gc`'s default and pinning the `fleet`
  captain's harness (§3 Review round, §4 Routing, §10 `start`, `spawn`, `inbox`, `gc`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the trial 4 record): from the fourth self-test trial the Lead decided that `check` names the
  layout file and role of an unknown harness; that the `stop --seat` refusal says when a worker's
  branch forks from an unmerged hand-in tip; that `doctor` before `init` says to run `init`;
  that `harness show` and `verify` of an unknown name say where an adapter file goes, and
  `verify` ends without the own-config line when only `seat_probe` failed; that `init` names the
  `--fence off` step only while it applies; that `attach` on tmux without a terminal names `ls` and
  `send`; that `layout show` carries its validation errors and `layout list` and `harness list`
  mark each entry's source; and that `munsu skill` teaches user adapters and their verify,
  `init` before `doctor`, `attach` off a TTY, `config edit --editor` for plugin keys and the
  harness a built-in layout's roles take (§3 Stop, §7 Verification, §10 `attach`, `check`,
  `doctor`, `init`, `harness`, `layout`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the watcher liveness record, after the council in `studies/council-watcher-liveness-2026-10-25.md`,
  by majority): a lead's `inbox --wait` starts the watcher once per call, after it finds a live box
  and before it reads or acks, through the same start as the other lead calls, never from a
  seat, with an error ending the wait before any ack and no early end when the watcher dies
  mid-wait; `ls` and the dashboard start nothing and report `watcher` (`running`, `stopped`,
  `unknown`) by `doctor`'s beat rule, naming `munsu inbox <id> --wait` when it is stopped with a
  live task, which `doctor`'s `no_watcher` names too; plain `inbox` and `doctor` stay reads. Start
  keeps its order and the backlog item on `watcher_pid` stays open (§6 Watcher, Doorbell and
  ack, §10 `inbox`, `ls`, `dashboard`, `doctor`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the superseded round record, after the council in `studies/council-send-review-2026-10-25.md`,
  item B, option B2, 2 votes of 3): `munsu review` over an open round is not refused; the open
  round ends by the §3 table with its verdict-less readers absent, and the lead gets no notice
  for it (§3 Review round, §6 notices, §10 `review`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Đã kêu gì khó thì hỏi concil mà"`
  (the unspawned seat record, after the council in `studies/council-send-review-2026-10-25.md`,
  item A, option A1, unanimous): `send` and the watcher refuse a seat other than `lead` with no
  `seat.yaml`; a retired seat and a reader of an ended round stay accepted and escalate at once
  as dead endpoints, and the watcher gains no undelivered path for unknown seats (§6 Messages,
  Re-ring ladder, §10 `send`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the trial 5 record): from the fifth self-test trial the Lead decided that an adapter file
  that does not load names its path; that `ls --json` carries `watcher_next`; that a `send` to a
  name that is no seat names `munsu ls <id>` and a reader's round suffix; that an empty brief is
  called empty and a bare task id names its seats; that `spawn` says when a layout has no role
  to spawn; that a refused `manage` request names its task; that an inbox preview drops
  trailing newlines; that each failed attempt of a `done` hook is logged to `watch.log`, with
  no notice and no change to the retry timing; that `plugin list` shows installed plugins that
  are not enabled; and that `munsu skill` teaches `squad`'s routes, the seat-side commands,
  third-party plugins, the `--dry-run` hook rule and the task id form (§3 Hand-in, §4, §6
  Messages, §7, §9, §10 `attach`, `ls`, `plugin`, `send`, `spawn`, `start`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Đã kêu gì khó thì hỏi concil mà"`
  (the trial 5 council record, after the council in `studies/council-trial5-2026-10-25.md`,
  three Architects, majority per question): A (3 of 3) the watcher reads `config.yaml` each
  pass and replaces its config and plugin host when the bytes change, fails a file that does
  not load as a pass that writes only the beat, and quarantines by compare-and-set on the judged
  pin, a lost compare failing that call alone; B munsu writes no notice into a reader of an
  ended round, only uuid-named mail counts there, the `undelivered` key comes from the seat's
  generation and its unacked names, and an ended reader escalates at once naming its round (A1
  of the unspawned seat record stands); C a hand-in seat's `munsu done` refuses while HEAD is
  the task's base sha, a worker is exempt, and the watcher refuses a base-sha hand-in; D a
  reader's first `munsu done` is final, written by link(2), a writer's replaces; E in a seat
  `ls` and `doctor` ask no pane host and a seat with a pane reads `unknown`, with herdr seats
  reaching the default server left to the backlog; F `send` refuses a text empty after
  TrimSpace and one over 256 KiB, a whitespace-only `-m` or `--brief` counts as empty, and
  `watch` refuses in a seat (§3 Hand-in, §6 Watcher, Re-ring ladder, Messages, §9 Snapshot,
  Trust, §10 `ls`, `doctor`, `send`, `start`, `watch`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Cần tạo loop tự test tự nâng cấp đi, nếu khó thì hỏi concil, còn lại tự quyết"`
  (the trial 6 council record, after the council in `studies/council-trial6-2026-10-25.md`,
  three Architects, majority per question; it adds or widens no refusal, only rewords and
  narrows): K (3 of 3) `--discard` still never propagates to children, so a child's unmerged
  work refuses the whole `--children stop`; the top-level stop adds "; then run munsu stop <id>
  <the caller's flags> again" once to the first refusing child's refusal, nested prefixes
  staying, and collecting every refusing child is not adopted; L (3 of 3) the commands that
  need no config (`ls`, `doctor`, `inbox`, `send`, `status`, `done` and `watch`) run on a
  `config.yaml` that does not load with no config and no plugin host, never an empty or old
  one, and keep the load error; every other command, `dashboard` included, refuses as before
  and before it writes, and a seat's refusal names `munsu send lead`; `send`, `status`, `done`
  and `inbox` warn once on stderr with the error stripped of control bytes, `ls` exits 0 with
  `config_error` in its JSON and plugin rows `unknown`, `doctor` exits 1 with a failed `config`
  check and skips the host, provider, plugin and fence checks, and `watch` starts, beats and
  acts on nothing; M (3 of 3) `max_tasks` bounds a seat's child start only, never a lead
  `start` or a resume, its refusal and `children.max`'s end "ask the lead to stop one with
  munsu send lead", `config show` shows its value as "<n> (child starts)", and a warning on a
  lead start past it is not adopted; refused by all three: dropping a child's work by a parent
  flag, an empty, default or cached config, acting on a broken config, and a `max_tasks`
  refusal or override for a lead (§3 Stop, §4 Starting a child, Stopping with children, §5,
  §6 Watcher, §10 `ls`, `doctor`, `inbox`, `send`, `status`, `done`, `watch`, `config`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Đã kêu gì khó thì hỏi concil mà"`
  (the inbox claim record, after the council in `studies/council-backlog-2026-10-25.md`, item G,
  unanimous; it adds no refusal): an inbox ack is a claim made with an exclusive create after
  the preview is read; the loser skips the message, or with `--all` lists it `acked: true`, and
  a `--wait` that claimed nothing keeps waiting, for lead boxes, a seat's box and `start`'s wait
  (§3 Start, §6 Doorbell and ack, §10 `inbox`).
- `Words: Human, typed to Lead 530286a (paseo), 2026-10-25: "Đã kêu gì khó thì hỏi concil mà"`
  (the herdr seat record, after the council in `studies/council-backlog-2026-10-25.md`, item H,
  three Architects, majority per question): the seat env sets `HERDR_SOCKET_PATH` to
  `<TMPDIR>/herdr.sock` beside `TMUX_TMPDIR`, as a core key; in a seat the pane host is never
  built, so `attach` and `harness verify` refuse before any write while `ls` and `doctor`
  keep their seat behaviour; the isolation context's socket dirs gain the spawner's herdr
  socket dir; an unfenced seat reaching a server the Human runs is an accepted exposure
  (§2, §6 exec-seat, §8, §9, §10 `attach`, `harness`).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Thu gọn task đã xong (Recommended)"`
  (the done line record): the dashboard folds a task whose seats are all dead and whose
  latest round has an outcome into one dim line with the stop key on it; nothing is stopped
  or removed for the Human (§10 `dashboard`).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-23: "hiện tại buildin thì sẽ sử dụng inherit của agent chạy munsu, nếu có config edit thêm harness và model thì theo config"`,
  `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-23: "không cần để chữ inherit, nếu chạy munsu ở ngoài agent thì cho user chọn harness bắt đầu"`,
  `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Thừa hưởng hết (Recommended)"`
  and `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt (Recommended)"`
  (the inherit records): built-in roles set no harness or model; a role takes config's
  `roles`, then the lead's harness by `--harness`, the parent seat, process ancestry or a TTY
  pick (§3 Start, §4). Refusals: `start` under no agent without a TTY or `--harness`;
  `--harness` naming no adapter; nothing to pick; a `roles` entry with an unknown harness or a
  bad model or effort.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Bắt verify lại khi đổi args (Recommended)"` (the args record):
  a live pass keys on the role's args fingerprint, and `start` refuses a role whose args have
  no pass (§3 Start, §7 Verification). Every earlier pass stops matching.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Làm (Recommended)"` (the layout commands record):
  `munsu layout new|edit|rm` and their refusals (§10), with the adapter keys `models_cmd` and
  `efforts` (§7).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "cái giao diện TUI sao rồi, phần --help, config và nhiều thứ khác mình không làm luôn đi"`:
  `munsu config` and its `edit` refusals (§10): a new file with an error `check` did not report, the
  form without a TTY, an unknown `--project`, and `--editor` with no editor set.
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "sửa harness verify luôn"`:
  `harness verify` runs in fixed paths under `verify.lock`, and refuses a held lock, a `verify` symlink, an
  earlier run's seat it cannot check, an earlier run whose `task.yaml` holds no verify id or does not parse,
  whose task does not load, whose host is not installed or whose teardown fails, and a task whose
  `task.yaml` holds another id (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-22: "Duyệt, thêm guard (Recommended)"`:
  the containment refusals (§8): a path read from state that is not clean or lies outside its
  root, a root that is not a real dir, a tree that is a link, a branch other than the seat's, a
  `git-worktree` common dir other than the primary's, an adopted tree's git dir outside its tree
  and its own entry in the primary's `worktrees/`, a verify repo that is a link, a provider tree
  outside the trees dir at acquire, and a seat outbox or requests dir that is a link.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt cả lô (Recommended)"`:
  the narrowed containment refusals (§8): a `git-worktree` or `clone` tree other than
  `<seat>` in the trees dir, a TMPDIR other than `t/<8 hex>`, and an adopted tree's git dir in
  the primary's `worktrees/` that is not the tree's own entry; config load refusing a
  `max_load` below 0, NaN or infinite (§3 Start); `munsu inbox` in a seat refusing a task
  whose `task.yaml` holds another id (§7); the `notify` plugin refusing a token file that
  is a symbolic link or not a regular file (`plugins/notify.md`); `config edit --editor`
  refusing when `config.yaml` changed since the edit began, and `check` warning on a
  `~/.munsu/plugins/` dir with a built-in plugin name (§10).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "10 giây (Recommended)"`:
  a pane-host call that does not answer within 10 seconds fails (§8).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Không bao giờ (Recommended)"`:
  `fence-darwin`'s `seat_probe` fails when `git credential fill` returns anything, a token
  already in the composed env included (`plugins/fence-darwin.md`).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Giới hạn 4 KiB (Recommended)"`:
  the `notify` plugin refusing a token file over 4096 bytes (`plugins/notify.md`).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Trả mã khác 0 khi lỗi (Recommended)"`:
  `plugin doctor` exits non-zero when a plugin's doctor fails or is stuck (§10).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-23: "phần munsu skill chỉ cần tạo lệnh rồi hướng dẫn chạy, nó print ra text là được mà"`
  and `"chỗ munsu skill cần tham khảo cách viết nội dung của /skill-creator"`: `munsu skill` (§10).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt (Recommended)"`, on a
  council of three that agreed: `doctor` exits non-zero when any check fails (tool, pane host,
  provider, a plugin's doctor that fails or times out, a quarantined plugin) or it finds stuck
  state, and `plugin doctor` on the same rule over its plugin rows (§10).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "nếu cái gì tốt thì cứ thêm"`:
  `munsu status` and its refusals (§3 Status), the `## Next` and `## Remember` sections (§3
  Hand-in) and the `dashboard`'s 1-9 keys (§10), the herdr sidebar (§8), the project and seat
  in the `notice` context (§9), and `notify`'s title, sound and `mute` (`plugins/notify.md`).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "đừng quan tâm budget lines nữa"`:
  munsu sets no line-count limit on its packages or plugins, and no test or PR rule counts
  lines.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-20: "Duyệt cả 3 mục, kể cả refusal resume"`:
  the omp adapter in §7, its resume refusal, and the `session_dir` key.
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-20: "không cần siết"`
  (asked about omp's project plugins, which load in every seat and cannot be turned off): omp
  runs in reader seats, with that route an accepted exposure (§2, §7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Bỏ cả hai (Recommended)"`:
  omp has no attention markers (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Không chặn, ghi là phơi nhiễm"`:
  a repo's `.lsp.json` language servers run in omp seats, an accepted exposure (§2, §7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Ghi là phơi nhiễm (Recommended)"`:
  a repo's project settings apply in omp seats, an accepted exposure (§2, §7).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-21: "harness không quan tâm tới login, gọi theo config và chạy, nếu nó fail thì báo"`,
  with `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Bỏ cả hai (Recommended)"`
  (the omp agent.db copy and the OAuth refresh check): munsu never handles a harness's login
  (§7 Harness config).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-21: "không copy gì từ harness cả, chỉ gọi cli hoặc acp lên thui"`,
  `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-21: "nếu chạy lệnh claude bị fail thì báo lại"`,
  `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "P1 bây giờ + P2 ACP sau (Recommended)"`
  and `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Không cần, làm luôn"`:
  no harness config dir, probe or link; harnesses run on the Human's own config (§2, §7); the
  first poll that sees a hook state still matches markers (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Bỏ retry, thoát sớm là báo luôn (Recommended)"`:
  an exit within 30s goes to the lead at once, with no fresh retry (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Bỏ, báo lead (Recommended)"`:
  `session_not_found` is `attention_required`, with no fresh retry (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "S3: bấm tay từng seat"`:
  munsu never skips claude's trust prompt; the Human answers it at the seat (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "V1: verify chờ anh/chị bấm (Recommended)"`:
  `harness verify` waits on a `trust_gate` for the Human to answer it (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Gộp vào PR này (Recommended)"`:
  a tmux seat's dead pane is kept until the `exit` notice has read its screen (§5).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "T1: ghi yêu cầu vào spec (Recommended)"`:
  tmux 3.3 or later, with no version check (§8).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "P-A: xóa các vector đó (Recommended)"`:
  the plant seeds only what runs code; skills and rules are not planted (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Sửa spec thành phơi nhiễm đã chấp nhận (Recommended)"`:
  skills, rules and project prompt files are an accepted exposure, neither blocked nor reported
  (§2, §7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Làm nốt một PR rồi dừng (Recommended)"`:
  the live pass proves isolation only for the planted vectors (§2).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "B: có, báo lead ngay (Recommended)"`:
  a retired seat is a dead endpoint; its unacked mail escalates at once (§6).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Sửa verify chỉ thử ở role dùng harness đó (Recommended)"`:
  `harness verify` tries a harness only in the roles that list it (§7).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "Thêm --layout cho harness verify (Recommended)"`:
  `harness verify` takes `--layout`, default the project's layout (§7, §10).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-21: "B: ghi vào spec là phơi nhiễm đã chấp nhận (Recommended)"`:
  a pass is always taken isolated, and a `project_config` writer runs on it without `isolate`,
  an accepted exposure (§2, §7).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule"`:
  a tmux seat's transcript and `ls --transcript`, with its refusals, and none on herdr (§5, §8,
  §10); the lead-only `hold` and `release`, with their refusals, and the mail cap of 10 a minute
  (§6, §10).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule"`:
  `doctor` reports stuck state, and `check` and `gc` exist (§3 Stop, §10); `start` and
  `spawn` refuse `host_busy` over `max_load`, `start` refuses an unreadable `prompts` file,
  and `gc` refuses a negative `--older` (§3, §5).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule"`:
  the `usage_limit` code and its match after a turn's end, the `done` and `failed` hook states
  and omp's `usage_limit` markers (§7); the role keys `model` and `effort`, their adapter keys, argv place
  and refusals (§4, §7); the unverified codex adapter (§7, §11); the `advisor` built-in layout
  (§4).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule"`:
  the `notice` hook, its kinds and event key (§6, §9), built-ins run by `plugin-run` (§9
  Trust), and the built-in `notify` plugin with its refusals (`plugins/notify.md`).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "thế thì github có các cli lệnh như git/gh/gh-axi lo rồi mà, còn dùng tool như nào cũng theo dạng plugin"`
  and `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-22: "Anh hoặc lead (Recommended)"`:
  munsu ships no `github` plugin. The Human, or a lead outside the fence, pushes and merges with
  git, gh and gh-axi; writers still commit and never push. `stop` knows work merged only by
  `merge-base --is-ancestor`, and the `stop` hook is apply only (§3 Stop, §9). Item 7 of the 1-9
  list, a fetch in the `github` `start` hook, is dropped.
- ``Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "Default là `direct` còn có config thì thể worktree"``:
  `direct` is the writer default and `git-worktree`, `clone` and plugin providers are opt-in
  (§8, §10); a direct task's start refusals: a detached HEAD, a dirty primary, another live
  direct task on the primary (§3 Start); readers never use `direct` (§4 Validation).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "manager ở nhánh nào thì làm trên nhánh đó, xong việc thì về nhánh main"`:
  a direct task's base is the primary's checked-out branch, and stop switches back to home
  (§3 Start, Stop).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "sao không được writer trên cùng 1 nhánh?? tự phân chia file mà làm chứ, nếu đang ghi trùng file thì gôm lại cho 1 writer"`:
  several direct writers share one checkout and branch, partitioned by file, and only the
  hand-in seat commits (§3 Protocol, §4 squad).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-22: "Duyệt (Recommended)"`:
  a direct task's stop and discard semantics (§3 Stop).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-22: "Đúng, chỉ chuyển nhánh (Recommended)"`:
  stop only switches the primary back to home, when that is safe (§3 Stop).
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-22: "Seat tự chia, munsu chặn tối thiểu (Recommended)"`:
  the per-seat committer identity and the first-parent hand-in refusal are munsu's only
  multi-writer enforcement, an accepted exposure until `fence-darwin` (§2, §3 Hand-in, §6).
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-21: "làm hết backlog luôn đi"`:
  the §10 table shows `harness verify --project`, `spawn -m`, `plugin enable|disable --project`
  and `init`'s flags; §4 and §5 record a spawned seat's own `brief.md`.
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-21: "vậy giữ giống openrig đi"`
  and `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-21: "piggery chỉ tham khảo thui"`:
  seats stay TUIs in tmux or herdr panes, like openrig; headless seats over a harness's own
  protocol and ACP are rejected.
- `Words: Human, typed, 2026-10-19: "munsu dashboard bubbletea, sau lõi (Recommended)"`: the
  `munsu dashboard` command, after the core, and its `charm.land/bubbletea/v2` dependency.
- `Words: Human, typed, 2026-10-19: "nhưng nhớ là phù hợp với munsu, 1 tướng quân nha (general, captain, soilder)"`:
  the rank theme and the default `labels: {lead: general}`.
- `Words: Human, typed, 2026-10-19: "General = lead, giám sát trực tiếp soldier"` and
  `Words: Human, typed, 2026-10-19: "Chốt như vậy (Recommended)"`: the general supervises soldiers
  directly, `captain` exists only in `fleet`, and the built-ins are `solo`, `council-review`,
  `squad`, `council`, `scout` and `fleet`, with the roles soldier, sergeant, reviewer, advisor,
  scout and captain.
- `Words: Human, typed, 2026-10-19: "không quan tâm external ngoài được không nhỉ"`: the question
  that led to the core-only spec.
- `Words: Human, typed, 2026-10-19: "Spec chỉ lõi + giao thức plugin (Recommended)"`: this spec
  covers only the core and the plugin protocol.
- `Words: Human, typed, 2026-10-19: "này chỉ là cli điều khiển các harness backend còn các cli external ngoài thì chỉ là phần plugin thui mà"`:
  the core plus plugins architecture.
- `Words: Human, typed, 2026-10-19: "Chương trình ngoài + hook (Recommended)"`: the plugin
  form (§9).
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3: G, H, I)`: W2, readers on a
  platform with no isolation plugin also refuse without an explicit off.
- `Words: Human, typed, 2026-10-19: "Chấp nhận nguyên trạng"`: under `off`, seats hold full
  credentials, with no extra mitigation.
- `Words: Human, typed, 2026-10-19: "Mặc định strict, muốn off phải ghi rõ (Recommended)"`:
  readers default to the strictest level and loosen only explicitly (the core's opt-in).
- `Words: Human, typed, 2026-10-19: "đưa lại captain nhưng nó là 1 template, có thể chọn template hoặc thay đổi linh hoạt"`:
  captains as the `fleet` template.
- `Words: Human, typed, 2026-10-19: "Cấp được theo template (Recommended)"`: `can_manage`.
- `Words: Human, typed, 2026-10-19: "phần này thêm concil xem" (council 3/3 keep solo, council-review, supervisor-workers, council, fleet; 2/3 add scout; 3/3 skip p2p, pair)`:
  the built-in layouts, with `supervisor-workers` since replaced by `squad` (below).
- `Words: Human, typed, 2026-10-19: "Không chặn"`: process environments stay readable.
- `Words: Human, typed, 2026-10-20: "C + A"` (picked from the manager's options: the watcher
  stops a concluded council or scout itself, as "then `stop`" in §4 says, with no new grant;
  and the fleet captain may stop a child to free a merged writer's slot): the council `stop`
  in §4 and `stop` in the fleet captain's `can_manage`.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3: SHIP-REFUSAL, non-regular seat files are refused)`

Plugin-owned records live in `plugins/fence-darwin.md`.

Spec approval:
- `Words: Human, typed, 2026-10-19: "oki cho teammate chạy làm đi, xóa nhưng các cũ đi"`: the Human's approval of this spec,
  the words for exactly these refusals, each marked "words: pending Human approval of this
  spec":
  - §3 Start: an id with a pending apply;
  - §3 Hand-in: a body over 256 KiB;
  - §6 and §9 Plugin rules: plugin notices never reach a reader;
  - §9 `spawn_wrap` composition: a collision, or `GIT_CONFIG_*`, `PATH` or `HOME` set;
  - §9 Isolation contract: a second isolation plugin, or one without `seat_probe`;
  - §9 Levels: a `level` that differs from the resolved level;
  - §9 Isolation contract: the deny-read on other seats' `files/`;
  - §9 Trust: `exec` outside the plugin dir; reserved names and command collisions;
    quarantine.

**Standing rulings.**
- **Council:**
  - a platform with no isolation plugin is unfenced by opt-in;
  - merge is Human-only (amended for munsu's own PRs, below, and by "Anh hoặc lead
    (Recommended)": the Human or a lead outside the fence merges, see the `github` record);
  - auto review runs on each new hand-in sha;
  - the repo stays private until M4.
- **Human:**
  - no MVP;
  - readers report only to the lead;
  - no self-gating before M4;
  - adapter files, pane and provider interfaces, and the file protocol (superseded by the
    architecture words);
  - per-seat caches with the GOPROXY seed;
  - doorbell delivery;
  - `Words: Human, typed, 2026-10-20: "Duyệt + cho tự merge sau này"`: the agent merges a
    munsu PR itself once an independent reviewer has passed that exact head and the local lanes
    pass. If either is missing, it asks. This amends the council's "merge is Human-only" for
    munsu's own PRs. Spec content, new refusals and scope stay with
    the Human, who may revoke this at any time.
- **Lead decision 2026-10-19:** built-in plugins carry no pin. It reverses the lead's rev 7
  pin; nothing is refused, so it needs no words.
- **Where councils split, the safer side won:**
  - an allowlist env;
  - no bare keys;
  - no herdr view;
  - reserved reader slots;
  - clone readers;
  - the floor raises rather than refusing;
  - undelivered notices climb the tree;
  - a per-role reader opt-in on every platform;
  - no `_` in ids;
  - one request dir;
  - a full `seat_probe` before each seat, not a per-spawn subset;
  - `exec` inside the plugin dir, never absolute;
  - `spawn_wrap` gitconfig additions as a `gitconfig` output field (P, Q), not `GIT_CONFIG_*`
    env (R), which would collide with the core's own entries.

## 13. Open questions

None. Rulings kept:
- **Disabling the isolation plugin** by the Human counts as the writers' opt-in ("Tắt plugin
  = fence: off"), and readers still need the per-role opt-in.
- **Rev 7.1 refusals** ship under the spec-approval words (§12).
- **Built-in plugins** run as `munsu plugin-run <name>` and carry no pin.
- **`clone`** stays in the core, and **the `start` and `tick` hooks** stay.
