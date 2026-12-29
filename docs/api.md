# HTTP API and webhooks

`munsu serve` is an opt-in process for one munsu home, in the foreground or as a
[web service](deployment.md#web-service). It does not replace
`munsu watch` or the watcher service, which must be ready to start tasks. Outside a seat,
`munsu serve` makes the operator token on its first start: 32 random bytes as hex in
`~/.munsu/secrets/api-token` (the dir mode 700, the file mode 600). It never replaces a file that is
there; one that is invalid, readable by others or a symlink still refuses the start. To choose your own
token, write it first:

```sh
mkdir -p -m 700 ~/.munsu/secrets
(umask 077; set -C; openssl rand -hex 32 > ~/.munsu/secrets/api-token)
munsu serve
```

A SIGHUP reload never makes the token: a missing or invalid one keeps the current credentials. The
webhook secret below is never made for you.

The listener is plain HTTP on `127.0.0.1:7373` by default. `--listen` only accepts a literal
loopback address and port (IPv6 example: `[::1]:7373`). Every `/v1/` route requires
`Authorization: Bearer <api-token>`. The same listener serves the [browser workbench](workbench.md)
at `/`, which needs no token from this machine: [who gets in](workbench.md#who-gets-in). Treat the token as lead access to **every** project in this
home; it can start coding agents. Use a trusted tunnel or TLS proxy if a remote client needs access.
`munsu serve --lan` opens only the workbench to paired devices on the LAN, over HTTPS; the API and
the token stay loopback-only (see [Deployment](deployment.md#phones-on-the-lan)).
Do not pass the token to seats or a webhook receiver. Secret files must be private regular files
containing 32–128 URL-safe characters (a trailing newline is fine). Because built-in harnesses run
seats with approval bypass under the same OS user and `$HOME`, file permissions (`0600`) isolate
`~/.munsu/secrets/` from other OS users, not from an adversarial or prompt-injected seat; run
untrusted repositories inside an isolated container, VM, or dedicated OS user.

Serve reads credentials at startup and again on `SIGHUP`, so rotate them without a restart: write
the new files, then run `kill -HUP <serve pid>`. A reload checks the files as startup does; if any
is invalid, serve logs why and keeps the credentials it had. Requests and webhook attempts after a
successful reload use the new ones. Ctrl-C or `SIGTERM` stops serve.

## Routes

| Method and path | Result |
| --- | --- |
| `GET /v1/health` | `200` with `status: "ok"`, the `watcher` state (`ready`, `starting`, `stale`, `stopped` or `unknown`), and, once the watcher has written a heartbeat, `watcher_beat` (its last heartbeat) and `watcher_ready` (the end of its first pass) in UTC. |
| `GET /v1/tasks` | `200` with `tasks` (live only) and `skipped` (unreadable live task records). |
| `GET /v1/tasks/{id}` | `200` with the live task, or its newest stopped record. |
| `GET /v1/tasks/{id}/events` | `200` with the task's journal (see [Task events](#task-events)). |
| `GET /v1/activity` | `200` with the events of every task's journal, newest first (see [Activity](#activity)). |
| `GET /v1/cost` | `200` with what headless runs spent, by task, project, harness or seat (see [Cost](#cost)). |
| `GET /v1/tasks/{id}/seats/{seat}` | `200` with one seat's run, generations, hold and capabilities (see [Seat sessions](#seat-sessions)). |
| `POST /v1/tasks` | Start from `{"id":"fix.login","project":"app","brief":"Fix the redirect"}` (optional `layout` and `harness`); `201` with the live task and its `Location`, or `202` with the queued task when capacity is full. |
| `POST /v1/tasks/{id}/stop` | Stop with `{"uuid":"<current task UUID>"}`; `200` with the stopped task. No discard or child overrides. |

A task has `id`, `uuid`, `project`, `layout`, `host`, optional `parent`, `state` (`live`,
`stopped`, or `queued`), and `unreviewed`, the SHA of a hand-in no round reviews, which is not a PASS. Use the UUID to distinguish different runs that reuse the same human-readable ID.
A queued start is not a live task; inspect it with `munsu queue` until it starts.
Starts use normal project, layout, and harness checks and do not wait for an agent result.
Supply `harness` (for example, `"harness":"pi"`) if the layout or config leaves roles without a
harness and serve runs outside an agent. Stops preserve the CLI's worktree and child safeguards.

Requests with bodies use `Content-Type: application/json` and are limited to 64 KiB. Error
responses contain `error`: `400` for an invalid body or missing input, `401` for authentication,
`404` for an unknown task or route, `405` for an unsupported method, `409` for task refusals or a
stale UUID, `413` for an oversized body, `415` for a wrong content type, and `503` if a mutation
needs a ready watcher or readable config. On an internal failure after a state change, a `500`
may also include `task` (for example, a live task whose seat failed to start). Inspect the task
before retrying a mutation.

```sh
printf 'Authorization: Bearer %s\n' "$(cat ~/.munsu/secrets/api-token)" |
  curl -fsS -H @- http://127.0.0.1:7373/v1/tasks
```

### Seat sessions

`GET /v1/tasks/{id}/seats/{seat}` is `munsu inspect <id>/<seat> --json`: the live run's seat, else
the newest stopped record's, or with `?uuid=` that run's alone. It is read from `seat.yaml` and the
task's journal and runs no harness.

- `uuid` and `gen` name the run and the seat's generation, one more for each start of its harness.
  Give both to `munsu hold`, `release` or `restart` as `--uuid` and `--gen`, and the command is
  refused, changing nothing, once either has moved on.
- `sessions` is up to 100 generations, newest first, with `omitted` the count of older ones. Each
  has `gen`, `harness`, `launched`, `policy`, `outcome`, and `why`, `ended`, `usage` and `denied`
  where a record holds them. `outcome` is `completed` or `failed` (a headless run munsu counted),
  `replaced` (a later generation followed and how this one ended is not recorded), `exited`,
  `retired`, `stopped`, `uncertain` (its launch was cut short), `waiting` (its harness has not
  started) or `open` (it started and no end is recorded, which does not say that it lives).
- An absent field is unknown, not zero. `launch_unknown` marks a generation with no
  `seat.launched` event, from before munsu recorded them or cut off by a crash.
- `denied` is a count alone: munsu records neither the tool nor what it was asked. Arguments are
  left out too, as are conversation ids except the one a rewind left.
- `capabilities` is what munsu can do with the seat's harness, as `munsu harness capabilities <name>`
  prints it; `capabilities_unknown` takes its place when the adapter no longer loads.
- `forked`, for a seat `munsu fork` made, names the source `task`, `uuid`, `seat` and `gen`, the
  commit `tip` its branch started at, and `conversation`: `copied`, `pending` or `dropped`. A launch
  forked from another seat has `forked_from` in its `policy`.
- `rewinds`, for a seat `munsu rewind` moved, lists each, oldest first: `from`, the conversation it
  left, `point`, the entry the copy ends at, `at`, and `conversation`: `copied`, `pending` or
  `dropped`. The first launch on the copy has `rewound_from` and `rewound_to` in its `policy`.

A run or task that is not there is `404`; a seat the task does not have, or that was never spawned,
is `409`.

### Task events

`GET /v1/tasks/{id}/events` reads the task's append-only journal, `events.jsonl` (see
[state](state.md)): the live task's, or the newest stopped record's when the id is not live. Each
event is `{"seq", "time", "kind", "seat"?, "round"?, "exchange"?, "detail"?}`, a `seat.launched` event also has `gen`, `harness` and `policy` (`mode`, `access`, `isolated`, `resumed`, and `model` and `effort` when set), and a `headless.completed` event also has `gen`, `harness`, `usage` and, for an ACP run that wrote its result, failed or not, `denied`, how many requests munsu denied; `seq` starts at 1
and grows by one per event of that run, so it orders events and resumes a read. `kind` is one of
`task.started`, `handin.unreviewed`, `round.opened`, `round.closed`, `fail.dismissed`, `exchange.opened`, `exchange.settled`, `seat.launched`,
`headless.completed`, `checks.passed`, `checks.failed`, `delivery.retried`, `terminal.typing`, `terminal.typed` (see [Seat terminal](#seat-terminal)), `seat.interrupted` (the workbench's Stop turn: the key, then whether it was proven) and `task.stopped`; ignore kinds you do not know. A task started before the
journal existed has no events.

- Without `follow`, the response is one JSON page, `{"events": [...], "more", "uuid"}`: up to
  `limit` events (1 to 1000, default 1000) with a seq past `after` (default 0), oldest first.
  `more` says whether more follow; read the next page with `after` the last seq and `uuid` the
  run's, so a reused id does not switch runs mid-read.
- With `follow=1`, it is a `text/event-stream`: the same replay, then each new event as it is
  appended (read once a second), as `id: <seq>`, `event: <kind>` and `data: <event JSON>`, with a
  `: keep-alive` comment every 15 seconds while quiet. The stream ends after `task.stopped`
  once that run is in its record, or when the client disconnects. A browser `EventSource`
  reconnects with `Last-Event-ID`, which is read as `after` when `after` is not given.

`after` or `Last-Event-ID` that is not a whole number of 0 or more, `limit` outside 1 to 1000,
or `follow` other than `1`, gets `400`; an id with no live task or record gets `404`.

### Activity

`GET /v1/activity` reads the journals of many runs as one list. It covers every live task and the
newest 20 stopped runs, at most 64 runs in all; with `task`, that id's live run and its newest 20
stopped ones. Each event is a [task event](#task-events) with `task`, `uuid`, `project` and `live`
beside it. Within one run `seq` orders events; across runs they are by time, which is not cause.

| Parameter | Keeps |
| --- | --- |
| `project` | Events of that project, a name of at most 100 bytes. |
| `task` | Events of that task id. |
| `kind` | Events of those kinds: repeat it or separate them with commas. |
| `q` | Events whose task, kind, seat, exchange or detail holds that text, case aside, at most 200 bytes. |

- Without `follow`, the response is one JSON page, `{"events": [...], "before"?, "after", "gaps"?,
  "notes"?}`: up to `limit` events (1 to 200, default 50), newest first. Read the next older page
  with `before` set to the page's `before`, which is absent on the last. A page reads at most 500
  journal events of each run, so one can hold few events or none and still have a `before`.
- `after` is where a follow starts that neither repeats nor skips what the page saw.
- `gaps` says which events a cursor points at are gone, or which journal cannot be read. `notes`
  says what the read leaves out.
- With `follow=1`, it is a `text/event-stream` from `Last-Event-ID`, else `after`, else from now,
  read once a second: each event as `id: <cursor>`, `event: activity` and `data: <event JSON>`, with
  a `: keep-alive` comment every 15 seconds while quiet. `event: gap` says which events were lost,
  and `event: resync` that the cursor was not one of munsu's for these filters and the stream goes
  on from now; the data of both is `{"note", "cursor"}`. The stream ends when the client disconnects.

A cursor belongs to the filters it was given for. A bad filter, `limit` or `follow`, `after` without
`follow=1`, a `before` that is not a cursor of these filters, and a `before` or `after` over 8 KiB
get `400`.

### Cost

`GET /v1/cost` adds up what headless runs reported, over every live task and the newest 100 stopped
runs, or with `task` that id's. A pane seat reports nothing: its spend is unknown, never zero.

| Parameter | Value |
| --- | --- |
| `project`, `task`, `harness` | Only the spend of that project, task id or harness. |
| `window` | `all` (default), `24h`, `7d` or `30d`: only what the journals say ended in it, and runs not counted yet. |
| `by` | What `groups` are of: `task` (default), `project`, `harness` or `seat`. |

The response is `{"filter", "at", "from"?, "total", "unmetered"?, "unplaced"?, "groups", "runs",
"notes"?}`:

- A usage, as `total` is, has `input_tokens`, `output_tokens`, `cost_usd` and `runs`, the headless
  runs in it. `tokens_incomplete` and `cost_incomplete` count the runs that did not report all of
  theirs, and `uncollected` those not counted yet; with any of them the sums are a floor.
- `unmetered` counts the pane seats. `unplaced` counts runs that no journal event places in the
  window, which are left out of it.
- `groups` are `{"key", "uuid"?, "usage", "unmetered"?, "unplaced"?}`, by cost, the highest first.
- `runs` has each run with `task`, `uuid`, `project`, `live`, `stopped`, `usage`, what the filter
  selects of it, and `spent`, all of it, with `max_cost_usd`, `max_tokens` and `budget`, where
  `spent` stands against them, when its layout sets a cap. Its `unmetered` names the pane seats, and
  `unreadable` says why some of its spend is not in `usage`.
- `notes` says what the report leaves out.

A bad parameter gets `400`.

### Idempotent retries

Both `POST` routes take an optional `Idempotency-Key` header: 1 to 255 visible ASCII characters
(for example a UUID), one value; any other key gets `400`. Send a new key for each mutation you
mean, and the same key when you retry it after a lost response or a timeout. A request without
the header behaves as described above.

- The first request with a key runs. Once its start or stop has run, its status and JSON body are
  kept as the key's receipt: a success (`200`, `201` or `202`) or a `500`.
- A retry with the same key, method, path and body (compared as JSON, so key order and whitespace
  do not matter) gets the receipt again, with `Idempotent-Replayed: true` and the original
  `Location`, without starting or stopping anything.
- The same key with a different request gets `409`. So does a retry while the first request with
  that key is still running in the same serve.
- A request refused before or by the mutation (`4xx`, or `503`) changed nothing and keeps no
  receipt, so a retry with that key runs again.
- A key is claimed in the receipts file before its request runs. If serve ended or failed after
  the mutation but before keeping its answer, a retry gets the outcome the task proves by its
  uuid (live, queued or stopped), or `409` saying the outcome is indeterminate: read the task,
  and send a new key for a new request. The key never runs again. Once 512 such claims are
  unresolved, a new key gets `503` until their entries are removed.

Receipts are kept in `~/.munsu/api-receipts.yaml` (owner-only), so they survive a restart of serve.
A receipt expires 24 hours after it was written, and only the newest 512 are kept; an unresolved
claim never expires. A retry after
that runs the request again, so a client that retries later should read the task first.

## Seat terminal

The [browser workbench](workbench.md) that serve offers at `/` shows each running
seat of a live task in a terminal, linked from the task page as **Terminal**, at
`/tasks/{id}/seats/{seat}/terminal`. It draws the seat's pane live, including its colors and
scrollback, over the window's one event stream, and the lead can type into it from the keyboard or the key bar (Esc, Tab, Ctrl-C,
arrows, Enter). It works with tmux, herdr and rex panes. The keys reach the seat's program byte for
byte, as in `munsu attach`. On tmux, a client attached read-only blocks `send-keys`, so munsu
pastes the bytes instead; a paste cannot carry NUL (Ctrl-@ or Ctrl-Space). On herdr, NUL is sent
as the key `ctrl+@`.

- **Typing holds the seat.** The first key of a typing session puts the seat on hold, as
  `munsu hold` does, so the watcher does not ring its pane while the lead types. The session
  ends after 5 seconds without a key, when every page that typed into it leaves or loses its
  connection, when its device is unpaired, or when the task stops. Its end takes off the hold only if
  the session put it on: a hold placed before the session with `munsu hold` stays, and so
  does one placed during it, since `munsu hold` takes over the session's hold. The task page
  notes a seat the workbench holds. A page whose input arrives after its seat's last page left
  types nothing, so no hold is left that no page would end. On tmux, input goes in calls of up
  to 2 KiB, each checking that the pane is still alive.
- **Journaled without the text.** Each session adds `terminal.typing` to the task's journal at
  its first key and `terminal.typed` at its end. Their `detail` says how the session ended
  (`idle`, `left` or `expired`), how many bytes it typed in how many posts, how long it lasted,
  and what happened to the hold. The typed text is never recorded.
- **Read-only.** A headless seat has no pane. Its terminal shows the run's activity and the end
  of its stderr, as `munsu view` does, and takes no keys. Keys are refused, with the reason and
  the next step, once the seat's process has exited (`munsu restart`), when its state cannot be
  read, or when the task has stopped. Only the lead can open a terminal, never a seat.
- **Ended seats.** Once a seat's process has exited or its pane was closed, the terminal shows the
  last screen munsu kept of this generation, the kept pane's own or else the watcher's saved text,
  says it is not live and takes no keys; it says so when none was kept. A restart brings the live
  screen back. Like the live terminal, it is not redacted.
- **Screen safety.** munsu passes only color and style escapes, and on rex its moves over blank
  cells, from the pane to the browser, which draws the rows as text, so the pane's program cannot
  set the page's title, read its clipboard, query the terminal or add a link.
- **Reading.** All views of a seat share one read of its screen. A screen that is costly to read,
  as rex's is, is read less often while it does not change, so new output on a quiet rex seat can
  show up to 2 seconds late. Typing into the seat, or opening a view, reads it at once.
- **Pasting** more than one line asks first, since each new line is pressed as Enter.
- **Keyboard.** While the terminal is being typed into, Tab, Esc and Ctrl keys go to the seat;
  Ctrl + backquote leaves it, and Enter on the screen returns. Shift + PageUp and PageDown
  scroll. The screen is a labelled log for a screen reader.
- **Rex.** The bytes go to `rex send` on its stdin, never its arguments. Rex replaces bytes that
  are not UTF-8, so a batch that holds any types nothing. Rex says nothing when it drops input
  to a block whose process has just exited. The cursor is shown where rex reports it, and not
  while the program hides it.

The input
and leave posts refuse cross-origin requests, as the other workbench forms do.

## Webhooks

Create a separate signing secret and pass one `--webhook URL` per receiver:

```sh
(umask 077; set -C; openssl rand -hex 32 > ~/.munsu/secrets/webhook-secret)
munsu serve --webhook https://receiver.example/munsu
```

Use HTTPS for remote receivers; plain HTTP is supported only for a literal loopback address.
Do not put credentials in receiver URLs. Deliveries use direct connections with no redirects.
Each POST contains a v1 JSON event:

```json
{
  "version": 1,
  "id": "9acf2892-fb51-4d69-a478-9f30a77ecd91:task.started",
  "type": "task.started",
  "time": "2026-11-22T02:45:00Z",
  "subject": "task/9acf2892-fb51-4d69-a478-9f30a77ecd91",
  "data": {
    "id": "fix.login",
    "uuid": "9acf2892-fb51-4d69-a478-9f30a77ecd91",
    "project": "app",
    "layout": "solo",
    "host": "tmux",
    "state": "live"
  }
}
```

- `task.started` observes a new task record, not that all its seats are ready. Resuming the same
  run does not emit it again.
- `task.stopped` observes the move to the stopped archive, even if a later stop hook fails.
- `task.queued` observes a new queue entry (`data.state: "queued"`), whether it is waiting for
  prerequisites or capacity. A queued task that launches emits the usual `task.started` with the same UUID.
- `task.queue_failed` observes a queued launch failure that leaves the entry in the queue
  (`data.state: "failed"`). Inspect it with `munsu queue`; the webhook does not send error text.
  Cancellation is not emitted: a missing queue entry alone does not prove it was cancelled.
- `time` records when serve observed the event in UTC. Events are independent of how the task
  changed (HTTP, CLI, or watcher). Briefs, mail, and repository contents are not sent.

Verify `X-Munsu-Signature` (`sha256=<lowercase hex>`) using HMAC-SHA256 with the raw signing secret
and the exact bytes of `X-Munsu-Timestamp + "." + body`. The timestamp is Unix seconds and is set
for each attempt. Reject stale timestamps, compare signatures in constant time, and deduplicate by
`id`. The signed JSON body and event ID stay the same across retries. Receivers should ignore
unknown event types and fields.

Any 2xx acknowledges delivery. Network errors, 429 and 5xx get up to two retries after 1 and 2
seconds; each attempt has a 5-second timeout.

### Delivery guarantees

Delivery is best effort, with no durable state: a receiver can get an event more than once (a retry
after a lost response) or never.

- **In memory only.** Each receiver has its own ordered queue of 64 events in serve's memory. An
  event that finds it full is dropped; one that fails its last attempt is not retried again.
  serve logs both with the event `id`.
- **Lost on restart.** Stopping or restarting serve drops every queued and in-flight delivery
  (rotate secrets with `SIGHUP` instead). Nothing is persisted under `~/.munsu`.
- **No replay.** On start serve takes the task, archive and queue records already on disk as
  seen and emits nothing for them, so changes while it was down produce no events.
- **Polled, not pushed.** serve reads the records once per second. A task that starts and stops
  between two polls still yields `task.started` then `task.stopped`, but a queue entry added and
  removed between polls (cancelled, or launched at once) yields no `task.queued`, and a failure
  cleared between polls yields no `task.queue_failed`.

A webhook is a hint to look, not a record of state. A receiver reconciles from the API whenever it
starts, after it was unreachable, after serve restarts, and from time to time:

- `GET /v1/tasks` lists every live task; a UUID the receiver holds as live that is not listed has
  stopped (or its record is unreadable: `skipped` counts those).
- `GET /v1/tasks/{id}` gives the live task or its newest stopped record. Compare its `uuid` with
  the one held: a different UUID is a later run of the same ID.
- Queue entries have no route; read them on the host with `munsu queue --json`.
