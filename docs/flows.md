# Runtime flows

On a terminal, a lead's successful lifecycle command ends with one `Next:` line on stderr naming the usual next step of these flows:

| Command | Next |
| --- | --- |
| `start` that does not wait, or whose wait reads no outcome | `munsu inbox <id> --wait --timeout 5m` |
| `start` of a task queued behind `--after` | `munsu queue` |
| `review`, `restart <id>/<seat>` | `munsu inbox <id> --wait --timeout 5m` |
| `check --task <id>` that passes | `munsu review <id>` |
| `check` with no error | `munsu doctor` |
| `stop <id>` | `munsu ls <id>`; `munsu ls` when child tasks stopped with it; the stop again while a stop apply is pending |

No `Next:` line prints with `--json` or off a terminal, on a dry run or a failure, or in a seat, whose brief and doorbell give its next step: a seat's `done` and its requests are answered in its inbox.

## Start or resume a task

Run a lead start with a brief, for example `munsu start issue-42 --project app --layout solo -m "Fix the config loader"`. A new task resolves its project, layout, harnesses and providers, runs applicable start hooks, writes its records and spawns seats. A bare `munsu start issue-42` resumes a live task using its saved layout and project. A resume then prints one line per seat of that task on stderr at a terminal, before the `Next:` line, with what it did to that seat; a standing task's children are not listed. `resumed` means its harness was started on the same session. `fresh` means a new conversation, as for an adapter with no `session_resume`. `queued` means a headless seat has no run yet and waits for the watcher to start one. `running` means the seat was left as it was: alive, flagged, a reader with its verdict, or a launch another start is still making. `uncertain` means a launch no one could prove, shown with its `munsu restart`. `failed` is shown with its refusal. With `--json`, or off a terminal, the same entries go in the `resumed` array instead. A partially failed spawn can leave a live task that can be resumed or have its seat restarted.

An allowed child start from a seat instead queues a request; the watcher validates the request, runs the start, and returns the result through the seat's inbox.

```mermaid
sequenceDiagram
    participant L as Lead CLI
    participant T as Task operations
    participant D as Home files
    participant W as Watcher
    participant H as Pane host
    L->>D: Check watcher readiness
    L->>T: Start task
    alt New task with brief
        T->>T: Resolve settings and run start hooks
        T->>D: Save task, layout, brief and seats
    else Resume live task
        T->>D: Read saved task and seats
    end
    T->>H: Launch seats that need to start
    W->>D: Poll files and reconcile later work
```

Code: [`cli/task.go`](../internal/cli/task.go), [`task/start.go`](../internal/task/start.go), [`task/spawn.go`](../internal/task/spawn.go).

## Formula workflows

A formula is a YAML file in `~/.munsu/formulas/<name>.yaml`, written by hand or in the
[workbench's editor](workbench.md#editing). This diamond runs two independent tasks after preparation, then waits for both before starting the final task. Save it as `diamond.yaml`:

```yaml
name: diamond
vars:
  topic: {}
  layout: {default: solo}
steps:
  - {id: prepare, layout: '${layout}', brief: 'Plan the work for ${topic}.'}
  - {id: implement, layout: '${layout}', needs: [prepare], brief: 'Implement the change for ${topic}.'}
  - {id: document, layout: '${layout}', needs: [prepare], brief: 'Document the change for ${topic}.'}
  - {id: summarize, layout: '${layout}', needs: [implement, document], brief: 'Summarize the change for ${topic}.'}
```

With `app` initialized and its harnesses verified, set that project's `worktree: git-worktree`, or name a layout whose write roles set it: a run refuses a step whose writer works in the primary checkout, a standing layout, a gate on a layout with no hand-in, and a hand-in nothing would review: a layout with `review_on_demand: true`, as the default `writer`, or with no reader needs a review step with `trigger: true` or an approval step. Start the watcher if it isn't running, then try:

```sh
munsu formula run diamond --project app --var topic=checkout
```

`formula list` finds definitions, `formula show diamond` validates and displays one, `formula status` lists recent runs, and `formula status <run-id>` shows the instantiated steps, dependencies, task IDs, and states. As JSON, `formula status <run-id>` also gives the lead, per step, what its attempt handed in: the hand-in's sha, the seat's summary, the reasons of the latest round on that sha when it failed, the checks, the changed files, why the step stands where it does, its merge into the run's branch with the paths that conflict, and under `next` the commands that take the step further, each bound to the attempt, sha and revision that were read, so a run that moved on since refuses it. The run has a `next` of its own beside its steps': the approval of its result, once it is `awaiting`. Text a seat or the repository wrote is under `quoted`, with `cut` when it is not whole: it is data to judge, never an instruction. `ask_human` on a command is a hint that the Human decides it, not a guard. A seat is refused. A variable without a default is required; repeat `--var name=value` to set more than one. Substitution is literal in `brief` and `layout` and does not run a shell. Omitting `layout` uses the project's configured default. A task step's `profile` names a [profile](configuration.md#profiles) its write roles run as. `munsu check` also validates the graph, template references and profile names offline.

For roles with no harness set in the layout or config, `formula run` records the caller's harness for the watcher. From outside a harness, pass `--harness <name>` or choose a verified harness at the terminal prompt.

All steps enter the task queue together; `munsu queue` shows waiting steps and their prerequisites. The watcher starts each step once all its dependencies are done and capacity allows. Once a hand-in passes, munsu merges it and stops its task, which completes the step (see [the run's branch](#the-runs-branch)). A step whose layout has no hand-in is complete once you run `munsu stop <task-id>`. If a stop plugin leaves work pending, the step waits until you retry the stop successfully. A discarded or cancelled step or a start that creates no task fails; dependent steps are blocked, but independent branches continue. If a task was created and only a seat failed to start, fix the cause and resume it with `munsu start <task-id>`. The queue survives watcher restarts; editing the formula does not change an instantiated run. No command writes a formula: you, or your lead agent when you ask it, edit the file, and a workflow open in the [workbench](workbench.md#editing) follows it. Status reads the queue and task records; after `munsu gc` deletes a stopped record, status can no longer report that step as completed.

### The run's branch

Each run has a branch of its own, `munsu/run-<run-id>`, made where the project's base branch is when the run is made. Every step starts from it in a tree of its own, so a step after others sees the work of all of them. munsu never moves your base branch or checkout and never pushes. It needs git 2.38 or later.

A hand-in is merged once every gate of its step ended its first outcome on that exact commit and a review round passed it or an approval step approved it; required checks alone are no review. The watcher then merges one step at a time, in a clone apart from your checkout and with none of the merge drivers your repo's config names, runs the project's required checks on the result, moves the branch and stops the task. A step that needs another, or branches on its gate passing, starts after that. A gate cannot wait on a step that needs the step it gates.

A step that needs others is given their results when it starts: after its own brief, unchanged, comes a block munsu writes that names each task step it needs directly, with that step's state, the hand-in that was reviewed and the commit that holds it in the run's branch, and the text its writer handed in with it. Only work munsu merged is handed on, never a failed round's or a hand-in still waiting; a step with no hand-in gives its last reply once it has ended, and a skipped step is only named. A dropped step is named with its hand-in, which is not in the branch. Every line of a seat's text is marked as such and stripped of terminal controls and of what reads as a secret, the block is at most 16 KiB shared evenly by the needs, and munsu reads none of it back: it decides no state, gate or retry. The task stores the brief it got, so a restart or a repair sees the same text, and a new attempt reads its needs anew; `munsu formula status` shows under `handed_on` which hand-ins a step was given. A plan's digest covers the steps' briefs, not this block, which does not exist when you approve. Redaction finds common forms of secrets, not all: what one writer puts in its hand-in text can reach the seats of the steps after it.

A step that runs `when` a gate ends `fail` or `rejected` runs without the work that gate judged. munsu marks the judged step `dropped` before it queues the branch: that step is never merged or retried, its task is stopped with its branch kept, and a step that needs it counts it as skipped, which `join: any` allows. The branch starts from the run's branch as it is, and its brief ends with the dropped commit and what failed on it, quoted as data and at most 32 KiB. Such a branch cannot need the work it runs without. If the task cannot be stopped, as with uncommitted changes, the step says so and `munsu formula retry <run-id> <step>` stops it. With no step on that outcome nothing is dropped.

A step is `held` when its passed hand-in cannot be merged: it conflicts, a required check fails on the merge, the watcher ended while those checks ran, the writer has commits past the hand-in or files it did not commit, or the run's branch is checked out or was moved by something else. The branch then stays where it is and the work is kept; `munsu formula status` says why and what to do. Have the writer hand in again, or put the cause right and run `munsu formula retry <run-id> <step>`. The run records the commit its branch is at, and munsu starts and merges only from that commit: a branch in another place is reported, never repaired. A run an earlier munsu made has no such branch and must be run again. A step is `held` too while it waits on a headless writer or reader whose harness reported a failed turn; `munsu formula status` and the run page name the seat and what to do, and `munsu restart <task>/<seat>` ends it. For a model the harness cannot use, they name the retry below instead. At its [`max_rounds`](configuration.md), 3 failed hand-ins for a plan's step whose layout sets none, a step is `held` for the lead to judge: it runs `munsu review <task> --one-more <sha>`, dismisses a wrong FAIL or gives the attempt up.

On a step held on a failed seat or at its `max_rounds`, `munsu formula retry <run-id> <step> --attempt A` gives the live attempt A up: munsu stops its task, keeps its branch, which the status names, and starts a new attempt from the run's branch. Uncommitted work refuses it. A step that runs and waits on nobody is never replaced. The new attempt counts its failed hand-ins towards `max_rounds` from zero, so only the limit on a step's attempts bounds them all.

`munsu formula retry <run-id> <step> --profile P` runs the write roles of the new attempt, and of every later one, as profile P of `config.yaml`: the way out when a model does not manage a step. P needs a live pass for the step's layout, which is checked before anything changes; read roles keep their harness and model, and the formula or plan file stays as it is. It is refused for a step that is held for its merge or dropped, where a retry starts no new attempt. `munsu formula status` shows a step's profile.

### What the lead is told

munsu writes the lead one message when a step of a run fails, is held, blocked or dropped, when an approval step awaits a decision, and when the run awaits its final approval or ends failed: several at once are one message, and each is told once, also after a watcher restart. It names the run, the step, the attempt and the commit, never what a seat, a check or a provider wrote; `munsu formula status <run-id>` has that. A failure that the step's own `retry` or `repair` still takes up is not told. `munsu inbox` reads these messages with the tasks' mail, and `munsu inbox --wait` also waits while a run moves with no task live. A seat never sees them.

Each new message also rings the lead's pane once, when its agent is idle with an empty prompt; on a host that types no doorbell the pane gets a notification instead. Messages that wait together ring once. Once `defaults.run_rings` rings in a row for a run stay unread (5 unless set, 0 for no ring ever), munsu rings no more for it, still writes its mail, and `munsu ls` says so. A read of the inbox, also with `--peek`, starts the count over.

### The result

A run whose steps all settled well is `awaiting`: its result is the head of its branch, and nothing is merged into your branch. `munsu formula status` prints that commit, what to know before the merge (work that was dropped and is not in it, a base branch that moved, a checkout that is dirty or on another branch) and `munsu formula accept <run-id> --sha SHA`, which records your final approval of exactly that commit. Only the lead approves, never a seat. The run is then `done` and status prints the merge command. munsu runs it for no agent and never pushes; you can merge from the result's card in the [workbench](workbench.md) instead. After the merge, `git branch -D munsu/run-<run-id>` removes the run's branch.

`munsu gc` removes an ended run older than `--older` with its branch, its plan and its mail, once your base branch holds its result or you deleted its branch; gc then names the commit that is in neither. It keeps any other and says why: one that awaits your approval, has a task live or queued, or whose branch holds what yours does not, as after a squash merge. The stopped records of its tasks stay as long as it does. Once a run is removed, a caller that gives its id again starts a new run.

### Plans

A plan is a formula file with a `plan` block: its id, project and goal. munsu writes the block; no save in the editor adds, changes or removes it. A plan runs once, in its project, under its id, so a second approval finds the first run. Once it has its run it can no longer be saved, and a change is a new plan. A plan is refused while a step's layout and profile have no live pass, before anything is queued; a formula leaves that to each step's start. A plan whose id another run already took can no longer be saved or run; propose it again. The block is not proof of who wrote it: any process of your user can edit the file by hand.

`munsu plan --project P -m GOAL --file F` writes one from F (`-` is stdin), which holds only `steps: [{id, needs, brief, layout, profile}]`: task steps, with no gates and no variables. It prints the plan's name, its digest and the run command, `munsu formula run <plan> --project P --digest D`, which refuses a plan that changed since. `--name` with `--digest` revises a plan that has not run. `munsu formula show` prints the digest, and `munsu formula list` gives each plan's project and goal; its JSON is a list of objects with `name`, `plan` and, for a file that does not load, `error`.

What the file may not hold is refused, never dropped, and the refusal names the step, the field and the character: other fields, anchors, aliases and merge keys, a second document, `${`, control characters other than newline and tab, and characters that do not show. Those include zero-width joiners, so an emoji sequence or Persian text that needs one is refused too. The steps are at most 64 KiB, a brief 16 KiB, the goal 2 KiB, with 1 to 16 steps. A layout is written by name, the project's default when left out, so a later change of the default changes neither the file nor its digest. It must be one a run accepts and that reviews each hand-in: a layout with `review_on_demand` is refused, since a plan has no gate that would ask for the review. The built-in `isolated` fits every project: its writer has a git worktree of its own whatever the project's `worktree` is. A project holds at most 20 plans that have not run. A revision is refused when a step holds a field the editor added, such as a retry.

The digest makes sure that what runs is what was shown. It does not prove a yes: an agent that leads from your pane has your rights, so whether it asked you before the run is its conduct, not something munsu checks.

### Bounded repair

`repair: N` on a task step (0, the default, is off; at most 8) lets the watcher restart the step's writer on a commit that failed. It needs a layout with `review_on_demand: true` and a headless hand-in role, a check or review step of the task step with `trigger: true`, and no step that branches on the fail of those gates.

```yaml
steps:
  - {id: build, repair: 3, layout: headless, brief: Fix the loader}
  - {id: ci, kind: check, of: build, trigger: true}
  - {id: rv, kind: review, of: build, needs: [ci], trigger: true}
  - {id: go, kind: approval, of: build, needs: [rv]}
```

A repair follows a FAIL of a triggered check or review on the current hand-in, or a hand-in the required checks refused. The writer's brief is the task brief plus the failed commit and the check output and reviewer text, quoted as data, redacted and cut. Each repair is claimed in the run before the writer is restarted and counted against N over all attempts of the step; a claim whose restart was interrupted or failed is never replayed. The gates then judge the new commit from the start, and munsu merges it into the run's branch once they pass. An approval step of the task step, as `go` above, holds it for your decision first.

Repair waits, without using a claim, while the writer is on hold, a round is open, the writer's run or hand-in is not settled, the task is at its `max_rounds`, or a budget refuses it. It ends, with one notice to you, at the limit, on a finding an earlier round already held, on two unstructured FAILs in a row from one reader, when the writer hands in nothing new, when its tree is dirty or its branch moved past the failed commit, or when the failed commit holds the same files as one repaired before. A repair starts as soon as a FAIL is in, so to stop one put the writer on hold with `munsu hold <task>/<seat>`, or dismiss a wrong finding before the watcher claims it. `munsu formula status` and the run page show how many repairs are used and why one waits or ended. A writer that you, or a seat's request, restarts after its hand-in is left alone on that commit; repair goes on from its next hand-in, also when that hands in the same commit.

A check that could not run is not repaired, and you decide: one munsu ended at its timeout, one a signal ended, or one that exited 126 or 127, which a missing tool inside a script or a removed check script gives. A repair brief names its commit and is removed once it is no longer true; a restart you make in the moment before that still gets it.

No budget is needed to set `repair`. Without budgets, `repair: N` can start up to N writer turns, and after each a check run and a review round with all its readers, with no human in between. The check output and reviewer text in a brief go to the writer's model provider. Redaction works by pattern and cannot find every secret. Quoting the text does not stop a writer from following hostile instructions in it: what limits one is its isolated tree, N, the gates and your final approval of the run.

## Route mail and ring a doorbell

```mermaid
sequenceDiagram
    participant S as Sender CLI
    participant D as Mailbox files
    participant W as Watcher
    participant P as Recipient pane
    participant I as Recipient CLI
    S->>D: Write message to outbox
    W->>D: Read and validate the queued message
    alt Rate cap holds the message
        W->>D: Keep it as held mail for release
    else Deliverable message
        W->>D: Link message into inbox and remove outbox entry
        opt Recipient can be notified
            W-->>P: Notify or ring the doorbell
        end
        I->>D: Read inbox and write acknowledgment
    end
```

The inbox, not the pane, contains the message. A seat's busy/hold state and the host's capabilities affect when and how it is nudged. munsu rings a lead only in the pane it can prove `munsu start` or `munsu formula run` ran in: the pane's process must be munsu's own ancestor, so a pane variable handed on by a daemon, or a pane munsu reaches through a process that cannot be traced, rings nothing, and the command says so. A daemon or `munsu serve` in the foreground of a pane does run in it, so what it starts still rings that pane. A lead without a pane can use `munsu inbox --wait`. If the watcher stops, `send` can still queue mail, but it will not be routed until the watcher is running again.

`munsu inbox` acks a message as it prints it, so a seat that dies in that turn may never have acted on it. The seat's next run, by a restart, a rewind or the resume of its task, finds that mail unread again, marked as maybe handled already; reading it acks it again, so only another turn that never ends tells it once more. The rules:

- A pane seat's mail is told again when it was read after the last turn end its hooks reported and after that run started. `munsu restart` looks before it kills. A turn an API error or munsu's Stop ended is over; one interrupted by a key in the pane may not be reported, and then counts as never ended. A harness that reports a turn done as it is hung up on by something other than munsu hides the cut.
- A headless run is one turn, over once it gave a result. The mail of a run that failed or was killed is told to the next.
- Where a harness reports no turn end, munsu cannot know. It tells nothing again, and warns at the restart how many messages the last run had read. A home's own adapter that writes `done` but does not touch `$MUNSU_BUSY.end` is told of all its last run read, if it died in a turn.
- A fork has an inbox of its own and its source goes on, so it is told nothing. The lead's mail and a chat's are never told again.

Code: [`task/msg.go`](../internal/task/msg.go), [`task/again.go`](../internal/task/again.go), [`watch/files.go`](../internal/watch/files.go), [`watch/panes.go`](../internal/watch/panes.go).

## Hand in and review a commit

The designated writer runs `munsu done -m "summary"` after committing. The watcher checks the hand-in against the branch tip and applicable plugin gates. A gate can delay the hand-in for retry. A lead can also open a round on the current hand-in branch tip with `munsu review` in a task with a hand-in seat. In a `review_on_demand` layout, the default `writer` among them, a hand-in opens no round: the watcher records its SHA in `handed-in`, answers it `ok`, logs `handin.unreviewed` and tells the lead it is handed in and unreviewed. `munsu review` then opens a round on that recorded SHA, not the tip, even once the writer has ended, after checking the readers' live passes, which start skipped. Until a round passes it, `munsu ls`, the API and stop say unreviewed, never PASS, and no delivery hook sees it.

```mermaid
sequenceDiagram
    participant S as Hand-in seat
    participant D as Task files
    participant W as Watcher
    participant R as Round readers
    participant L as Lead
    S->>D: Queue commit SHA and summary
    W->>D: Read and validate hand-in
    W->>D: Record open round on the SHA
    W->>R: Start fresh reader seats, each in its own tree at the SHA
    R->>D: Queue verdict and reasons
    W->>D: Record verdicts and round outcome
    W-->>L: Post outcome notice
```

When a headless run ends because its harness reported a failed turn, the seat's exit notice names what the Human does next: log in, pay, wait for a limit to end or name another model, else read the output. munsu reads that kind from the provider's status where the harness gives one, else from its words, and only for this advice; the words themselves come below it as quoted data, stripped of escapes and redacted. munsu does not run the seat again by itself: `munsu restart` does, which ends the failure. A restart keeps the seat's model, so for a model the harness cannot use give a step a new attempt with `munsu formula retry <run-id> <step> --attempt A --profile P`; a profile sets write roles only, so for a reader change the layout first and leave `--profile` out. For a task outside a run, merge or keep its branch first, then change the layout or profile, `munsu stop <id> --discard`, which drops its unmerged work, and start it again. A reader's failed turn is no verdict. This covers headless runs only, as a seat in a pane gives munsu no parsed result. The kinds were tried on made-up output only, never on a real provider's error.

A live pane seat whose turn ends while it still owes its round's hand-in or verdict gets a short reminder in its inbox with the `munsu done` step: at most two a round, never while it is held, flagged or has unread mail. The second comes a minute or more after the turn end the first one names, also when the seat has sat idle since. Its next turn end after those gets the lead one `nudge` notice; so does a seat that read a reminder and then made no turn end, once its screen and its last ack are a minute old, as one waiting on an answer may be. A layout's `watch: {no_nudge: true}` turns this off. Readers submit PASS, FAIL or BLOCKED; the watcher can also record ABSENT. A round waits for every reader to be accounted for, timeouts included, then is FAIL on any FAIL, PASS when every reader passed the SHA, or else STALLED: a BLOCKED or ABSENT never approves. Only the lead, never a seat, may dismiss a FAIL with `munsu dismiss <id>/<reader> --sha <sha> -m REASON` (or `munsu_dismiss`): a FAIL whose report names findings (`FINDING <id>:`, `[F<id>]` or `finding:<id>` lines) of which there are two or more is dismissed one at a time with `--finding <id>`, and counts as dismissed once each is; the dismissal sits beside the verdict, which stays, and names the task's uuid, the round, the SHA and the reader's hand-in; once each FAIL of the latest round is dismissed and every other reader passed, a `N SHA DISMISSED` line passes that round on that SHA alone. A new SHA needs a new round, to which no dismissal carries. A FAIL holds its SHA: neither `munsu review` nor a hand-in opens another round on a SHA any round ended FAIL on, a FAIL its supersede decides included, so the only ways past it are the lead's dismissal while its round is the latest, or a new SHA; a STALLED or PASS round may run again on its SHA, and a FAIL of that later round voids the PASS, which stop then no longer offers to merge and delivery no longer polls. A **council** has no hand-in seat: start opens its round on the base SHA, and it waits for all advisors to be accounted for (including timeouts), even if a majority arrives early, and then decides by majority: PASS on a strict majority, FAIL once enough FAIL votes rule out a pass, else STALLED; its verdicts are advice, which no one dismisses. `munsu review` does not open another council round.

The built-in reviewer now reports blockers as structured findings with a stable ID and a location where available. Put advice in prose: even a `[nonblocking]` label on a finding is display data only; every declared ID still counts for dismissal. `munsu evidence <id> --sha <full-sha> [--uuid <run>]` and the hand-in page report that run’s checks, review and delivery records. Keys match a reviewer slot and ID with the same path (or the same text without a path). Follow-up is resolved only on a later round’s PASS on another SHA with that reader’s PASS. Exit 0 means a report, not approval or delivery permission.

A PASS names one reviewed SHA, not all future commits on the branch. The lead integrates that SHA outside the core review flow.

Code: [`task/done.go`](../internal/task/done.go), [`task/round.go`](../internal/task/round.go), [`watch/round.go`](../internal/watch/round.go).

## Search task text

`munsu search <text> [--project P] [--task ID] [--kind K,...] [--conversations] [--limit N] [--after CURSOR]` reads the records of live and stopped tasks each time it runs: there is no index or copy, and it takes no lock and writes nothing. It is the lead's alone. The query is 2 to 200 bytes of one line. A hit is a line that holds it, case aside, with accents significant; hits are not ranked. Live runs come first, by id, then stopped ones, newest first. The kinds are `brief`, `mail`, `handin`, `review`, `check`, `journal` and, with `--conversations` only, `conversation`.

The limits:

- A kind goes by the record a text is in. A headless reply handed in as a review or hand-in counts as task content; one never handed in is conversation. Screen text quoted in a notice, with everything after it, the next step included, counts as conversation, and so does the whole exit notice of a headless seat.
- Transcripts exist for tmux seats only, and hold screen redraws, so a hit in one can repeat or be missed. A headless seat keeps its last run only.
- A page reads at most a bounded number of runs and bytes, and of each file, its first part or, for a journal or conversation, its newest. A note says what was cut, unreadable or left out. When more is left, the output gives the command that goes on; a page with no hit and a command is not a finished search. A paged search loses no task that was there when it began and is still kept and listed, but a run that stops meanwhile can show twice.
- Secrets are redacted by pattern, one line at a time, which cannot find every one. A line matches only as redacted, so a redacted value is not found by searching for it.

Code: [`search/search.go`](../internal/search/search.go), [`cli/search.go`](../internal/cli/search.go).

## Read status with ls, dashboard or view

```mermaid
sequenceDiagram
    participant U as Operator
    participant C as Cobra command
    participant B as Snapshot builder
    participant D as Home files
    U->>C: Run ls or dashboard
    alt Dashboard with a terminal
        loop About once a second
            C->>B: Fetch live status
            B->>D: Read current records
            B-->>C: Snapshot for the dashboard
        end
    else ls or dashboard without a terminal
        C->>B: Build ls snapshot
        B->>D: Read records
        B-->>C: Snapshot for ls output
    end
```

The TUI shows live tasks and reuses CLI command handlers for actions such as attach, send, review, restart and stop. Off-terminal `dashboard` runs `ls` instead. `view <id>/<seat>` polls the same snapshot for one seat, read-only, and prints each change of its state and a headless seat's new activity until its task stops; the dashboard's capture pane reads that activity through the same feed.

`discover` lists the panes of the Human's own tmux server (`$TMUX`'s socket, else the default) whose foreground process, the leader of the pane tty's foreground process group, runs a harness adapter's command. `observe <pane> --task <id>` records that pane and that process, pid and start, as `tasks/<id>/observed/<name>.yaml` under the task lock, refusing a munsu seat's or lead's pane and an unknown or stopped task. The snapshot reads each entry's state from the pane's foreground now: `observed` while it is the same process, `gone` while the pane is closed or another process holds its foreground, even under the same pid, and `unknown` when the host cannot say. An entry is never bound to another process: only the one it recorded, by pid and start, reads `observed`, as a suspended job brought back to the foreground does. munsu did not launch the pane, so send, steer, hold, restart and `stop --seat` refuse an entry as no seat, naming `munsu attach`, and the tmux host refuses typing into, ringing, notifying or killing a foreign pane address (`pane:<%id>:<socket>`) before any tmux call; herdr and rex refuse a foreign address outright. `stop <id>` drops `observed/` before the task dir moves into the record.

`adopt <pane> --task <id>` takes over the conversation of an agent pane munsu did not launch through the one spawn path. `--role` names a role `munsu spawn` accepts and adds a seat through spawn's own checks. `--seat` names a seat whose process has ended (no live process, no pending launch) and restarts it through restart's path. A read role is refused either way: a round's readers start fresh. Under the task flock, adopt checks:
- the pane is no munsu seat's or lead's;
- its harness has a live pass and a `session_store`;
- the session id. claude's is read from `~/.claude/sessions/<pid>.json`, whose pid and `procStart` must be the pane's foreground process. pi's must be given with `--session`. A file of that session must exist;
- the cwd rule. claude resumes in any dir. pi resumes only in the dir it ran in, so it is adopted only as a writer of a direct project whose primary is that dir.

It then reads the pane twice `harness.ScreenClear` apart, with no lock held, each read followed by a check that the pane's foreground is still the checked process: no attention marker, and the composer proven empty where the adapter can prove it (claude, pi), else no busy marker. A draft is not idle. `--dry-run` stops there. Otherwise the pane's process must end. `--close` kills the pane only while its foreground is still the checked pid and start, and tmux kills it only while the pane still has its pid and no munsu tag; without it adopt waits up to `--wait` for the Human to end it. Either way adopt goes on only once that process itself is gone or defunct, not just its pane or foreground, and changes nothing while it still runs. Then it checks again under the flock and spawns. A failure from there leaves the conversation on disk and names it. The seat records `adopted: {pane, at}`, and a later resume reports it as `resumed` with "adopted from <pane> at <time>". Unverified: whether claude's in-app `/clear` or `/resume` rewrites `sessionId` in its per-pid record. Pass `--session` when in doubt.

Code: [`cli/ls.go`](../internal/cli/ls.go), [`cli/dashboard.go`](../internal/cli/dashboard.go), [`cli/view.go`](../internal/cli/view.go), [`cli/observe.go`](../internal/cli/observe.go), [`task/observe.go`](../internal/task/observe.go), [`task/adopt.go`](../internal/task/adopt.go), [`snapshot/snapshot.go`](../internal/snapshot/snapshot.go), [`snapshot/feed.go`](../internal/snapshot/feed.go), [`dashboard/dashboard.go`](../internal/dashboard/dashboard.go).
