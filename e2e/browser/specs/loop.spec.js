// A full fake-seat loop driven from the browser, at each viewport: start a task from the form,
// watch it update live, type into its real tmux seat (held while typing, released after) with
// the key bar, send the seat a message it reads, read the hand-in's diff and checks, open a
// review round, dismiss its FAIL, then preview a --discard stop and stop.
import fs from "node:fs";
import { test, expect, signIn, mark, checkView } from "../fixtures.js";

// The brief the fake harness runs: the soldier hands in on its first doorbell, once; the reader
// fails the round.
const brief = [
  "Add hello.txt.",
  'soldier-bell: test -e hello.txt || { echo hello > hello.txt && git add hello.txt && git commit -qm "add hello" && munsu done -m "hello added"; }',
  'reviewer: munsu done FAIL -m "hello.txt says hello, not hi"',
].join("\n");

// strays are the elements outside the page's layout: anything after <body>, such as htmx's
// preserve pantry left behind by an id it could not look up, and any body child but the app,
// its dialogs and scripts.
function strays() {
  const out = [];
  for (let n = document.body.nextElementSibling; n; n = n.nextElementSibling) out.push(n.tagName + "#" + n.id);
  for (const n of document.body.children) {
    if (!n.matches(".app, dialog, script")) out.push("body > " + n.tagName + "#" + n.id);
  }
  return out;
}

test("start, watch, type, send, hand in, review, dismiss, stop", async ({ page, rig, allowed }, info) => {
  const id = "loop." + info.project.name;
  const seat = id + "/soldier-1";
  const seatState = (name) => rig.json("ls", id).tasks[0].seats.find((s) => s.name === name);
  const journal = page.locator(".journal-rows");

  await signIn(page, rig);

  // Start from the form; the list shows the task without a reload.
  const list = await mark(page);
  const start = page.locator("details.start");
  if (!(await start.evaluate((d) => d.open))) await start.locator("summary").click();
  await checkView(page, info, "tasks-start-form");
  await start.getByLabel("Task id").fill(id);
  await start.getByLabel("Project").selectOption("app");
  await start.getByLabel("Brief").fill(brief);
  await start.getByLabel(/^Layout/).fill("webloop");
  await page.getByRole("button", { name: "Start", exact: true }).click();
  await expect(page.locator("#start-outcome")).toContainText("Started " + id, { timeout: 60_000 });
  await expect(page.locator(`[data-task="${id}"]`)).toBeVisible({ timeout: 15_000 });
  await expect(page.locator(`[data-lane="running"] [data-task="${id}"]`)).toBeVisible();
  expect(await list.same(), "the task list reloaded the page").toBe(true);
  await checkView(page, info, "tasks-list");

  // The activity of every run follows this one live, each event once.
  const act = await page.context().newPage();
  await act.goto(rig.base + "/activity?task=" + id);
  await expect(act.locator("#activity [data-status]")).toHaveText("live");
  await expect(act.locator(".activity-rows")).toContainText("task.started");
  await checkView(act, info, "activity");

  // The task page: its seat comes up, and the journal streams.
  await page.getByRole("link", { name: "Open " + id }).click();
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(page.locator("#journal-h [data-status]")).toHaveText("live");
  await expect(journal).toContainText("task.started");
  const soldier = page.locator('[data-seat="soldier-1"]');
  await expect(soldier.locator(".pill")).toHaveText("alive", { timeout: 60_000 });
  await expect(page.locator(".next")).toContainText("No hand-in yet");
  await checkView(page, info, "task-live");

  // Capture the real stream to disconnect it in the same turn as a queued key.
  await page.addInitScript(() => {
    window.EventSource = class extends EventSource {
      constructor(url) {
        super(url);
        if (url.includes("/terminal/stream")) window.terminalStream = this;
      }
    };
  });
  // The seat terminal: the screen streams from the real tmux pane.
  await soldier.getByRole("link", { name: "Terminal" }).click();
  await expect(page).toHaveURL(rig.base + `/tasks/${id}/seats/soldier-1/terminal`);
  await expect(page.locator("[data-term-status]")).toHaveText("live");
  await expect(page.locator(".xterm-rows")).toContainText("fake ready", { timeout: 30_000 });
  await checkView(page, info, "terminal");

  // Losing the stream drops a pending batch, disarms Ctrl and requires an explicit reopen.
  const posts = [];
  page.on("request", (r) => { if (r.url().endsWith("/terminal/input")) posts.push(new URLSearchParams(r.postData()).get("data")); });
  await page.evaluate(() => {
    document.querySelector('[data-term-key="esc"]').click();
    document.querySelector('[data-term-key="ctrl"]').click();
    window.terminalStream.dispatchEvent(new Event("error"));
  });
  await expect(page.locator("[data-term-status]")).toHaveText("disconnected");
  await expect(page.locator('[data-term-key="ctrl"]')).toHaveAttribute("aria-pressed", "false");
  await expect(page.locator("[data-term-key]:enabled")).toHaveCount(0);
  expect(await page.evaluate(() => window.terminalStream.readyState === EventSource.CLOSED)).toBe(true);
  await page.getByRole("link", { name: "Reopen terminal" }).click();
  await expect(page.locator(".xterm-rows")).toContainText("fake ready");
  expect(posts).toEqual([]);

  // A read-only terminal keeps the same EventSource for automatic reconnection.
  const readOnly = await page.context().newPage();
  await readOnly.addInitScript(() => {
    document.addEventListener("readystatechange", () => {
      if (document.readyState === "interactive") document.querySelector("[data-term-stream]").removeAttribute("data-term-input");
    });
    window.EventSource = class extends EventSource {
      constructor(url) { super(url); window.stream = this; }
    };
  });
  await readOnly.goto(page.url());
  await expect(readOnly.locator("[data-term-stream]")).not.toHaveAttribute("data-term-input", /.+/);
  await expect(readOnly.locator("[data-term-status]")).toHaveText("live");
  await readOnly.evaluate(() => window.stream.dispatchEvent(new Event("error")));
  await expect(readOnly.locator("[data-term-status]")).toHaveText("reconnecting");
  await readOnly.close();

  // Typing reaches the pane and holds the seat.
  const typed = "typed-in-" + info.project.name;
  await page.locator("[data-term-screen]").click();
  await page.keyboard.type(typed);
  await expect.poll(() => rig.capture(seat), { message: "typed text in the tmux pane" }).toContain(typed);
  await expect(page.locator("[data-term-hold]")).toBeVisible();
  expect(seatState("soldier-1").hold, "munsu ls shows the seat on hold while typing").toBe(true);
  await expect(page.locator(".xterm-rows")).toContainText(typed);

  // Hold a refused middle batch until more keys have queued behind it. Neither those keys
  // nor an armed modifier may carry through to the next command.
  const input = "**/terminal/input";
  allowed.push(/status of 409 .*terminal[/]input[)]$/);
  const blocked = Promise.withResolvers();
  await page.route(input, blocked.resolve, { times: 1 });
  await page.keyboard.type("x");
  const route = await blocked.promise;
  await page.keyboard.type("discard-me");
  await page.getByRole("button", { name: "Ctrl", exact: true }).click();
  await route.fulfill({ status: 409, json: { refused: { why: "task busy" } } });
  await expect(page.locator("[data-term-notice]")).toContainText("discarded");
  await expect(page.locator('[data-term-key="ctrl"]')).toHaveAttribute("aria-pressed", "false");

  await expect(page.locator("[data-term-key]:enabled")).toHaveCount(0);
  const rejected = posts.length;
  await page.keyboard.type("suffix");
  await page.keyboard.press("Enter");
  await page.getByRole("button", { name: "Resume typing" }).click();
  const sent = page.waitForResponse(r => r.url().endsWith("/terminal/input") && r.status() === 204);
  await page.keyboard.type("M");
  await sent;
  expect(posts.slice(rejected)).toEqual(["M"]);
  expect(rig.capture(seat)).not.toMatch(/suffix|discard-me/);

  // The key bar: Ctrl then g is ^G, Esc is ^[, the up arrow ^[[A, as the seat's tty echoes them.
  await page.getByRole("button", { name: "Ctrl", exact: true }).click();
  await expect(page.getByRole("button", { name: "Ctrl", exact: true })).toHaveAttribute("aria-pressed", "true");
  await page.keyboard.type("g");
  await expect(page.getByRole("button", { name: "Ctrl", exact: true })).toHaveAttribute("aria-pressed", "false");
  await page.getByRole("button", { name: "Esc" }).click();
  await page.getByRole("button", { name: "↑" }).click();
  await page.keyboard.type("end");
  await expect.poll(() => rig.capture(seat), { message: "key bar keys in the tmux pane" }).toContain(typed + "M^G^[^[[Aend");
  await page.getByRole("button", { name: "Enter" }).click();
  await checkView(page, info, "terminal-typing");

  // The typing idles: the hold comes off, the page says so, and the journal records the session.
  await expect(page.locator("[data-term-hold]")).toBeHidden({ timeout: 30_000 });
  await expect.poll(() => seatState("soldier-1").hold, { message: "the hold comes off once typing idles" }).toBe(false);
  await page.locator(".crumb").getByRole("link", { name: id }).click();
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(journal).toContainText("terminal.typed");

  // Send the seat a message: the seat reads it on its doorbell and hands in. The page follows it
  // live: the journal, the unreviewed pill and the next step, with no reload.
  const live = await mark(page);
  const text = "please hand in hello.txt (" + info.project.name + ")";
  await page.getByLabel(/^To/).fill(seat);
  await page.getByLabel(/^Text/).fill(text);
  await page.getByRole("button", { name: "Send", exact: true }).click();
  await expect(page.locator("#send-outcome")).toContainText("Sent to " + seat);
  await expect
    .poll(() => fs.existsSync(rig.seatCfg(id, "soldier-1", "inbox")) && fs.readFileSync(rig.seatCfg(id, "soldier-1", "inbox"), "utf8"), {
      message: "the seat read the message from its inbox",
      timeout: 60_000,
    })
    .toContain(text);
  await expect(journal).toContainText("handin.unreviewed", { timeout: 60_000 });
  await expect(journal).toContainText("checks.passed");
  await expect(page.locator("#task-state .pill-warn").first()).toContainText("unreviewed");
  await expect(page.locator(".next")).toContainText("unreviewed");
  expect(await live.same(), "the task page reloaded").toBe(true);
  await checkView(page, info, "task-handed-in");

  // The seat's inbox shows the message it read, acked.
  await soldier.getByRole("link", { name: "Inbox" }).click();
  await page.getByRole("link", { name: "Show acked" }).click();
  await expect(page.locator(".msg").filter({ hasText: text })).toContainText("acked");
  await checkView(page, info, "seat-inbox");
  await page.locator(".crumb").getByRole("link", { name: id }).click();

  // The hand-in: its diff from the base, file by file, and its required checks.
  await page.getByRole("link", { name: /^Latest hand-in/ }).click();
  await expect(page.locator(".diff-stat")).toContainText("hello.txt");
  const file = page.locator('details.diff-file[data-file="hello.txt"]');
  await expect(file.locator(".diff")).toContainText("+hello");
  await expect(file.locator("summary")).toContainText("added");
  await page.getByRole("button", { name: "Collapse all" }).click();
  await expect(file.locator(".diff")).toBeHidden();
  await page.getByRole("navigation", { name: "Changed files" }).getByRole("link", { name: "hello.txt" }).click();
  await expect(page).toHaveURL(/#file__hello_2etxt$/);
  await page.getByRole("button", { name: "Expand all" }).click();
  await expect(file.locator(".diff")).toBeVisible();
  await expect(page.locator('[data-check="readme"]')).toContainText("ok");
  await expect(page.locator('[data-check="readme"] .check-tail')).toContainText("readme ok");
  await expect(page.getByText("checks passed")).toBeVisible();
  await checkView(page, info, "handin");
  await page.locator(".crumb").getByRole("link", { name: id }).click();

  // Review: the round opens, its reader fails it, and the lead dismisses the FAIL, live.
  const review = await mark(page);
  await page.getByRole("button", { name: "Open a review round" }).click();
  await expect(page.locator("#outcome")).toContainText("Round 1 opened", { timeout: 60_000 });
  await expect(journal).toContainText("round.opened");
  const round = page.locator('[data-round="1"]');
  await expect(round.locator(".task-main .pill").first()).toHaveText("FAIL", { timeout: 120_000 });
  await expect(page.locator(".next")).toContainText("dismiss");
  await expect(round.locator(".note").first()).toContainText("hello.txt says hello");
  await checkView(page, info, "task-round-fail");

  // The review center shows the failed round on its exact sha and opens that hand-in; the task
  // page's actions stay where they are.
  const reviews = await page.context().newPage();
  await reviews.goto(rig.base + "/reviews");
  const rev = reviews.locator(`[data-review="${id}"]`);
  await expect(rev).toHaveAttribute("data-in", "changes");
  await expect(rev).toContainText("1 fail");
  const sha = await rev.locator("a.mono").getAttribute("title");
  expect(sha).toMatch(/^[0-9a-f]{40}$/);
  await checkView(reviews, info, "reviews");
  await reviews.goto(rig.base + "/agents?harness=fake");
  await expect(reviews.locator(`[data-agent="${id}/soldier-1"] a.mono[title="${sha}"]`)).toBeVisible();
  await checkView(reviews, info, "agents");
  // Cost: the fake seats run in panes, so the run is unmetered, never shown as free.
  await reviews.goto(rig.base + "/cost?task=" + id + "&by=seat");
  await expect(reviews.locator("[data-unmetered]")).not.toHaveText("0");
  await expect(reviews.locator(`[data-group="${id}/soldier-1"]`)).toBeVisible();
  await expect(reviews.locator("[data-budget]").first()).toBeVisible();
  await checkView(reviews, info, "cost");
  await reviews.close();
  // The activity page streamed the review live, every event of the run once.
  await expect(act.locator(".activity-rows")).toContainText("round.closed");
  const seqs = await act.locator(".activity-rows [data-seq]").evaluateAll((li) => li.map((x) => x.dataset.run + ":" + x.dataset.seq));
  expect(new Set(seqs).size, "an activity event shown twice").toBe(seqs.length);
  await act.close();
  // The reader's seat name has a dot (reviewer-1.r1), as task ids do. A refresh of the task's
  // state must keep the Dismiss form, and what was typed into it, in place: wait for at least one
  // swap of #task-state (its element is replaced) with the form on the page and filled.
  const reader = round.locator(".verdict").first();
  const reason = "hello is what the brief asks for";
  await reader.getByLabel("Why the FAIL does not hold").fill(reason);
  await page.evaluate(() => {
    document.getElementById("task-state").dataset.seen = "1";
  });
  await expect
    .poll(() => page.evaluate(() => document.getElementById("task-state")?.dataset.seen === undefined), {
      message: "the task state refreshed",
      timeout: 30_000,
    })
    .toBe(true);
  await expect(round.locator(".task-main .pill").first()).toHaveText("FAIL");
  expect(await page.evaluate(strays), "elements outside the layout after a refresh").toEqual([]);
  await expect(reader.locator("form.dismiss")).toHaveCount(1);
  await expect(reader.getByLabel("Why the FAIL does not hold")).toHaveValue(reason);
  const navigations = [];
  page.on("framenavigated", (f) => f === page.mainFrame() && navigations.push(f.url()));
  await reader.getByRole("button", { name: "Dismiss FAIL" }).click();
  await expect(page.locator("#outcome")).toContainText("FAIL dismissed");
  expect(navigations, "the dismissal navigated away from the task page").toEqual([]);
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(round.locator(".task-main .pill").first()).toHaveText("PASS");
  await expect(round).toContainText("dismissed: hello is what the brief asks for");
  await expect(page.locator(".next")).toContainText("passed");
  expect(await review.same(), "the task page reloaded during review").toBe(true);
  expect(await page.evaluate(strays), "elements outside the layout after the dismissal").toEqual([]);
  await checkView(page, info, "task-round-pass");

  // The lead's inbox: the hand-in notice, which the lead acks.
  await page.getByRole("link", { name: "Lead inbox" }).click();
  const notice = page.locator(".msg").filter({ hasText: "handed in" }).first();
  await expect(notice).toBeVisible();
  await checkView(page, info, "lead-inbox");
  await notice.getByRole("button", { name: "Ack" }).click();
  await expect(page.locator("#inbox-outcome")).toContainText("Acked 1 message");
  // The ack names the message by its sender and text, not by munsu's internal id.
  await expect(page.locator("#inbox-outcome")).toContainText("munsu: " + id + "/soldier-1 handed in");
  await expect(page.locator("#inbox-outcome")).not.toContainText(":lead:");
  await page.locator(".crumb").getByRole("link", { name: id }).click();

  // Stop: preview with --discard, then stop for real; the page shows the stopped record.
  const stop = await mark(page);
  await page.getByText("drop unmerged work").click();
  await page.getByRole("button", { name: "Preview stop" }).click();
  await expect(page.locator("#outcome")).toContainText(id + " would stop");
  expect(rig.task(id), "the preview stopped the task").toBeTruthy();
  await checkView(page, info, "stop-preview");
  // Once the task stops, the page's lead inbox refreshes one last time, is refused with 409 (the
  // task stopped) and stops polling: the one console error this test expects.
  allowed.push(new RegExp(`status of 409 .*/tasks/${id.replace(".", "\\.")}/inbox\\)$`));
  await page.getByRole("button", { name: "Stop " + id }).click();
  await expect(page.locator("#outcome")).toContainText(id + " stopped", { timeout: 60_000 });
  await expect(page.locator("#inbox")).toContainText("stopped");
  await expect(page.locator("#inbox")).not.toHaveAttribute("hx-trigger", /every/);
  await expect(journal).toContainText("task.stopped");
  await expect(page.locator("#journal-h [data-status]")).toHaveText("stopped");
  await expect(page.locator("#task-state .pill").first()).toHaveText("stopped");
  await expect(page.getByRole("button", { name: "Open a review round" })).toHaveCount(0);
  // A stopped task is read-only: no send form, and its lead mail panel says so without a CLI
  // command first.
  await expect(page.locator("form.send")).toHaveCount(0);
  await expect(page.locator("#inbox")).toContainText("takes no more mail");
  expect(await stop.same(), "the task page reloaded during stop").toBe(true);
  await expect.poll(() => rig.task(id), { message: "munsu ls still lists the task" }).toBeUndefined();
  await checkView(page, info, "task-stopped");

  // The board keeps the stopped run as an archived row that opens that run, not a live card.
  await page.goto(rig.base + "/");
  await expect(page.locator(`[data-task="${id}"]`)).toHaveCount(0);
  const archived = page.locator(`#archive [data-archived="${id}"] a`).first();
  await expect(archived).toHaveAttribute("href", new RegExp(`^/tasks/${id.replace(".", "\\.")}\\?uuid=.+`));
  await checkView(page, info, "board-archive");
  await archived.click();
  await expect(page.locator("#task-state .pill").first()).toHaveText("stopped");
  await expect(page.locator("form.send")).toHaveCount(0);
});

// A stop from the CLI reaches an open task page live: the pill, the actions and a stop preview
// the page showed all follow it, with no reload.
test("a CLI stop updates the open task page", async ({ page, rig, allowed }, info) => {
  const id = "cli." + info.project.name;
  rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", "Wait.", "--wait=false");
  await signIn(page, rig);
  // The task list's filter narrows to the task; the go-to palette opens it.
  await page.getByPlaceholder(/^Filter tasks/).fill(id);
  await expect(page.locator(`[data-task="${id}"]`)).toBeVisible();
  await expect(page.locator(".task[data-task]:visible")).toHaveCount(1);
  await page.getByPlaceholder(/^Filter tasks/).fill("no-such-task-here");
  await expect(page.locator(".filter-none")).toBeVisible();
  await page.getByRole("button", { name: /^Go to/ }).click();
  const palette = page.getByRole("dialog", { name: "Go to" });
  await palette.getByRole("searchbox").fill(id);
  await expect(palette.getByRole("option").first()).toContainText(id);
  await palette.getByRole("searchbox").press("Enter");
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(page.locator("#journal-h [data-status]")).toHaveText("live");
  await expect(page.locator("#task-state .pill").first()).toHaveText("live");
  const live = await mark(page);
  await page.getByRole("button", { name: "Preview stop" }).click();
  await expect(page.locator("#outcome")).toContainText(id + " would stop");

  allowed.push(new RegExp(`status of 409 .*/tasks/${id.replace(".", "\\.")}/inbox\\)$`));
  // Both live views suspend while the host stops the task. Resume at their respective
  // cursors and compare every displayed sequence number against the stopped journal.
  const act = await page.context().newPage();
  await act.goto(rig.base + "/activity?task=" + id);
  await expect(act.locator("[data-status]")).toHaveText("live");
  for (const view of [page, act]) {
    await view.evaluate(() => window.dispatchEvent(new Event("offline")));
    await expect(view.locator("[data-status]")).toHaveText("reconnecting");
  }
  rig.munsu("stop", id);
  for (const view of [page, act]) await view.evaluate(() => window.dispatchEvent(new Event("online")));
  await expect(page.locator("#task-state .pill").first()).toHaveText("stopped", { timeout: 20_000 });
  await expect(act.locator(".activity-rows")).toContainText("task.stopped");
  const events = await (await page.request.get(rig.base + "/tasks/" + id + "/events")).json();
  const seqs = view => view.locator(".journal-row").evaluateAll(rows => rows.map(row => Number(row.dataset.seq)));
  expect(await seqs(page)).toEqual(events.events.map(e => e.seq));
  expect((await seqs(act)).reverse()).toEqual(await seqs(page));
  await act.close();
  await expect(page.locator("#journal-h [data-status]")).toHaveText("stopped");
  await expect(page.locator("#outcome")).not.toContainText("would stop");
  await expect(page.getByRole("button", { name: "Stop " + id })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Open a review round" })).toHaveCount(0);
  await expect(page.locator("form.send")).toHaveCount(0);
  expect(await live.same(), "the task page reloaded").toBe(true);
  expect(await page.evaluate(strays), "elements outside the layout").toEqual([]);
  await checkView(page, info, "task-stopped-from-cli");
});
