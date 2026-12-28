# munsu browser e2e

A Playwright suite that drives munsu's browser workbench (`munsu serve`) in a headless browser,
against munsu built from this tree, real tmux seats and the fake harness
(`e2e/testdata/fake`). It is not part of `go test`: there are no Go files here.

Every spec runs twice, in the `phone` project (390x844, touch, mobile) and the `desktop` project
(1440x900). Each view a spec visits must not scroll sideways
(`document.scrollingElement.scrollWidth <= innerWidth`). At phone size every link, button, field
and summary must be at least 44x44 CSS px. A page error, a CSP violation or a console error fails
the test, except the one 401, 404 or 409 a spec names just before the step that causes it.

## What it covers

- `specs/loop.spec.js` runs a full fake-seat loop:
  - start a task from the New task dialog; the tree shows it without a reload;
  - watch the seat come up and the journal stream live;
  - open the seat terminal and type into the real tmux seat: `tmux capture-pane` on the rig's
    socket shows the text, and `munsu ls --json` and the page's hold pill show the seat on hold
    while typing and off hold after;
  - send the seat a message, which the seat reads into `FAKE_DIR/inbox` on its doorbell and
    answers with a hand-in;
  - read the seat inbox, then the hand-in's diff and required checks;
  - open a review round, which the reader FAILs, and dismiss the FAIL so the round passes;
  - ack the lead's mail;
  - preview the stop with `--discard`, then stop.

  The task page must not reload at any point in this; a marker set on its window must survive.
  With the reader's FAIL and its filled Dismiss form on the page, the spec waits for a swap of
  the task state (the seat name `reviewer-1.r1` has a dot, as task ids do), then checks that the
  form and its text survived, that nothing sits outside the layout (no htmx preserve pantry),
  and that the dismissal posts in place with no navigation. The hand-in opens in the changes
  panel with its file's diff and its checks, and the ack names the message, not its internal id. The
  second test finds its task with the tree's filter and the go-to palette.
- `specs/loop.spec.js` also starts a task from the CLI, opens its page, previews a stop, then runs
  `munsu stop` from the CLI: the pill, journal and actions follow it live, the stale preview
  goes, and the send form is gone, with no reload.
- `specs/workflows.spec.js` runs a formula from the browser, checks the rendered variable,
  refuses a moved decision, approves a hand-in and follows the selected branch. It also cancels
  a waiting task with the CLI and retries its workflow step twice on the same page, then adds,
  pauses, resumes, runs and removes a schedule and checks that the task it started remains live.
- `specs/editor.spec.js` builds a workflow in the editor (a task, a review gate and a branch for
  each outcome), by mouse, touch and keyboard, connects and disconnects boxes by dragging, is refused
  a cycle, undoes, previews and saves it twice, is refused over a file
  changed on disk with its draft kept, is asked before leaving, then runs it and reads the states
  off the run page's diagram, whose scroll place survives the refresh.
- `specs/inspector.spec.js` opens a seat's page, puts it on and off hold, has a restart from another
  generation refused, restarts it for real, forks it into a new task, lists its turns and rewinds it
  to the first, and stops the task, with no reload.
- `specs/pairing.spec.js` uses `munsu serve --lan` (HTTPS, self-signed) on loopback. The Devices
  page mints a pairing code, a second browser context pairs with it, the code is refused the
  second time, and Revoke ends what the device's cookie admits.
- `specs/views.spec.js` has two browsers open the address and both see the tasks, and covers the Devices page without
  `--lan`, the inbox of every task, a missing page and, on the desktop, the keyboard shortcuts
  (`?`, `g t`, `g i`, `/`, Ctrl K and Esc). It also searches for a word in a task's brief, live
  and stopped, and opens the hit's task page.

- `specs/chat.spec.js` has a rig of its own, whose lead agent is `e2e/testdata/fakelead`: it starts a
  chat from the empty page and from what is unfinished, follows a reply as it is written, queues,
  steers and stops, reloads in a turn, answers each kind of question, restarts serve in a turn, crashes
  the agent, has a message refused until the agent takes one, and closes a chat to a terminal and opens it again. Markup in what the agent says stays
  text. It follows the board of the chat's work from a plan to its result and through a failure, answers
  a question while another window does, from the board beside the chat or through its row above it, and
  measures that its tracks, marks and states line up.
- `specs/canvas.spec.js` has a rig of its own too: it chooses, edits, saves and runs a workflow on the canvas
  beside a chat, follows the chat's plan and its run until another is chosen, goes from a step to its agent
  and to a failure's reason, changes the file on disk with and without an unsaved edit, names what is shown
  in the message box, and checks that an edit is not lost unasked.
- `specs/tabs.spec.js` opens two pages of one kind as tabs: every form acts on the task of its own tab
  and answers there, a refresh keeps the typed text, caret and focus, hidden and closed tabs ask for
  nothing, and a principal that ended is seen though the element that asked is gone.
- `specs/panes.spec.js` splits, resizes and moves tabs between panes, reloads the layout, follows the
  banner, breaks one part on purpose, and runs two windows of four live panes over one stream each.
- `specs/empty.spec.js` serves a home of its own with no project, then one whose tasks cannot be read.
- `specs/shell.spec.js`, `changes.spec.js`, `terminal.spec.js`, `conversation.spec.js` and
  `composer.spec.js` cover the event stream, the changes panel, the terminal, the conversation and the
  message box.

`workspace.js` holds how a spec reaches a page, a task and an agent on a phone and on a desktop. A tab
puts its own prefix on the ids of the page in it, so a spec names one as `[id$=__outcome]`.

## Prerequisites

- Go (the version `go.mod` names) on `PATH`: the global setup runs `go build -o` for munsu
  from this tree into the rig's temp dir.
- tmux, git and Node.js with npm (checked with Node 26 and npm 12) on `PATH`.
- Google Chrome installed, which is the default browser. Or run Playwright's own Chromium with
  `MUNSU_E2E_BROWSER=bundled`, after `npx playwright install chromium`.

## Run

```sh
cd e2e/browser
npm ci
npx playwright test
```

`npm test` runs the same thing. To run one spec or one project:
`npx playwright test specs/loop.spec.js --project phone`.

The run is headless and uses one worker, since the specs share one rig. A full run takes about a
minute.

## What a run starts, and what it ends

The global setup (`global-setup.js`, `rig.js`) makes a root `/tmp/mwbe.XXXXXX` and builds the
rig in it:

- `bin/munsu`, `bin/fake` and a `bin/tmux` symlink;
- a throwaway `HOME` at `h/`, whose munsu home `h/.munsu` has:
  - `config.yaml` with project `app`, which has one required check;
  - the `webloop` layout: a hand-in writer and a reader, with `review_on_demand`;
  - the fake harness, verified;
  - a random API token;
- a git repo `repo/`;
- `munsu watch` in the foreground;
- `munsu serve` on a free loopback port, and `munsu serve --lan` on another one.

Seats run on the tmux server at `h/.munsu/tmux.sock`, whose path the setup checks is at most 103
bytes. Each spec opens serve's address, which asks for no sign-in.

Playwright runs the teardown after the last spec, whether specs passed or failed. The teardown
ends what the setup started:

- the process groups of watch and the two serves (TERM, then KILL after 10s). A group is
  signalled only while its leader still runs the rig's `bin/munsu`.
- the tmux server on the rig's socket (`tmux -S … kill-server`);
- the root.

A run that was killed before its teardown leaves its root behind. The next run's setup ends that
rig: one whose owner pid is gone. The suite never touches processes, tmux servers or `/tmp`
dirs it did not create.

## Environment overrides

| Variable | Default | Effect |
| --- | --- | --- |
| `MUNSU_E2E_OUT` | `e2e/browser/out` | Where screenshots, the HTML report and failure traces go |
| `MUNSU_E2E_BROWSER` | (system Chrome) | `bundled` runs Playwright's own Chromium instead of channel `chrome` |
| `MUNSU_E2E_KEEP` | unset | `1` keeps the rig's root (logs, home, repo) after the run; processes are still ended |

## Output

Under `MUNSU_E2E_OUT` (gitignored by default):

- `screens/phone/*.png` and `screens/desktop/*.png`: a full-page screenshot of each view at
  each viewport (task list and start form, live task, terminal, typing, hand-in, round
  FAIL and PASS, inboxes, stop preview, stopped task, devices and pairing);
- `report/index.html`: Playwright's HTML report (`npx playwright show-report out/report`);
- `test-results/`: a failed test's screenshot, error context and trace
  (`npx playwright show-trace <trace.zip>`).

The rig's `watch.log`, `serve.log` and `serve-lan.log` are in its root. Set
`MUNSU_E2E_KEEP=1` to read them after a run.
