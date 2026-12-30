// A full fake-seat loop driven from the browser, at each viewport: start a task from the form,
// watch it update live, type into its real tmux seat (held while typing, released after) with
// the key bar, send the seat a message it reads, read the hand-in's diff and checks, open a
// review round, dismiss its FAIL, then preview a --discard stop and stop.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, mark, checkView } from "../fixtures.js";
import { newTask, openPage, openTask, tab, task } from "../workspace.js";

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
    if (!n.matches("#app, noscript, script")) out.push("body > " + n.tagName + "#" + n.id);
  }
  return out;
}

test("start, watch, type, send, hand in, review, dismiss, stop", async ({ page, rig }, info) => {
  const id = "loop." + info.project.name;
  const seat = id + "/soldier-1";
  const seatState = (name) => rig.json("ls", id).tasks[0].seats.find((s) => s.name === name);
  const here = tab(page), journal = here.locator(".journal-rows");

  await openHome(page, rig);

  // Start from the form; the tree shows the task without a reload, and the task opens.
  const list = await mark(page);
  await newTask(page, info);
  const start = page.getByRole("dialog", { name: "New task" });
  await checkView(page, info, "tasks-start-form");
  await start.getByLabel("Task id").fill(id);
  await start.getByLabel("Project").selectOption("app");
  await start.getByLabel("Brief").fill(brief);
  await start.getByLabel(/^Layout/).fill("webloop");
  await start.getByRole("button", { name: "Start", exact: true }).click();
  await expect(page.locator("#toast")).toContainText("Started " + id, { timeout: 60_000 });
  await expect(start).toHaveCount(0);
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await expect(task(page, info, id)).toBeVisible({ timeout: 15_000 });
  await expect(task(page, info, id)).toHaveAccessibleName(/, In progress/);
  expect(await list.same(), "starting a task reloaded the page").toBe(true);
  await checkView(page, info, "tasks-list");

  // The activity of every run follows this one live, each event once.
  const act = await page.context().newPage();
  await act.goto(rig.base + "/activity?task=" + id);
  await expect(act.locator("[id$=__activity] [data-status]")).toHaveText("live");
  await expect(act.locator(".activity-rows")).toContainText("task.started");
  await checkView(act, info, "activity");

  // The task page: its seat comes up, and the journal streams.
  await openTask(page, info, id);
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(tab(page).locator("[id$=__journal-h] [data-status]")).toHaveText("live");
  await expect(journal).toContainText("task.started");
  const soldier = tab(page).locator('[data-seat="soldier-1"]');
  await expect(soldier.locator(".pill")).toHaveText("alive", { timeout: 60_000 });
  await expect(tab(page).locator(".next")).toContainText("No hand-in yet");
  await checkView(page, info, "task-live");

  // The seat terminal, from the task page's link. Its own spec drives it; here one typed line
  // holds the seat, and the journal records the session.
  await soldier.getByRole("link", { name: "Terminal" }).click();
  await expect(page).toHaveURL(rig.base + `/tasks/${id}/seats/soldier-1/terminal`);
  await expect(page.locator(".term-rows")).toContainText("fake ready", { timeout: 30_000 });
  await page.locator("[data-term-screen]").click();
  const typed = "typed-in-" + info.project.name;
  await page.keyboard.type(typed);
  await expect.poll(() => rig.capture(seat), { message: "typed text in the tmux pane" }).toContain(typed);
  await page.keyboard.press("Enter");
  await expect(page.locator("[data-term-hold]")).toBeVisible();
  await expect.poll(() => seatState("soldier-1").hold, { message: "the hold comes off once typing idles" }).toBe(false);
  await page.goto(rig.base + "/tasks/" + id);
  await expect(journal).toContainText("terminal.typed");

  // Send the seat a message: the seat reads it on its doorbell and hands in. The page follows it
  // live: the journal, the unreviewed pill and the next step, with no reload.
  const live = await mark(page);
  const text = "please hand in hello.txt (" + info.project.name + ")";
  await expect(tab(page).getByLabel(/^To/)).toHaveValue(seat);
  await tab(page).getByLabel(/^Text/).fill(text);
  await tab(page).getByRole("button", { name: "Send", exact: true }).click();
  await expect(tab(page).locator("[id$=__send-outcome]")).toContainText("Sent to " + seat);
  await expect
    .poll(() => fs.existsSync(rig.seatCfg(id, "soldier-1", "inbox")) && fs.readFileSync(rig.seatCfg(id, "soldier-1", "inbox"), "utf8"), {
      message: "the seat read the message from its inbox",
      timeout: 60_000,
    })
    .toContain(text);
  await expect(journal).toContainText("handin.unreviewed", { timeout: 60_000 });
  await expect(journal).toContainText("checks.passed");
  await expect(tab(page).locator("[id$=__task-state] .pill-warn").first()).toContainText("unreviewed");
  await expect(tab(page).locator(".next")).toContainText("unreviewed");
  expect(await live.same(), "the task page reloaded").toBe(true);
  await checkView(page, info, "task-handed-in");
  if (info.project.name === "phone") {
    // The row of sections goes to the screen's edges, each of them can be read whole, and what scrolls
    // under it keeps clear of it.
    const row = tab(page).getByRole("navigation", { name: "On this page" });
    for (const width of [320, 390]) {
      await page.setViewportSize({ width, height: 844 });
      expect(await row.evaluate((e) => [e.getBoundingClientRect().left, innerWidth - e.getBoundingClientRect().right])).toEqual([0, 0]);
      const last = await row.evaluate((e) => { e.scrollLeft = e.scrollWidth; const l = e.lastElementChild.getBoundingClientRect(); return { right: innerWidth - l.right, below: e.getBoundingClientRect().bottom - l.bottom }; });
      expect(last.right, "the last section on screen at " + width).toBeGreaterThanOrEqual(8);
      expect(last.below, "room under the sections").toBeGreaterThanOrEqual(10);
    }
    await row.evaluate((e) => { e.scrollLeft = 0; });
  }

  // The seat's inbox shows the message it read, acked.
  await soldier.getByRole("link", { name: "Inbox" }).click();
  await tab(page).getByRole("link", { name: "Show acked" }).click();
  await expect(tab(page).locator(".msg").filter({ hasText: text })).toContainText("acked");
  await checkView(page, info, "seat-inbox");
  await openTask(page, info, id);

  // The hand-in: its URL opens the task with the changes panel at it, in a sheet on a narrow
  // window; its file's diff from the base, and its required checks.
  const taskPage = page.url();
  await tab(page).getByRole("link", { name: /^Latest hand-in/ }).click();
  const panel = page.locator(info.project.name === "phone" ? "#sheet" : "#panel");
  const hello = panel.getByRole("button", { name: /hello\.txt/ });
  await expect(hello).toContainText("added");
  await panel.getByRole("button", { name: "Review", exact: true }).click();
  await panel.locator("summary").filter({ hasText: "readme" }).click();
  await expect(panel.locator("pre")).toContainText("readme ok");
  await expect(panel.getByRole("region", { name: "Required checks" }).locator(".chip")).toHaveText("passed");
  await checkView(page, info, "handin");
  await panel.getByRole("button", { name: /^Changes/ }).click();
  await hello.click();
  await expect(page.getByLabel("Diff of hello.txt").locator(".ln.a")).toContainText("hello");
  await checkView(page, info, "handin-diff");
  await page.goto(taskPage);

  // Review: the round opens, its reader fails it, and the lead dismisses the FAIL, live.
  const review = await mark(page);
  await tab(page).getByRole("button", { name: "Open a review round" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Round 1 opened", { timeout: 60_000 });
  await expect(journal).toContainText("round.opened");
  const round = tab(page).locator('[data-round="1"]');
  await expect(round.locator(".task-main .pill").first()).toHaveText("FAIL", { timeout: 120_000 });
  await expect(tab(page).locator(".next")).toContainText("dismiss");
  await expect(round.locator(".note").first()).toContainText("hello.txt says hello");
  if (info.project.name === "desktop") {
    // The bar that stays at the top of a narrow tab lies inside the frame of its pane, not over it.
    expect(await tab(page).locator(".jump").evaluate((bar) => {
      const b = bar.getBoundingClientRect(), pane = [...document.querySelectorAll(".pane")].find((p) => p.getBoundingClientRect().right > b.left);
      const p = pane.getBoundingClientRect(), edge = parseFloat(getComputedStyle(pane).borderLeftWidth);
      return [getComputedStyle(bar).position, b.left >= p.left + edge, b.right <= p.right - edge];
    }), "the bar leaves its pane's frame whole").toEqual(["sticky", true, true]);
  }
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
  // The FAIL used up the layout's one round: the page offers one more, bound to this hand-in.
  await expect(tab(page).locator(".next")).toContainText("rounds are used up");
  await expect(tab(page).getByRole("button", { name: "Open a review round" })).toHaveCount(0);
  await checkView(page, info, "task-max-rounds");
  await tab(page).getByRole("button", { name: "Allow one more round" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("One more round allowed");
  await expect(tab(page).getByRole("button", { name: "Open a review round" })).toBeVisible();
  // The reader's seat name has a dot (reviewer-1.r1), as task ids do. A refresh of the task's
  // state must keep the Dismiss form, and what was typed into it, in place: wait for at least one
  // swap of #task-state (its element is replaced) with the form on the page and filled.
  const reader = round.locator(".verdict").first();
  const reason = "hello is what the brief asks for";
  await reader.getByLabel("Why the FAIL does not hold").fill(reason);
  await page.evaluate(() => {
    document.querySelector(".tab-body:not([hidden]) [id$=__task-state]").dataset.seen = "1";
  });
  await expect
    .poll(() => page.evaluate(() => document.querySelector(".tab-body:not([hidden]) [id$=__task-state]")?.dataset.seen === undefined), {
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
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("FAIL dismissed");
  expect(navigations, "the dismissal navigated away from the task page").toEqual([]);
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(round.locator(".task-main .pill").first()).toHaveText("PASS");
  await expect(round).toContainText("dismissed: hello is what the brief asks for");
  await expect(tab(page).locator(".next")).toContainText("passed");
  expect(await review.same(), "the task page reloaded during review").toBe(true);
  expect(await page.evaluate(strays), "elements outside the layout after the dismissal").toEqual([]);
  await checkView(page, info, "task-round-pass");

  // The lead's inbox: the hand-in notice, which the lead acks.
  await tab(page).getByRole("link", { name: "Lead inbox" }).click();
  const notice = tab(page).locator(".msg").filter({ hasText: "handed in" }).first();
  await expect(notice).toBeVisible();
  // The tab on screen is whole with its close button, also once its title came and made it longer.
  if (info.project.name === "desktop") await expect.poll(() => page.locator(".pane.focused .tab.on").evaluate((t) => {
    const [strip, close] = [t.parentElement, t.querySelector(".ib")].map((e) => e.getBoundingClientRect());
    return close.right - strip.right;
  }), { message: "the active tab is cut" }).toBeLessThanOrEqual(0.5);
  await checkView(page, info, "lead-inbox");
  await notice.getByRole("button", { name: "Ack" }).click();
  await expect(tab(page).locator("[id$=__inbox-outcome]")).toContainText("Acked 1 message");
  // The ack names the message by its sender and text, not by munsu's internal id.
  await expect(tab(page).locator("[id$=__inbox-outcome]")).toContainText("munsu: " + id + "/soldier-1 handed in");
  await expect(tab(page).locator("[id$=__inbox-outcome]")).not.toContainText(":lead:");
  await openTask(page, info, id);

  // Mail the lead has not read when the run stops.
  const left = path.join(rig.munsuHome, "tasks", id, "seats", "lead", "inbox", "11111111-1111-4111-8111-111111111111");
  fs.writeFileSync(left, "from: soldier-1\nto: lead\n\nread me later\n", { mode: 0o600 });

  // Stop: preview with --discard, then stop for real; the page shows the stopped record.
  const stop = await mark(page);
  await tab(page).getByText("drop unmerged work").click();
  await tab(page).getByRole("button", { name: "Preview stop" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText(id + " would stop");
  expect(rig.task(id), "the preview stopped the task").toBeTruthy();
  await checkView(page, info, "stop-preview");
  await tab(page).getByRole("button", { name: "Stop " + id }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText(id + " stopped", { timeout: 60_000 });
  await expect(tab(page).locator("[id$=__inbox]")).toContainText("stopped");
  await expect(tab(page).locator("[id$=__inbox]")).not.toHaveAttribute("hx-trigger", /every/);
  await expect(journal).toContainText("task.stopped");
  await expect(tab(page).locator("[id$=__journal-h] [data-status]")).toHaveText("stopped");
  await expect(tab(page).locator("[id$=__task-state] .pill").first()).toHaveText("stopped");
  await expect(tab(page).getByRole("button", { name: "Open a review round" })).toHaveCount(0);
  // A stopped task is read-only: no send form, and its lead mail panel says so without a CLI
  // command first.
  await expect(tab(page).locator("form.send-form")).toHaveCount(0);
  await expect(tab(page).locator("[id$=__inbox]")).toContainText("takes no more mail");
  expect(await stop.same(), "the task page reloaded during stop").toBe(true);
  await expect.poll(() => rig.task(id), { message: "munsu ls still lists the task" }).toBeUndefined();
  await checkView(page, info, "task-stopped");

  // The tree shows the stopped run as no live task, and the overview keeps it as an archived row
  // that opens that run.
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await expect(task(page, info, id)).toHaveCount(0);
  await openPage(page, info, "Overview");
  await expect(page).toHaveURL(rig.base + "/tasks");
  const archived = tab(page).locator('[id$=__archive] [data-archived="' + id + '"] a').first();
  await expect(archived).toHaveAttribute("href", new RegExp("^/tasks/" + id.replace(".", "\\.") + "\\?uuid=.+"));
  await checkView(page, info, "overview-archive");
  await archived.click();
  await expect(page).toHaveURL(/\?uuid=/);
  await expect(tab(page).locator("[id$=__task-state] .pill").first()).toHaveText("stopped");
  await expect(tab(page).locator("form.send-form")).toHaveCount(0);

  // It holds the mail the lead left, and the tree's note leads there until the last ack.
  const later = tab(page).locator(".msg").filter({ hasText: "read me later" }), note = page.getByRole("button", { name: new RegExp("^" + id.replace(".", "\\.") + " \\(\\d+\\)$") });
  await expect(later).toBeVisible();
  await checkView(page, info, "stopped-mail");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await note.click();
  await expect(page).toHaveURL(/\?uuid=/);
  await later.getByRole("button", { name: "Ack", exact: true }).click();
  await expect(tab(page).locator("[id$=__inbox-outcome]")).toContainText("Acked 1 message");
  await expect(later).toHaveCount(0);
  const rest = tab(page).getByRole("button", { name: /^Ack/ });
  if (await rest.count()) await rest.first().click();
  await expect(tab(page).locator("[id$=__inbox]")).toContainText("No unacked messages");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await expect(note).toHaveCount(0);
});

// A stop from the CLI reaches an open task page live: the pill, the actions and a stop preview
// the page showed all follow it, with no reload.
test("a CLI stop updates the open task page", async ({ page, rig }, info) => {
  const id = "cli." + info.project.name;
  rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", "Wait.", "--wait=false");
  await openHome(page, rig);
  // The tree's filter narrows to the task; the go-to palette, a phone's way too, opens it.
  await expect(task(page, info, id)).toBeVisible();
  if (info.project.name === "desktop") {
    const filter = page.getByPlaceholder(/^Filter tasks/);
    await filter.fill(id);
    await expect(task(page, info, id)).toBeVisible();
    await expect(page.locator('[role=treeitem][data-fold^="task "]')).toHaveCount(1);
    await filter.fill("no-such-task-here");
    await expect(page.getByRole("tree")).toContainText("Nothing matches");
    await filter.fill("");
  }
  await page.getByRole("button", { name: /^Go to/ }).click();
  const palette = page.getByRole("dialog", { name: "Go to" });
  await palette.getByRole("combobox").fill(id);
  await expect(palette.getByRole("option").first()).toContainText(id);
  await palette.getByRole("combobox").press("Enter");
  await expect(page).toHaveURL(rig.base + "/tasks/" + id);
  await expect(tab(page), "the focus after a pick").toBeFocused();
  await expect(tab(page).locator("[id$=__journal-h] [data-status]")).toHaveText("live");
  await expect(tab(page).locator("[id$=__task-state] .pill").first()).toHaveText("live");
  const live = await mark(page);
  await tab(page).getByRole("button", { name: "Preview stop" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText(id + " would stop");

  // Both live views suspend while the host stops the task. Resume at their respective
  // cursors and compare every displayed sequence number against the stopped journal.
  const act = await page.context().newPage();
  await act.goto(rig.base + "/activity?task=" + id);
  await expect(tab(act).locator("[data-status]")).toHaveText("live");
  for (const view of [page, act]) {
    await view.evaluate(() => window.dispatchEvent(new Event("offline")));
    await expect(tab(view).locator("[data-status]")).toHaveText("reconnecting");
  }
  rig.munsu("stop", id);
  for (const view of [page, act]) await view.evaluate(() => window.dispatchEvent(new Event("online")));
  await expect(tab(page).locator("[id$=__task-state] .pill").first()).toHaveText("stopped", { timeout: 20_000 });
  await expect(act.locator(".activity-rows")).toContainText("task.stopped");
  // The journal ends after its last row.
  await expect(tab(page).locator("[id$=__journal-h] [data-status]")).toHaveText("stopped");
  const events = await (await page.request.get(rig.base + "/tasks/" + id + "/events")).json();
  const seqs = view => tab(view).locator(".journal-row").evaluateAll(rows => rows.map(row => Number(row.dataset.seq)));
  expect(await seqs(page)).toEqual(events.events.map(e => e.seq));
  expect((await seqs(act)).reverse()).toEqual(await seqs(page));
  await act.close();
  await expect(tab(page).locator("[id$=__outcome]")).not.toContainText("would stop");
  await expect(tab(page).getByRole("button", { name: "Stop " + id })).toHaveCount(0);
  await expect(tab(page).getByRole("button", { name: "Open a review round" })).toHaveCount(0);
  await expect(tab(page).locator("form.send-form")).toHaveCount(0);
  expect(await live.same(), "the task page reloaded").toBe(true);
  expect(await page.evaluate(strays), "elements outside the layout").toEqual([]);
  await checkView(page, info, "task-stopped-from-cli");
});
