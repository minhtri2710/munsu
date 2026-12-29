# Browser workbench

`munsu serve` also serves a browser workbench at `/`. It opens on a [chat with your lead
agent](#lead-chat), and beside it shows the tasks, seats, review rounds, seat terminals,
mail and hand-ins that the CLI shows, in one [workspace](#the-workspace) that works on a desktop and
on a phone. The workspace is drawn in the browser (Preact with htm); the pages in its tabs are
rendered on the server (templ), and htmx sends their forms and refreshes. The scripts are embedded in
the binary, so it loads nothing from the network. Every
action calls the same `task` functions as the matching command, so it has the same checks,
refusals and caps; a refusal shows its why and its next step.

Start it as the [HTTP API](api.md) is started, and open the address it prints in any browser on the
same machine. There is no sign-in:

```sh
munsu serve
# Open the workbench: http://127.0.0.1:7373/
```

`munsu service install web` starts it at login instead (see [Deployment](deployment.md#web-service)).

The workbench opens no seat pane without a ready watcher; run it as `munsu service install` or
`munsu watch` does (see [Deployment](deployment.md#watcher)). To use it from a phone, see
[Phones on the LAN](deployment.md#phones-on-the-lan).

## Installing the workbench

Use a fixed port (the default is 7373) and a browser that supports installing web apps. Open
the loopback address or a trusted HTTPS origin. An untrusted certificate can prevent the
service worker from installing even when the page opens. Over HTTPS a browser tab does not
start an offline cache: only opening the installed app in standalone mode starts one. Support
for installation varies by browser. A different port is another origin;
installing from a temporary port leaves the app pointing at it the next time you start serve.

Only versioned static files are available offline. Pages, task data, API replies and
pairing links are never saved by the worker. An open journal or activity view resumes from its
cursor after a network interruption. No offline action is queued for delivery.

## Who gets in

munsu trusts the machine it runs on. serve admits a request to the workbench when all of these hold:

- it comes from a loopback address, as serve's own socket sees it;
- its `Host` is `localhost`, an address in `127.0.0.0/8` or `[::1]`, with the port serve listens on.
  No other name is admitted, not even one that resolves to loopback;
- it carries no `Forwarded`, `X-Forwarded-For`, `X-Forwarded-Host`, `X-Real-IP` or `Via` header;
- no other site sent it: see [Security model](#security-model).

Anything else gets `403`. With `--lan`, a paired device is admitted by its own cookie from any address
(see [below](#devices)), and a browser on the LAN that is not paired gets a page that says to scan a
pairing code. The API under `/v1/` always asks for its bearer token, and that token opens nothing in
the workbench.

**What this trust means:**

- Anyone and anything on this machine that reaches the port controls munsu: every OS user, every
  program, and a sandboxed process or container that shares the loopback network. Control means
  starting coding agents, typing in their terminals and approving work.
- An agent that munsu runs can reach the workbench without a credential. It can approve its own
  hand-in, decide a workflow step that waits for you, and type in another seat's terminal. munsu
  does not prevent this. Run an agent you do not trust in a VM or a container with a network of its
  own.
- An SSH tunnel to the port lends this trust to whoever is at its far end. So does a proxy on this
  machine that rewrites `Host` and adds none of the headers above, as plain nginx does by default. Do
  not put such a proxy in front of serve; use `--lan` for other devices.

## Views

| Path | View |
| --- | --- |
| `/` | The [chat](#lead-chat) used last, or a new one |
| `/chats/new`, `/chats/{id}` | A new chat, with the earlier ones; one chat |
| `/tasks` | The overview (**Other**); on a phone, the list of chats and tasks |
| `/tasks/{id}` | One task |
| `/tasks/{id}/seats/{seat}/chat` | A seat's [conversation](#conversations) and [composer](#composer) |
| `/tasks/{id}/seats/{seat}` | A seat's generations, hold, restart and capabilities |
| `/tasks/{id}/seats/{seat}/terminal` | A seat's terminal |
| `/inbox`, `/tasks/{id}/inbox`, `/tasks/{id}/seats/{seat}/inbox` | Mail |
| `/tasks/{id}/handin/{sha}` | A task with its [Changes panel](#changes-panel) at that hand-in; `?file=` opens a file's diff |
| `/workflows`, `/workflows/new/{name}`, `/workflows/{id}` | Formulas and plans, a new run, and one run: the steps that fail it, its branch, what is merged, held or dropped, and each step's time and writer; once every step settled, its result with what to know of it, **Approve result**, and then the command that merges it |
| `/workflows/changes/{id}` | The files a run changes, and the diff of one |
| `/workflows/create`, `/workflows/edit/{name}` | The workflow editor |
| `/reviews`, `/agents` | Runs with a hand-in; the seats of live runs |
| `/activity`, `/cost`, `/search` | Events of every run; spend and budgets; text search |
| `/schedules` | Scheduled tasks |
| `/devices` | Paired devices |
| `/settings` | Conversations and chats on paired devices, the keyboard shortcuts, and on a paired device **Sign out** |

Each address opens the workspace with that page as a tab, so links and bookmarks work; `?uuid=` pins
one run of a task id.

### The workspace

The side starts with your chats, then **Waiting on you**: the tasks and results that wait and that no open
chat already counts. Below them are the tasks. **Other**, at its foot, has the rest: the inbox, workflows,
schedules, activity, cost, the overview, reviews, agents, search, devices and settings.

**The tree** lists projects, their tasks and each task's agents, with a child task under
the agent that started it, and each project's newest stopped runs folded at its end. Filter it by text,
or show **All**, **Needs you**, **In progress** or **Done**, each with its count. A row's menu holds,
releases, restarts, reviews, stops and pins; pins stay in that browser. A home with no project says
how to add one. A task with mail to you shows the newest message's sender and first line. **Waiting on
you** names the tasks with a waiting seat first.

**An agent's state** is what munsu's records prove. Running and idle need a harness that reports both
the start and the end of a turn; codex reports only the end, so its live seats read **unknown**, as does
a seat whose pane host cannot be read. **Waiting** is a dialog or limit munsu recognized, which needs a
running watcher, so no such mark does not prove that nobody waits.

**Tabs and panes.** A choice opens as a tab, or goes to the tab that already shows it. A window at least
900 px wide splits right or down into up to four panes; drag a tab to another pane or use the pane's
menu, and drag the line between panes or use the arrow keys on it. Moving a tab keeps what is typed in
it. The layout stays in that browser, without search text. The browser's back and forward go through the tabs you visited.
**Changes** opens the [Changes panel](#changes-panel), which is hidden at first. A banner names a task
that waits on you and is not on screen.

**Keys.** `Ctrl K` or `⌘ K` goes to a task, agent, page or action, `/` filters the tree and `?` lists the
rest. In a seat's terminal the keys are the seat's. The theme follows the system's light or dark setting.

**On a phone** the chats and tasks are one list, with a bar for the chat, the tasks, a new chat and
**Other**, which has **New task** too, and a tab fills the screen.

**New task** is `munsu start <id> --project P -m BRIEF [--layout L] [--harness H]`: the project is
chosen from `config.yaml`'s projects. Like the CLI, it refuses with `409` while the home's watcher is
not ready, which the dialog says at its top; with no project it shows only the `munsu init` step. A task the queue holds shows in the tree as queued,
with what it waits for; it waits on you only when it never starts by itself. The overview's **Needs you**
lists the tasks that wait, and each run whose result awaits your approval.

**Live updates.** A window holds one event stream, which carries the tree, read again every 2 seconds
and sent when it changed, and the conversations, terminals and journals on screen. serve allows 12 live
views a window, 8 windows for this machine, 8 for each paired device and 64 in all, and a view over that says so in its place.
A page refreshes only while its tab is on screen. When serve restarts, the window keeps its page and
unsent drafts and its live views come back; a terminal that takes keys waits for **Reopen terminal**.
When its device is unpaired, or a serve of another home or a build with other assets answers, the
window drops what it shows and its unsent drafts, then loads again.

### Workflows

**Run** opens a formula's steps and variables. Choose a project and, for roles without a
harness, a verified harness. The form queues one run, even if submitted twice. Open a fresh
form to run it again or if the definition changed. A formula that does not load shows its
error instead.

#### Editing

**New workflow** and **Edit** open the editor on a formula in `~/.munsu/formulas`. The diagram
has a box for each step, an arrow from each step another waits on, a dashed arrow from a gate's
target and a label on each branch. Choose a box to edit that step: its id, kind, gate target,
brief, layout, agent profile when `config.yaml` has any, needs, join, condition, trigger, retry and repair. Steps and variables can be
added and removed. Renaming a step renames it where others name it; removing one asks first and
says what changes in the steps that name it.

Drag from the dot under a box to another box to have the second wait on the first, or, when it does
already, to disconnect them. **Needs** in the step's form does the same without a drag. A link that
would close a cycle is refused at once, naming the loop. **Undo** (`Ctrl Z` or `⌘ Z` outside a field)
goes back a change, up to 100 while the page is open, and `Delete` on a box asks to remove its step.

The draft lives only in the page. **Preview YAML** shows the file a save would write, and
**Save** writes that and nothing else, after the checks a run makes. A save is refused, with the
draft kept on screen, when the file changed or went since you opened it or a new name is taken.
Active runs keep the steps they started with. A file that fails those checks opens for repair;
one that does not parse as a formula, an unknown key included, is left to a text editor.

A paired device can save a formula, as it can add a schedule: a run of it starts agents with the
briefs it holds.

Limits:

- A save from the browser rewrites the whole file. Comments are lost, and anchors and aliases
  are written out in full; the editor warns and saves only once you confirm.
- Saves through munsu take turns, but a text editor does not take part: a write it makes in the
  moment between munsu's last check and its replacing the file is overwritten.
- Box positions are not stored; munsu lays the diagram out.
- A workflow cannot be deleted or renamed from the browser, and layouts are not edited there.
- Over 3000 links between steps, the diagram is left out; the editor then lists a button for
  each step, and the run page keeps its list.

**Open run** shows the same diagram, taken from the steps the run started with and coloured and
labelled by each step's state, then the steps, their tasks and any approval awaiting a decision. A
step that started shows its agent and the time from its start to its stop, or to now. While its task
is live, the step links to each agent's **Conversation** and **Terminal** and, once it handed in, to its **Changes**; a
headless agent has no terminal. A step whose task waits on you reads **needs you**, and the top of the
page says why and links there. A failed round or a refused hand-in that munsu repairs itself is
no such wait: the pages say what munsu does, and it is one once the repair is on hold or ended. Unacked
mail about it still is.
The page of a new run shows each step's brief, a long one folded, and a plan's goal. **Retry**
queues another attempt of a failed task step only if the attempt shown can still be replaced.
Runs and retries wait in the queue if the watcher is not ready; the page warns you.

### Schedules

**A schedule starts agents and spends at each fire until paused or removed. A paired device
can add one.** Choose a project, [cron time](configuration.md#schedules) and brief. Layout
is optional, and so is harness when every role of the layout names its own. **Start paused** lets
you check the next fire in the host's local zone before enabling it. Resuming can fire an overdue
interval.

**Run now** requires a ready watcher, ignores pause and skips a live previous task. A stale
page cannot run or remove a changed schedule. Review the refreshed list before trying again.
Confirming **Remove** deletes the definition and state, not tasks already started. A broken
schedule can still be removed if its files can be read and its name is valid.

### Search

`/search` (**Search** in the go-to palette, or under **Other**) finds a line of text in the
briefs, mail, hand-ins, reviews, check results and journals of live and stopped tasks, filtered by
project, task and kind. It reads what [`munsu search`](flows.md#search-task-text) reads, with the
same matching, redaction and limits, except that it never searches conversations with agents: a
request for them, or with any other parameter, is refused with 400. Search those in a terminal with
`munsu search --conversations`.

A hit shows its run, kind, seat, time where known and an excerpt, and links to the task page of
that run. **Older results** goes on where a page ended; a page with no hit and that link has not
searched everything. The page does not refresh itself. serve runs at most two searches at once and
answers a third with 503, ends a read when the browser goes away, and logs no query or excerpt. The
query is in the page's address, so it stays in the browser's history.

Three runs on one 8-core Apple M2, without `-race`, with a warm file cache and other work running
(load average 5 to 8), searched 100 live and 10,000 stopped synthetic tasks, each with a brief, a
message, a hand-in, a verdict and a 50-event journal. A page that filled at once took 4 to 5.3 ms
at p95 and a page with no hit about 0.5 to 0.8 s. The whole paged walk for a word that hits nowhere
took 21 pages and about 10 s; with conversations and a 2 MiB transcript in each live task, of which
the newest 1 MiB is read, 24 pages and 11 to 12 s, no page over 730 ms. These are measurements, not
a promise.

### One task

The task page shows the task's state, project, layout and lead, any notes (an unreadable seat, a
watcher that is not running, a config that does not load), and:

- **Brief**: what the task was asked to do, folded; its first 16 KiB, with likely credentials
  redacted as in search.
- **Seats**: state, role, harness, provider, tree and branch, with links to the
  [seat's page](#one-seat) (**Inspect**), its **Inbox** and its **Terminal**. A seat the workbench holds while the lead types is noted (see
  [Seat terminal](#seat-terminal)).
- **Rounds**: each round's sha (a link to its [hand-in](#changes-panel)), outcome and each reader's
  verdict and reasons. A FAIL that is on the latest round of a live task, not yet dismissed, has a
  **Dismiss** form (`munsu dismiss <id>/<reader> --sha SHA [--finding F] -m REASON`).
- **Open a review round**: `munsu review <id>`; at the task's `max_rounds`, **Allow one more round**: `munsu review <id> --one-more <sha>`.
- **Preview stop**: `munsu stop <id> --dry-run`, or with **drop unmerged work** checked
  `munsu stop <id> --discard --dry-run`. It lists what the stop would stop and delete and offers a
  confirm form that stops that run, by its uuid. If the id names another run by then, the stop is
  refused and asks for a new preview.
- **Journal**: the live event journal (`events.jsonl`), followed over the window's
  event stream with the events of `GET /v1/tasks/{id}/events` (see
  [Task events](api.md#task-events)). The page's state section reloads when an event arrives. A stopped task's page shows its record read-only.
- The task's lead inbox and a send form (see [Mail](#mail)). A stopped run that holds unacked lead mail
  keeps the inbox, without the form.

Action results show in the page, not as a new one, with the status the CLI's outcome maps to:
`400` for a form that is incomplete or does not parse, `404` for an unknown task, `409` for a
refusal (with its why and step), `413` for a form over its cap and `500` for an internal fault whose
detail is only in serve's log.

### Lead chat

A chat is a conversation with your own lead agent: the one you would start in a terminal, with your
settings, extensions and login, in the directory of the project you choose. `munsu serve` runs it with
no terminal, and it calls the `munsu` CLI to start and follow tasks and plans. What it starts is in the
same records as what an agent in a terminal starts, so both see all of it; the two conversations stay
apart. Only a harness whose adapter has a [`live`](configuration.md) section can hold a chat, which is pi for now.

A new chat offers at most three first messages for what is **unfinished** in the project you choose, the
most pressing first: a plan or a result that waits for your approval, a run that failed in the last
seven days, a task that needs someone, uncommitted changes in the project's checkout, and local branches
with commits its base does not have. What another open chat started is left out. Each names only munsu's
own ids or a count, so that a file or branch name cannot speak to your agent. A click puts it in the box
under what you wrote, to change or to send; munsu sends nothing itself, and looks at the checkout
without writing to it.

The agent starts with the model that [`defaults.chat_model`](configuration.md#model-of-the-lead-chat)
names, or with the one pi picks when it is unset. The page has no choice of model.

The line on top says what the agent does now, and opens to the project, the directory, the model and the
running tools. While it works, **Queue** sends a message for after the turn, **Steer** one for its next
step, and **Stop** ends the turn and puts the messages that waited back in the box. A question of the
agent shows in the chat and is answered there; one that nobody answers is dismissed after 24 hours,
or sooner when the agent says so. A crash, a limit or a missing login shows with its next step.

- munsu wakes the agent when a task it leads sends it mail, once for each new message and never in
  the middle of a turn. A plain `munsu inbox` gives that agent the mail of its own tasks only.
- An agent that did nothing for 30 minutes is ended; your next message starts it again in the same
  conversation.
- An agent in a turn works on when serve is stopped, crashes or is updated. The next serve takes it back,
  and the open page shows what was written meanwhile. With no serve it ends 10 minutes after its turn, or
  after 24 hours in one. An agent that does nothing ends with serve.
- **Close and go on in a terminal** ends the agent and gives the command that takes the conversation
  on there, with the same model. **Open it here again** is refused while a terminal may still hold it.
- pi leaves out a project's own settings and extensions until you trust the project in a terminal; the chat says when it does.
- The conversation is read and redacted as a seat's is, below. A reply that is being written shows
  up to its last whole word.
- What the agent did in a turn that is over folds into one line above its answer, with how long it took
  and how many steps, messages and failures it holds; a tap opens it. Your messages, cards, errors and a
  turn that runs, failed or was stopped never fold. A seat's conversation, where you look for what an
  agent did, folds no turn.
- One serve of a home runs the chats. A second one waits until the first ends.

What the agent proposes and starts shows in the chat as cards, each where it arose. They come from
munsu's own records, never from what the agent says:

- **A plan** that it wrote with `munsu plan`: the goal and the steps in waves. A number is what can start once
  the numbers before it are done, so steps under one number can run at the same time; how many then do is up to
  the machine's limits. A step opens to its layout, profile and brief. A plan you answered folds to its goal. **Approve** sends
  your yes to the agent as a message that names exactly that plan and digest; **Decline…** sends your
  no, with a reason if you give one. Each version of a plan has a card of its own. An answer to one that
  changed since is refused, and the new version shows; the same answer twice is sent once.
- **A result** of a run that awaits your approval: the branch, the commit, what munsu's own records say
  was checked on that very commit and reviewed on its steps, each step's under **By step**, with what
  failed or was not done as a warning, the files that changed, what to know before a merge, and
  **Approve result**, which is `munsu formula accept`. Once approved, and only then, **Merge into**
  your base branch makes the merge commit that the command under **Merge it in a terminal instead** would,
  in the project's checkout on this machine, with your git hooks. It pushes nothing and deletes no branch.
  It is refused, with nothing changed there, when that checkout is on another branch, has uncommitted or
  untracked files, has a git operation in progress or a live task that writes in it, when either branch
  moved since you were shown the card, and when the merge conflicts or a hook refuses it. A hook that
  checks the merge runs in a fresh tree, so one that needs what git does not keep, such as
  `node_modules`, can refuse it: use the command then. The agent gets a mail that says what you approved
  or merged, wherever you did.
- **Work**, a board beside the conversation, or above it where the window is narrow, has the plans that
  wait, the unfinished runs and the live tasks of the chat. Each is read from top to bottom: what is
  finished, **Now**, and what is **to come**, with a line from each step to those that wait on it. Steps
  that finished one after another fold to one row, and a failure stays in sight with its reason. Under a
  step are its agents, which open their own conversation, and what each last reported with
  `munsu status`. A step whose agent ended with nothing handed in **needs you**. What waits on you
  stands on top: a plan or a result leads to its card. A question of the agent is answered on a board
  beside the conversation as in the chat, and the first answer counts; a board above the conversation
  leads to the question in the chat. The board folds, and is not there while there is nothing to show.
  Each run and waiting plan has one line, folded or not: a failed step or one that needs you by name, then how
  many steps are done and how many run.

**Canvas**, at the top of a chat, stands where Work does and draws one thing whole: which steps there are
and what waits on what. Work says how far things are and what waits on you; the canvas is where you see
all of it and change it. Press **Canvas** again for Work.

- The name on top chooses what it shows: a [workflow](#workflows), a plan, an unfinished run or a diagram of this chat,
  or a new workflow. Until you choose, it follows what the agent proposed, started or drew last. Your
  choice stays for that chat in this browser, also when the agent starts something else.
- A workflow is edited there as in [the editor](#editing), and nothing is written before you save.
  **Run** opens its form with the chat's project filled in. A run keeps the steps it started with, so a
  later edit is for the next one.
- A plan is only read there. To change it, ask the agent: its new version is another plan and needs your
  approval again. You approve it on its card, as before.
- A run shows the state of each step. Pressing a step leads to its agent, or to why it failed.
- A diagram is a picture the agent draws with `munsu diagram`, such as how a login works. Ask for one, and
  say in the chat what to change: the new one takes its place, with **new** on each box that is new or says
  something else. A line in the chat leads to it. Nothing runs or is approved by it. It is kept with the chat, in
  `chats/<id>/diagrams` under munsu's home.
- An edit you did not save stays while you fold the canvas or open another chat, and munsu asks before it is lost.
- The speech bubble puts the id of what is shown in the message box, under what you wrote, to go on with; it sends nothing.
- The arrows make the canvas larger. On a phone it then takes the place of the conversation.

Your agent changes a workflow by editing its file, as no command writes one. The canvas shows the new
version within some seconds. With an edit of yours not saved it says that the file changed and keeps the
edit, whose save is refused; choose the workflow again to read the file as it is.

A chat with something that waits on you says **needs you** in the list, and counts in the window's
title. The mail of its tasks does not: the agent is woken for that. **Show it**, on the line at the top
of the chat, goes to the first card that waits.

A plan's approval is a message, not a lock: the agent has your rights and could run a plan without it.
Nor does a click on a card prove that a person made it, since any program on this machine can send one;
see [Who gets in](#who-gets-in).

**A chat is as strong as your shell.** The agent has all your rights on this machine and asks only what
your own settings make it ask. A paired device therefore sees no chat until you allow paired devices
in the settings, as for conversations. From then on it can do all that you can in a chat: read them,
start one, send, steer and stop, answer the agent's questions, close and open again.

### Conversations

A claude or pi seat shows its conversation, whichever pane host runs it: what you and the agent
said, its thinking, its tool calls with the start of each result, and where the harness compacted or
a turn was interrupted, together with the seat's mail, hand-ins and verdicts. munsu reads it from
the harness's own session file, which it opens by the session id it gave the seat, so it needs no
transcript of the pane. A seat of another harness, or one with no file yet, says why and offers its
terminal. A headless seat shows its latest run only. A page holds 100 entries, with a link to the
ones before; of a file over 64 MiB only the newest end is read. A harness can change what it writes:
an entry munsu cannot read is counted in a note on the page. What of it does read may still show,
and a turn it could decide reads as unknown.

Headings, bold, *emphasis*, lists, tables, code and `http` or `https` links that a text marks up are shown as
such, a written link with the host it really goes to. Nothing in a text is read as HTML.

Every text is stripped of control sequences and redacted as search results are, tool input,
output and errors included. **Redaction can miss things**: it matches key labels, known key
prefixes, long opaque strings, passwords in URLs, `.netrc` entries and `curl -u`, cookie and
`Authorization` header values and private key blocks, not every secret.
Redaction is a help, not a guarantee, which is why conversations stay on this machine by default.
It is known to miss:

- the later lines of a quoted value or a folded header that holds a real newline;
- a value that starts with `-` after a flag, or what follows an unquoted `;`;
- part of a value where shell quoting is broken, or where an escaped quote follows an unquoted part;
- the part after a `,` or `}` in a value that holds one, and the whole of a value that starts with
  digits and such a mark;
- `curl -b` and `--cookie`, `sshpass -p`, `mysql -p`, `docker login -p`, `--auth user:pass`;
- a `.netrc` entry with no login or with the password written before it, a quoted password in a
  URL, a YAML block, and a password told in a sentence.

It also hides more than it must in one case: after `name=secret`, the rest of a comma-separated
list is hidden too.

Who reads a conversation:

| Principal | From a loopback address | From elsewhere |
| --- | --- | --- |
| This machine, not paired | yes | not admitted |
| Paired device | only while paired devices are allowed | only while paired devices are allowed |

A paired device is one even when it connects from this machine. The address is the one munsu
serve sees, so what comes through a tunnel to this machine is this machine. **Allow paired devices** is off
by default, is changed only from this machine, not by a paired device, and is kept in
`~/.munsu/conversations.yaml`; a file munsu cannot read means off. An open conversation ends when
the setting goes off, or the device is revoked. Where it is refused, a seat's
rewind still lists its turns by time and newer commits, without their prompts. The setting covers
conversations and [chats](#lead-chat) only: a paired device still sees seat terminals and munsu mail, which can show the
same words. The browser's search never searches conversations.

### One seat

`/tasks/{id}/seats/{seat}` is `munsu inspect <id>/<seat>` for the live run, else the newest stopped
record, or with `?uuid=` that run's alone. It shows the seat's generations with their launch policy,
outcome, spend and count of denied requests, and what munsu can do with its harness, with the reason
for each thing it cannot, such as interrupt. A forked seat names the seat it came from, and a rewound
one each rewind: the turn, when, and the conversation it left. What no record holds reads
**unknown**. It shows no other conversation id, and no argument or tool payload; see
[Seat sessions](api.md#seat-sessions).

On a live task it also offers:

- **Put on hold** and **Take off hold**: `munsu hold [--off] <id>/<seat>`. While you type in the seat's
  terminal its hold stays on, and taking it off here is refused with `409`. A key that failed to
  reach the pane can still count as typing until you close that terminal page.
- **Release held messages**, while the mail cap holds some: `munsu release <id>/<seat>`.
- **Restart**, once you check that it ends the current generation: `munsu restart <id>/<seat>`, with
  **start a new conversation** for `--fresh`. It needs a ready watcher.
- **Rewind**, on a harness that can: **Rewind: list turns** reads the finished turns then, not on
  each refresh. Pick one, check that it ends the current generation, and it is `munsu rewind
  <id>/<seat> --to <point>`. It says how many newer commits and uncommitted files stay. Where the
  harness or mode cannot rewind, the page says why. It needs a ready watcher; see
  [Rewind](../README.md#rewind) for its limits.
- **Fork**, on a harness that can, once you check that it starts another agent: `munsu fork
  <id>/<seat> <new>`, with an optional brief in place of the task's. It shows the new task's link
  and how many uncommitted files were not carried. Where the harness or mode cannot fork, the page
  says why. It needs a ready watcher; see [Fork](../README.md#fork) for its limits.

Each posts the run and generation the page shows, as `--uuid` and `--gen`. If the seat has moved on
since, it is refused with `409` and nothing changes; a form without both is `400`.

### Seat terminal

A running pane seat of a live task opens as a terminal in the workspace, for tmux, herdr and rex
hosts, and several can run side by side. The window's one event stream carries the
pane's screen (colors and scrollback, nothing else a pane could send) and posts what you type. Keys
reach the seat byte for byte, and a key bar of **Esc**, **Tab**, **Ctrl-C**, the arrows and **Enter**
covers what a phone keyboard lacks. [Seat terminal](api.md#seat-terminal) has the details of how
input is delivered.

- **Interrupted typing.** A refused batch discards queued keys and pauses input until you
  choose **Resume typing**. A lost connection discards them and closes the writable view;
  **Reopen terminal** starts a fresh one. Check the screen before typing again: an in-flight
  batch might already have reached the seat. A restart ends the old pane view; keys never
  carry into the new generation. Read-only views can reconnect automatically.
- **Auto-hold.** The first key puts the seat on hold, as `munsu hold` does, so the watcher rings no
  doorbell into your typing. The hold comes off about 5 seconds after the last key, when the page
  is left or loses its connection, when the session ends, or when the task stops. It takes off
  only a hold the typing put on; a hold you placed with `munsu hold` stays.
  If you remove the hold with `munsu hold --off`, the watcher can ring until the next key
  puts the hold back.
- **Journal.** Each typing session appends `terminal.typing` at its first key and `terminal.typed`
  at its end, with how it ended, the bytes and posts typed, its length and what happened to the
  hold. The text typed is never recorded.
- **Read-only.** A headless seat has no pane: its terminal shows the run's activity and the end of
  its stderr, as `munsu view` does. A host that cannot type, a seat whose process exited, and a
  stopped task also take no keys; the page says why and what to run instead.
- Only the lead opens a terminal; a seat never does.

### Mail

`/inbox` lists the lead's mail across live tasks, and `/tasks/{id}/inbox` that of one task, as
`munsu inbox --peek`: viewing acks nothing, and the section refreshes every 5 seconds and on journal
events. **Ack** acks one message, here or beside **Reply** in the agent's conversation, and **Ack all
shown** the ones listed (`munsu inbox --ack`). With `?uuid=` the task's inbox is that run's, live or
stopped (`munsu inbox <id> --uuid U`). The task tree and the overview link each stopped run that holds
unacked mail to its page. The
seat inbox (`/tasks/{id}/seats/{seat}/inbox`) is read-only: the workbench never acks a seat's mail.
The send form is `munsu send <to> TEXT [--steer]` with the same routing and 256 KiB cap;
**Check route** is its `--dry-run`. The result notes a dead seat, a hold, and a watcher that is not
ready, as the CLI does.

### Composer

The message box under a seat's conversation sends what `munsu send <id>/<seat>` sends, **Queue**
to ring the seat when its turn ends or **Steer** to ring it now. A paired device sends as
this machine does. It says when the seat is dead or on hold, or no watcher is ready. The box
never sends again by itself: when the reply to a send is lost, look at the conversation before
sending again, as the message may have gone.

- **Stop turn** presses the harness's own interrupt key (Esc for claude and pi) in the pane of the
  run, generation and turn you see. It is refused for a headless seat, a harness whose adapter
  names no `interrupt` key, a host that cannot type, a dead or unknown seat, and once that turn has
  ended or another runs. It says **Stopped** only when the harness's session file records the
  interrupt; else it says the key was sent and not proven. It sends one key a turn, also after a
  restart of serve: a second Esc into an idle agent can open a menu that takes the next doorbell,
  so press any further key in the terminal. claude runs no hook on an interrupt, so once the stop
  is proven munsu reads the busy state its hook left as idle, until the hook writes again. It does
  not when the hook wrote in the last 2 seconds before the key, since a next write could then carry
  the same time on a coarse file clock. A message queued while a turn ran is rung at the watcher's
  next look, up to about 30 seconds after the turn ends or is stopped; one sent after that look is
  rung at the next pass. An Esc you type in the terminal or in `munsu attach` leaves the seat
  reading busy; the composer says so, and **Steer** still reaches it. A turn can still end between
  munsu's last check and the key. The task journal records `seat.interrupted`, with the generation
  and turn.
- **Attachments** (button, paste or drop) are at most 10 MiB each, 10 a message, and 50 files and
  100 MiB a task. They are kept in the task's `attachments/` directory under names munsu makes,
  readable by your user alone, and the message gives the seat each file's path. An upload no
  message took is removed after an hour, at the next upload; sent files stay until
  `munsu gc` removes the stopped task's record. A send refuses a file that changed since it was
  uploaded. A seat runs as your user, so it can still change a file after it was sent. A restart
  of serve forgets unsent uploads. No route serves a file back.
- **@** names a file git tracks in the seat's own tree, or another seat of the task.
- An unsent draft is kept in that browser window alone, for the seat and for this machine or
  the device that typed it, and is removed at a device's sign-out. A restart of serve
  keeps it, unless the new build has other assets.

### Changes panel

The workspace's Changes panel shows one hand-in of one run of a task, and everything in it is of
that one sha: the files with how each changed and their added and deleted line counts, the
required checks, the review rounds and verdicts, and the evidence report. It opens on the latest
hand-in and stays on the sha it shows. When a newer one comes in it says so and offers it, and
earlier rounds' hand-ins can be picked from the list. The checks chip is the review gate's state, green only when the gate has passed; the result and
time of the last record follow it. A checks record written for another run or sha
is shown with a note that the review gate does not count it, and each check shows the last 40 lines
of its output. A sha that is not one of the run's hand-ins is refused with the real ones named.
Under 1100 px wide the panel is a sheet.

- A file opens as a diff with line numbers, read when opened; `j` and `k` step through the files.
  A rename names its old path and a binary file shows no text.
- A diff is cut at 512 KiB, 5000 lines, or 2000 bytes a line, and a file list at 2000 files; each
  cut says so and names the git command that shows everything. A name that is not UTF-8 is listed
  and does not open.
- Only committed work is a hand-in. A live task's writer trees with uncommitted or untracked files
  are counted apart. The count is read only from a tree proven to be the seat's own, or the
  configured primary for a seat that works there.
- **Approve** and **Reject** show only while an approval step of the task's workflow awaits a
  decision on the hand-in shown. They use the run page's request and confirmation, with its run,
  step, attempt, sha and revision checks. Otherwise the Review tab offers **Open a review round**
  and dismissing a FAIL. Both name the run the page shows and are refused once another run has the
  task's id. A review opens on the task's current commit (the latest hand-in for a layout that
  reviews on demand), which may be newer than the hand-in shown; the answer names it.

### Devices

`/devices` is the page for LAN pairing; with `--lan` off it says pairing is off. See
[Pairing a phone](#pairing-a-phone).

## Pairing a phone

`munsu serve --lan` serves the workbench to other devices over HTTPS only, from `0.0.0.0:7373` unless
`--listen` says otherwise; `--lan-host` names the address devices use. [Phones on the
LAN](deployment.md#phones-on-the-lan) describes the certificate in `~/.munsu/tls/`, the QR code and
its fingerprint, the one-time code and its 5-minute expiry. In short:

- serve prints a QR code of `https://<host>:<port>/pair?code=<code>`, its expiry and the
  certificate's SHA-256 fingerprint to its terminal output, never to its log. Open the link on the
  device, compare the fingerprint with the browser's certificate warning, and confirm a device
  name. The confirm page does not use the code up, so a link preview cannot; confirming does.
- The device gets its own token in a `munsu_device` cookie (`HttpOnly`, `Secure`,
  `SameSite=Strict`, 400 days). munsu keeps only the token's SHA-256 in `~/.munsu/devices.yaml`.
- Five wrong codes from one address in a minute are refused with `429` for the next minute. Opening
  a pairing link with a wrong code counts too, so a link on another site can delay pairing from your
  address by a minute; it uses up no code.
- The **Devices** page on this machine mints more codes with **Pair a device**,
  as a QR code and a link. A paired device gets `403` for it, and an unpaired one `401`.

### Revoking a device

```sh
munsu device list              # id, name, paired and last-seen time; --json for each as an object
munsu device revoke <id>       # unpair; a running serve refuses its next request
```

The **Revoke** button on the Devices page does the same, and so does a paired device's own **Sign
out**. A revoked device's requests get `401` (a page navigation gets the page that says to pair); serve
also ends the device's open event streams. An unknown id is refused with the step
`munsu device list`. A seat cannot list or revoke devices.

## Security model

- **Loopback by default.** Without `--lan`, `--listen` must be a literal loopback address, and
  `--lan-host` is refused. Nothing listens on another address.
- **With `--lan`, HTTPS only.** One TLS listener (TLS 1.2 or later), no plain HTTP and no redirect.
  `/v1/` answers only on loopback (`401` elsewhere). A paired device reaches the workbench, not the
  API.
- **This machine is trusted.** [Who gets in](#who-gets-in) says what that gives away.
- **Tokens.** A device token is kept only as its SHA-256, and a pairing code only as its SHA-256 in
  memory. munsu logs a device's id and address when it pairs, never a token or a code. The device
  cookie is `HttpOnly` and `SameSite=Strict`.
- **Other sites.** A page of another site, or of another port on this machine, can make your browser
  send requests to serve. The `Host` check stops a site whose name was pointed at loopback (DNS
  rebinding). A request whose `Sec-Fetch-Site` is `cross-site` or `same-site` gets `403`, except a
  top-level navigation, so a link to the workbench works and a frame, script, image or `fetch` does
  not. An `Origin` other than serve's gets `403`, and Go's cross-origin protection covers every
  request that changes state. Streams, conversations, diffs and the workspace's other data
  addresses refuse every navigation. serve sends no CORS header.
- **Old browsers.** One that sends no `Sec-Fetch-Site` (Safari before 16.4) has only its own
  same-origin policy, which keeps another site from reading serve's answers but not from sending a
  `GET`, and with enough of them it can hold the workbench's streams busy, so that your own page gets
  no live updates until that site's page closes.
- **Page headers.** Every response carries `Cache-Control: no-store`, a `Content-Security-Policy`
  that allows scripts only from the page's own origin, `X-Frame-Options: DENY`,
  `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, and
  `Cross-Origin-Resource-Policy` and `Cross-Origin-Opener-Policy`, both `same-origin`.
- **Same trust as the API token.** A browser on this machine and a paired device are, like the token,
  the lead for every project in the home and can start coding agents.

## For embedding

The workbench is one package, `internal/web`, with no dependency on cobra or on serve's listener.
`web.New(web.Config) (http.Handler, error)` returns the handler that `munsu serve` mounts at `/`, so
another host, such as a desktop app, can mount it. `Config` needs:

| Field | Meaning |
| --- | --- |
| `Home` | The munsu home. |
| `Load` | Returns the current `task.Env` for an action, so a changed config is read. |
| `Log` | The logger. |

Optional: `Events` (an `http.Handler` for a task's journal, mounted at `/tasks/{id}/events`; without
it the task page does not stream), `Activity` (the same for every run's events, at
`/activity/events`), `TermPoll` and `TermIdle` (the terminal's poll interval and idle
time), and `LAN` (pairing; `nil` admits this machine alone). The handler reads the
listener's port from `http.LocalAddrContextKey`, which `http.Server` sets. `New`
refuses a `Config` missing a required field. The boundary test in
[`internal/boundaries_test.go`](../internal/boundaries_test.go) keeps `internal/web` from importing
`internal/cli`, `internal/api` or cobra, and requires its actions to call the `task` functions the
CLI calls.

After editing a `.templ` file regenerate its `_templ.go` (`go generate ./internal/web/...`, see
[AGENTS.md](../AGENTS.md)); the generated files are committed, so a build needs no templ CLI. The
vendored htmx and htm files are pinned by SHA-256 in
[`internal/web/vendor.pins`](../internal/web/vendor.pins).

## Browser tests

A Playwright suite that drives the workbench in a real browser, against a built munsu with tmux and
fake seats, lives in [`e2e/browser/`](../e2e/browser); its run instructions are in
[`e2e/browser/README.md`](../e2e/browser/README.md). It is not part of `go test`. The workbench's
handlers have Go tests in `internal/web`, which `go test ./...` runs.
