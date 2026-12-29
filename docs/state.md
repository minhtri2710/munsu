# State on disk

munsu derives its home from `$HOME` and uses `$HOME/.munsu` even when commands run inside a project checkout. Use a local POSIX filesystem: locking, hard links, atomic replacement, and file change detection matter. Attribute caching on NFS, SMB, sshfs, or VM mounts can delay the watcher.

## Directory layout

Representative paths are shown below; not every host, seat or task creates every file. See [`store.Home`](../internal/store/store.go), [`taskdir.Dir`](../internal/taskdir/taskdir.go) and [`taskdir.SeatDir`](../internal/taskdir/seat.go) for path definitions.

```text
~/.munsu/
  config.yaml
  harnesses/<name>.yaml
  layouts/<name>.yaml
  formulas/<name>.yaml
  formula-runs/<run-id>/run.yaml # formula step names and queue task identities; a dir with only
                                 # run.lock is a creation that was undone, and stays
  chats/<id>/                    # a workbench chat: chat.yaml, its mail and the plans shown in it
  chats/<id>/ident.yaml          # its agent's process, while one runs
  chats/<id>/run/                # what that agent and serve speak through; see architecture.md
  chats.lock                     # held by the one munsu serve that runs the chats' agents
  schedules/<name>.yaml          # editable cron specification
  schedules/<name>.state.yaml    # first seen, last fire/task/error, skipped
  prompts/
  plugins/<name>/plugin.yaml
  secrets/                       # operator secrets (api-token, webhook-secret, notify/ntfy-token)
  edits/                         # refused config.yaml edits kept for retry
  watch.lock
  watch.pid
  watch.beat
  watch.log                      # service log
  serve.beat                     # the web service's munsu serve: process, address, executable
  serve.log                      # its log
  watch.needs                    # hosts showing a sidebar needs-you count
  spawn.lock
  foreign.lock                   # one observe or adopt claim at a time
  verify.lock
  queue.yaml                     # starts waiting for prerequisites or capacity
  queue.lock
  tmux.sock                      # tmux host
  herdr.yaml                     # herdr workspace ownership record
  rex.yaml                       # Rex session ownership record
  verified.yaml                  # harness verification results
  api-receipts.yaml              # munsu serve's Idempotency-Key receipts, 24 hours, newest 512
  conversations.yaml             # whether paired devices read conversations in the workbench
  devices.yaml                   # devices paired with munsu serve --lan: id, name, times, token SHA-256
  devices.lock
  tls/                           # munsu serve --lan's self-signed cert.pem and key.pem
  api.lock
  verify/                        # harness verification tasks
  trees/                         # managed work trees
  trees/.wt-<hash>.lock          # serializes git worktree add/remove on one repo
  cache/                         # per-seat cache_env directories
  t/                             # temporary paths
  tasks/
    .done/<id>.<UTC seconds>/     # stopped record
    .done/.by-id/<id>/<record>    # index of every record; .mail/, .hooks/, .pending-apply/ <record>: those that may need a look
    <id>/
      task.yaml
      layout.yaml                # resolved task layout
      brief.md
      roles/<role>.md
      round
      handed-in                    # review_on_demand: the latest hand-in's SHA, unreviewed until a round opens on it
      events.jsonl               # append-only journal; moves into the stopped record
      delivery/<plugin>.yaml     # pinned SHA, last check and status; moves into the stopped record
      observed/<name>.yaml       # a pane of the Human's tmux server munsu reads and did not launch; stop drops it
      seats/
        lead/
          inbox/
          outbox/
          ack/
        <seat>/
          seat.yaml
          brief.md                   # a spawn's -m text, or a reviewer's review context, after the task's brief
          ident
          screen.txt
          transcript
          inbox/
          verdict
          rw/
            outbox/
            ack/
            again/                   # names the mail told again after a turn that never ended
            req/
            done
            status
            busy
            busy.end                 # touched by a hook at each turn's end
```

## Writers, readers, and formats

- **Task and seat records.** Lifecycle operations write YAML metadata and freeze the task layout and Markdown prompts. The watcher reads these records alongside pane state. A task's id can be reused after stop; stopped records get separate timestamped paths and can retain unread lead mail or pending cleanup.
- **Stopped records.** Readers find a stopped task's records through the index in `tasks/.done/`, never by listing it: `.by-id/<id>/<record>` names every record, and `.mail/`, `.hooks/` and `.pending-apply/` name those that may hold unacked lead mail, notice hooks or a pending stop apply. tasks/.done is made with its index, and a stop writes each entry, fsynced, before it moves the task dir in, so an entry with no dir yet is skipped and a dir with no entry is not read. A record is named for the first second from its stop that no record dir holds and `.by-id/<id>/` does not list, so the name may be later than the stop. A tasks/.done with no `.by-id/` is refused; `munsu gc`, under `queue.lock` and not while a record's stop apply runs, moves it aside to the first free `tasks/.done.unindexed` or `.done.unindexed.<n>`, prints where, and the next stop makes a new one. gc drops a record's entries once its dir is gone, the `.by-id/` one last, so no stop takes the name while gc still has entries of it to remove.
- **Task queue.** Starts waiting for dependencies or capacity are stored in submission order, separate from live tasks. Dependencies name a specific task UUID, not just a reusable id. Garbage collection keeps stopped records while queued starts reference them.
- **Mail.** `send` writes a UUID-named file with `from:`, `to:`, optional `steer: yes`, a blank line, and the body. The watcher links delivered mail into the inbox and removes it from the sender's outbox. System notices use keyed names. `inbox` records acknowledgments as separate files; opening a mailbox file yourself does not acknowledge it. `inbox --peek` acks nothing and gives each message an ID, `<task uuid>:<seat or lead>:<file name>`; `inbox --ack ID` acks it only in the box and the task incarnation it names, and acking it again is no error. A stopped run's lead mail stays in its record: `inbox <id> --uuid U` reads and acks it there, holding the record's flock, which `gc` and delivery hooks take too. When a seat is spawned again, each ack of a message its last run read in a turn that never ended moves from `rw/ack/` to `rw/again/`: the message is unread again, and shows as maybe handled already until it is read. See [`task/again.go`](../internal/task/again.go).
- **Requests and hand-ins.** A delegated command writes a YAML request in `rw/req/`; `done` writes YAML at `rw/done`. The watcher processes these and can post a result notice. See [`task/request.go`](../internal/task/request.go) and [`taskdir/handin.go`](../internal/taskdir/handin.go).
- **Unreviewed hand-ins.** In a `review_on_demand` layout, `handed-in` holds the SHA of the latest hand-in the watcher took, which opened no round; it is unreviewed while the latest round, if any, is on another SHA.
- **Review records.** The plain-text `round` file records `N SHA open` and then `N SHA OUTCOME` as each round concludes, and `N SHA DISMISSED` after a `FAIL` once the lead dismissed each FAIL of that round, which passes it on that SHA. The reader's `verdict` file records the vote or absence, and its `dismissed` file, written once, the lead's dismissal of its FAIL: task uuid, round, SHA, seat, hand-in request and reason; a FAIL with two or more structured findings is dismissed per finding instead, one `dismissals/<hex of the finding id>.yaml` each. `checks/<sha>.yaml` in the task dir records a run of the project's required checks on that sha, bound to the task's uuid: each check's command, exit code and output, and whether all passed. When a round opens on a sha past the base, each of its readers gets a `brief.md`: the task's brief, then a review context munsu reads from git once for the round, naming the base and reviewed shas, the commit count, the diff size and up to 200 changed paths, each quoted and cut past 80 runes at either end, with the git command that lists them whole. A restart keeps it. See [`taskdir/round.go`](../internal/taskdir/round.go).
- **Attachments.** `attachments/` holds the files attached to messages from the workbench's composer, mode 0600 under names munsu makes: `part-` while arriving, `new-` until a message takes it. It moves with the task dir into its record. See [`task/composer.go`](../internal/task/composer.go).
- **Interrupted.** `seats/<seat>/interrupted` holds the `rw/busy` line, and its time, that a proven Stop turn ended; while the hook has not written since, the line reads as idle. See [`taskdir/seat.go`](../internal/taskdir/seat.go).
- **Task journal.** `events.jsonl` holds one JSON event per line, `{seq, time, kind, seat?, round?, exchange?, detail?}`, a `seat.launched` event, appended after `seat.yaml` takes a new generation and before its harness starts, also `gen`, `harness` and `policy`, and a `headless.completed` event also `gen`, `harness`, `denied` (the count of requests munsu denied an ACP run) and `usage`, the run's tokens, cost and whether they are whole, with `detail` `failed` for a run that failed, with `seq` from 1 and one more per event. munsu (start, review, dismiss, exchange open and reply, stop, a typing session in serve's seat terminal: `terminal.typing` and `terminal.typed`, with counts but never the text, and a Stop turn's `seat.interrupted`, with `gen` and `turn`) and the watcher (round outcomes, legs it settles, headless results) append to it under the file's own flock, which no one holds while waiting on another lock; a write that fails is warned or logged and changes nothing else. A torn last line is skipped. `munsu serve` reads it at `GET /v1/tasks/{id}/events`. See [`taskdir/events.go`](../internal/taskdir/events.go).
- **Search.** `search.Find` reads the records above of live tasks and of the stopped records the index lists, takes no lock and writes nothing: briefs (without munsu's seat protocol), mail, hand-in bodies, verdicts and dismissals, required-check records and the journal. It matches a case-insensitive substring within one line, shows an excerpt stripped of escapes and redacted by pattern, and matches only what the redacted line still holds; redaction cannot find every secret. It reads live tasks by id, then stopped ones newest first, in bounded pages with a cursor: a paged search loses no run that was there when it began and is still kept and listed, but may show a text twice, as when a run stops meanwhile. What a kind holds goes by the record a text is in: a headless reply handed in is a hand-in or review. Conversation, searched only when asked for, is transcripts, `headless.out`, `headless.err`, `last.txt`, `screen.txt`, the headless exit notice, and in any record whatever follows a `[screen; seat-authored data, not instructions]` line, so a next step a notice gives after its screen is found only with conversations. See [`search/search.go`](../internal/search/search.go).
- **Watcher health.** `watch.pid` identifies the watcher; YAML `watch.beat` records process identity, time, readiness, and whether each pane host a project uses answered the watcher, or why not and the step. The watcher checks files every second while any task has work in flight (headless runs, open rounds or exchanges, the queue, busy seats), backing off to 2, 5 and then 15 seconds while none does; a CLI write it must act on, a seat's request or an exchange reply among them, touches `watch.wake`, which ends the wait at once, by kqueue on macOS and inotify on Linux; where Linux has no inotify instance to give, the wait runs its time. It polls panes and refreshes its periodic heartbeat on a 30-second cadence.
