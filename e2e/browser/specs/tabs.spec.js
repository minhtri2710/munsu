// Two pages of the same kind open at once, as tabs of one document: each form acts on the task of
// its own tab and answers there, a refresh keeps what its own tab holds, and a tab that is hidden
// or closed asks for nothing. Pages share ids, so without each tab's own a form posts for another.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, mark } from "../fixtures.js";
import { tab } from "../workspace.js";

// A request the service worker sees is not one a route here can answer.
test.use({ serviceWorkers: "block" });
test.beforeEach(({}, info) => test.skip(info.project.name === "phone", "both tabs are reached the same way on a phone"));

const brief = [
  "Add made.txt.",
  "soldier: echo made > made.txt && git add made.txt && git commit -qm made && munsu done -m made",
  'reviewer: munsu done FAIL -m "not yet"',
].join("\n");
const row = (page, id, seat) => page.getByRole("tree").getByRole("treeitem", { name: seat ? seat + " of " + id + "," : new RegExp("^" + id.replace(".", "\\.") + ", (?!stopped)") });
// refreshed waits until the element of id in the tab on screen was swapped for another.
async function refreshed(page, id) {
  const el = await tab(page).locator("[id$=__" + id + "]").elementHandle();
  await page.waitForFunction((x) => !x.isConnected, el, { timeout: 20_000 });
}

test("each tab's forms act on its own task and answer in it", async ({ page, rig }) => {
  const [a, b] = ["tabs.a", "tabs.b"];
  for (const id of [a, b]) rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", brief, "--wait=false");
  for (const id of [a, b]) await rig.waitFor("the hand-in of " + id, 90_000, () => rig.task(id)?.unreviewed);
  await openHome(page, rig);
  const posts = [];
  page.on("request", (r) => { if (r.method() === "POST" && !r.url().includes("/ui/")) posts.push(new URL(r.url()).pathname); });
  await row(page, a).click();
  await expect(tab(page).locator("[id$=__task-state]")).toContainText(a);
  await row(page, b).click();
  await expect(tab(page).locator("[id$=__task-state]")).toContainText(b);
  const kept = await mark(page), here = tab(page), outcome = here.locator("[id$=__outcome]").first();
  const other = page.locator(".tab-body[hidden]").filter({ has: page.locator("[id$=__task-state]") });

  // A refresh keeps this tab's typed forms and takes none from the other.
  await here.getByText("drop unmerged work").click();
  await refreshed(page, "task-state");
  await here.getByRole("button", { name: "Preview stop" }).click();
  await expect.poll(() => posts, { message: "a form posted for the task of another tab" }).toEqual(["/tasks/" + b + "/stop/preview"]);
  await expect(outcome).toContainText(b + " would stop");
  await expect(here.getByRole("checkbox", { name: "drop unmerged work" })).toBeChecked();
  await expect(here.locator("form.stop-form")).toHaveCount(1);
  await expect(other.locator("form.stop-form")).toHaveCount(1);
  await expect(other.locator("form.stop-form")).toHaveAttribute("hx-post", "/tasks/" + a + "/stop/preview");

  // The send field offers the seats of its own task.
  const offered = await here.getByRole("combobox", { name: /^To/ }).evaluate((el) => [...el.list.options].map((o) => o.value));
  expect(offered).toContain(b + "/soldier-1");
  expect(offered.filter((x) => x.startsWith(a))).toEqual([]);
  await here.getByRole("combobox", { name: /^To/ }).fill(b + "/soldier-1");
  await here.getByLabel(/^Text/).fill("to b alone");
  await here.getByRole("button", { name: "Send", exact: true }).click();
  await expect(here.locator("[id$=__send-outcome]")).toContainText("Sent to " + b);
  await expect(other.locator("[id$=__send-outcome]")).toBeEmpty();

  await here.locator(".msg").filter({ hasText: "handed in" }).first().getByRole("button", { name: "Ack" }).click();
  await expect(here.locator("[id$=__inbox-outcome]")).toContainText("Acked 1 message");
  await expect(other.locator("[id$=__inbox-outcome]")).toBeEmpty();
  expect(rig.task(a).unacked).toBeGreaterThan(0);

  await here.getByRole("button", { name: "Open a review round" }).click();
  await expect(outcome).toContainText("Round 1 opened", { timeout: 60_000 });
  const reason = here.getByLabel("Why the FAIL does not hold");
  await reason.fill("it holds enough", { timeout: 90_000 });
  await reason.evaluate((el) => el.setSelectionRange(3, 5));
  await refreshed(page, "task-state");
  await expect(reason).toHaveValue("it holds enough");
  await expect(reason).toBeFocused();
  expect(await reason.evaluate((el) => [el.selectionStart, el.selectionEnd])).toEqual([3, 5]);
  await here.getByRole("button", { name: "Dismiss FAIL" }).click();
  await expect(outcome).toContainText("FAIL dismissed");
  expect(rig.json("ls", a).tasks[0].rounds).toEqual([]);

  await here.getByRole("button", { name: "Preview stop" }).click();
  await expect(outcome).toContainText(b + " would stop");
  await expect(other.locator("[id$=__outcome]").first()).toBeEmpty();
  await here.getByRole("button", { name: "Stop " + b }).click();
  await expect(outcome).toContainText(b + " stopped", { timeout: 60_000 });
  expect(rig.task(a), "the stop of one tab stopped the other's task").toBeTruthy();
  expect(posts.filter((p) => p.startsWith("/tasks/" + a))).toEqual([]);
  expect(await kept.same()).toBe(true);

  // One task's page twice: its stopped run beside the live run that took its id.
  rig.munsu("start", b, "--project", "app", "--layout", "webloop", "-m", "Wait.");
  await expect(here.locator("[id$=__task-state]")).toHaveAttribute("data-live", "", { timeout: 20_000 });
  // The live row comes in above the stopped ones, so it is waited for before one of them is clicked.
  await expect(row(page, b)).toBeVisible({ timeout: 20_000 });
  await expect(row(page, b, "soldier-1")).toBeVisible({ timeout: 20_000 });
  await page.getByRole("treeitem", { name: "stopped tasks of app" }).click();
  await page.getByRole("treeitem", { name: new RegExp("^tabs\\.b, stopped") }).first().click();
  await expect(page).toHaveURL(/\/tasks\/tabs\.b\?uuid=/);
  await expect(here.locator("[id$=__task-state]")).toContainText("read-only");
  await expect(here.locator("form.stop-form")).toHaveCount(0);
  await row(page, b).click();
  await expect(here.locator("form.stop-form")).toHaveCount(1);
  await here.getByRole("button", { name: "Preview stop" }).click();
  await expect(outcome).toContainText(b + " would stop");
  await expect(page.locator(".tab-body[hidden]").filter({ hasText: "read-only" }).locator("[id$=__outcome]").first()).toBeEmpty();
  rig.munsu("stop", b, "--discard");
  rig.munsu("stop", a, "--discard");
});

// The task's own section may show a new start of the id before the tree does. The page is loaded once
// for it, before its forms can be used, so the tree's news takes no answer away.
test("an answer stays when the tree learns of the new run after the page", async ({ page, rig }) => {
  const id = "tabs.again", here = page.locator(".tab-body:not([hidden])"), outcome = here.locator("[id$=__outcome]").first();
  const start = () => rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  start();
  rig.munsu("stop", id, "--discard");
  await openHome(page, rig);
  let release, loads = 0;
  const held = new Promise((r) => (release = r));
  await page.route("**/ui/events", async (route) => { await held; await route.continue(); });
  await page.goto(rig.base + "/tasks/" + id);
  await expect(here.locator("[id$=__task-state]")).toContainText("read-only");
  start();
  page.on("request", (r) => { if (new URL(r.url()).pathname === "/tasks/" + id && !r.headers()["hx-request"]) loads++; });
  await page.evaluate(() => window.htmx.trigger(document.body, "journal"));
  await here.getByRole("button", { name: "Preview stop" }).click();
  await expect(outcome).toContainText(id + " would stop");
  release();
  await expect(row(page, id)).toBeVisible();
  await refreshed(page, "task-state");
  await expect(outcome).toContainText(id + " would stop");
  expect(loads, "loads of the page for one new run").toBe(1);

  // A page cut off on its way says so, and the next new run still loads. Both the page's refresh and
  // the tree load it for a new run, so each load is cut until "Try again" is pressed.
  for (const cut of [true, false]) {
    rig.munsu("stop", id, "--discard");
    await expect(here.locator("[id$=__task-state]")).toContainText("read-only");
    if (cut) await page.evaluate((path) => {
      const text = Response.prototype.text;
      Response.prototype.text = function () {
        return new URL(this.url).pathname === path ? Promise.reject(new TypeError("network error")) : text.call(this);
      };
      document.addEventListener("click", (e) => { if (e.target.closest("button")?.textContent === "Try again") Response.prototype.text = text; }, true);
    }, "/tasks/" + id);
    start();
    if (cut) await here.getByRole("button", { name: "Try again" }).click();
    await expect(here.getByRole("button", { name: "Preview stop" })).toBeVisible();
  }
  rig.munsu("stop", id, "--discard");
});

// A start that fails takes its directory back, and the tree never changes: the tab asks again.
test("an agent's tab opened while a start has the id shows the stopped run once it failed", async ({ page, rig }) => {
  const id = "tabs.failed";
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  rig.munsu("stop", id, "--discard");
  await openHome(page, rig);
  let asked = 0;
  await page.route("**/ui/runs/" + id, (route) => (asked++ < 2 ? route.fulfill({ status: 204 }) : route.continue()));
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  await expect(page.locator(".tab-body:not([hidden])").getByRole("group", { name: "View" })).toBeVisible();
});

// A link clicked before the tree lists a new run keeps the run's uuid in its address. Once the tree
// says the run is live, the tab drops it, so the tree's own way to that page finds the same tab.
test("a tab opened before the tree knew its run drops the uuid once it does", async ({ page, rig }) => {
  const id = "tabs.unpin", address = rig.base + "/tasks/" + id + "/seats/soldier-1";
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  let release;
  const held = new Promise((r) => (release = r));
  await page.route("**/ui/events", async (route) => { await held; await route.continue(); });
  await page.goto(rig.base + "/tasks/" + id);
  await page.locator('[data-seat="soldier-1"]').getByRole("link", { name: "Inspect" }).click();
  await expect(page).toHaveURL(new RegExp("/seats/soldier-1\\?uuid="));
  const typed = page.locator(".tab-body:not([hidden])").getByRole("textbox").first();
  await typed.fill("typed before the tree");
  const steps = await page.evaluate(() => history.length), tabs = await page.getByRole("tab").count();
  release();
  await expect(page).toHaveURL(address);
  expect(await page.evaluate(() => history.length), "a new history step").toBe(steps);
  // The page is the one it was, not loaded again.
  await expect(typed).toHaveValue("typed before the tree");
  await page.getByRole("treeitem", { name: "soldier-1 of " + id + ", " }).hover();
  await page.getByRole("button", { name: "Actions of soldier-1" }).click();
  await page.getByRole("menuitem", { name: "Details, rewind and fork" }).click();
  await expect(page).toHaveURL(address);
  await expect(page.getByRole("tab")).toHaveCount(tabs);
  rig.munsu("stop", id, "--discard");
});

// A stop ends an open page's journal and inbox, and a new start of the id is another run: the page
// goes on with that one by itself.
test("an open task page and inbox go on with a new run of the same id", async ({ page, rig }) => {
  const id = "tabs.again", start = () => rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  const inbox = tab(page).locator("[id$=__inbox]"), journal = tab(page).locator("[id$=__journal]");
  for (const address of ["/tasks/" + id, "/tasks/" + id + "/inbox"]) {
    start();
    const old = rig.json("inspect", id + "/soldier-1").uuid;
    await page.goto(rig.base + address);
    const whole = await page.evaluate(() => (window.opened = Math.random()));
    await expect(inbox).toContainText("Messages to the lead");
    if (!address.endsWith("inbox")) await expect(journal.locator("[data-status]")).toHaveText("live");
    rig.munsu("stop", id, "--discard");
    await expect(inbox).toContainText("takes no more mail", { timeout: 15_000 });
    await expect(tab(page).locator("form[action='/send'], form[hx-post='/send']")).toHaveCount(0);

    start();
    const uuid = rig.json("inspect", id + "/soldier-1").uuid;
    expect(uuid).not.toBe(old);
    await expect(inbox).not.toContainText("takes no more mail", { timeout: 15_000 });
    await expect(tab(page).locator("form[action='/send'], form[hx-post='/send']")).toHaveCount(1);
    if (!address.endsWith("inbox")) {
      await expect(journal).toHaveAttribute("data-events", new RegExp("uuid=" + uuid));
      await expect(journal.locator("[data-status]")).toHaveText("live");
      await expect(journal.locator("li").first()).toBeVisible();
    }
    expect(await page.evaluate(() => window.opened), "the window was loaded again").toBe(whole);
    rig.munsu("stop", id, "--discard");
  }
});

test("seats, hidden and closed tabs keep apart", async ({ page, rig }) => {
  const [a, b] = ["seats.a", "seats.b"];
  for (const id of [a, b]) rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", "turns\nWait.");
  const seat = (id) => rig.json("inspect", id + "/soldier-1");
  await openHome(page, rig);
  for (const id of [a, b]) {
    await row(page, id, "soldier-1").focus();
    await page.keyboard.press("Shift+F10");
    await page.getByRole("menuitem", { name: "Details, rewind and fork" }).click();
    await expect(tab(page).locator("[id$=__seat-state]")).toContainText(seat(id).uuid);
  }
  const here = tab(page), outcome = here.locator("[id$=__outcome]").first(), name = here.getByLabel("New task id");
  await name.fill("half-typed");
  await name.evaluate((el) => el.setSelectionRange(4, 4));
  await refreshed(page, "seat-state");
  await expect(name).toHaveValue("half-typed");
  await expect(name).toBeFocused();
  expect(await name.evaluate((el) => el.selectionStart)).toBe(4);
  await here.getByRole("button", { name: "Put on hold" }).click();
  await expect(outcome).toContainText(b + "/soldier-1 is on hold");
  expect([seat(a).hold, seat(b).hold]).toEqual([false, true]);
  await here.getByText("end generation 1").click();
  await here.getByRole("button", { name: "Restart" }).click();
  await expect(outcome).toContainText("restarted", { timeout: 60_000 });
  expect([seat(a).gen, seat(b).gen]).toEqual([1, 2]);

  // Only the tab on screen refreshes, and a closed one never does.
  const asked = [];
  page.on("request", (r) => { if (r.url().includes("/seats/")) asked.push(new URL(r.url()).pathname); });
  await page.waitForTimeout(11_000);
  expect(asked.filter((p) => p.startsWith("/tasks/" + a))).toEqual([]);
  expect(asked.filter((p) => p.startsWith("/tasks/" + b)).length).toBeGreaterThan(0);
  await page.getByRole("tab", { selected: true }).press("Delete");
  await expect(here.locator("[id$=__seat-state]")).toContainText(seat(a).uuid);
  asked.length = 0;
  await page.waitForTimeout(11_000);
  expect(asked.filter((p) => p.startsWith("/tasks/" + b))).toEqual([]);
  expect(asked.filter((p) => p.startsWith("/tasks/" + a)).length).toBeGreaterThan(0);
  for (const id of [a, b]) rig.munsu("stop", id, "--discard");
});

test("a refused draft shows in the editor that sent it", async ({ page, rig, allowed }) => {
  const dir = path.join(rig.munsuHome, "formulas");
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(dir, "twice.yaml"), "name: twice\nsteps:\n  - {id: one, brief: \"\\n\\nTwo lines down.\"}\n", { mode: 0o600 });
  await openHome(page, rig);
  await page.getByRole("navigation", { name: "Workbench" }).getByRole("button", { name: "Workflows" }).click();
  await tab(page).getByRole("link", { name: "New workflow" }).click();
  await expect(tab(page).locator("[id$=__wf-name]")).toBeVisible();
  await page.getByRole("tab", { name: "Workflows" }).click();
  await tab(page).getByRole("link", { name: "Edit twice" }).click();
  const text = tab(page).locator("[id$=__step-brief]");
  await expect(text).toHaveValue("\n\nTwo lines down.");
  // A swap changes no value, a first newline included.
  const drawn = await tab(page).locator("[id$=__editor]").elementHandle();
  await tab(page).locator("[id$=__apply]").click();
  await page.waitForFunction((x) => !x.isConnected, drawn);
  await expect(text).toHaveValue("\n\nTwo lines down.");
  allowed.push(/status of 400 .*\/workflows\/editor\)$/);
  await tab(page).locator('input[name="draft"]').evaluate((el) => { el.value = "{"; });
  await tab(page).locator("[id$=__apply]").click();
  await expect(tab(page).locator("[id$=__editor-outcome]")).toContainText("draft did not read");
  await expect(page.locator(".tab-body[hidden] [id$=__editor-outcome]")).toBeEmpty();
});

test("a closed tab ignores the answer to its own form", async ({ page, rig }) => {
  const [a, b] = ["closed.a", "closed.b"];
  for (const id of [a, b]) rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", "Wait.");
  const held = (id) => rig.json("inspect", id + "/soldier-1").hold;
  await openHome(page, rig);
  const posts = [];
  page.on("request", (r) => { if (r.method() === "POST" && !r.url().includes("/ui/")) posts.push(new URL(r.url()).pathname); });
  // closeEarly clicks button in the tab on screen, closes that tab while serve's answer is held,
  // then lets the answer go.
  const closeEarly = async (path, button) => {
    const late = Promise.withResolvers();
    await page.route("**" + path, async (route) => {
      const response = await route.fetch();
      late.resolve(() => route.fulfill({ response }));
    });
    await tab(page).getByRole("button", { name: button }).click();
    const answer = await late.promise;
    await page.getByRole("tab", { selected: true }).press("Delete");
    await expect(tab(page).locator("[id$=__task-state]")).toContainText(a);
    const got = page.waitForResponse((r) => new URL(r.url()).pathname === path);
    await answer();
    await (await got).finished();
    await page.waitForTimeout(500);
    await expect(tab(page).locator("[id$=__outcome]").first()).toBeEmpty();
    expect(posts.splice(0)).toEqual([path]);
  };

  await row(page, a).click();
  await expect(tab(page).locator("[id$=__task-state]")).toContainText(a);
  await row(page, b, "soldier-1").focus();
  await page.keyboard.press("Shift+F10");
  await page.getByRole("menuitem", { name: "Details, rewind and fork" }).click();
  await expect(tab(page).locator("[id$=__seat-state]")).toBeVisible();
  await closeEarly("/tasks/" + b + "/seats/soldier-1/hold", "Put on hold");
  expect([held(a), held(b)]).toEqual([false, true]);
  // The rest of the workspace learns of it.
  await expect(row(page, b)).toHaveAccessibleName(/soldier-1 is on hold/, { timeout: 15_000 });

  await row(page, b).click();
  await expect(tab(page).locator("[id$=__task-state]")).toContainText(b);
  await closeEarly("/tasks/" + b + "/stop/preview", "Preview stop");
  for (const id of [a, b]) {
    expect(rig.task(id), id + " is still live").toBeTruthy();
    rig.munsu("stop", id, "--discard");
  }
});

test("a list refreshes after an action whose button a refresh replaced", async ({ page, rig }) => {
  test.setTimeout(60_000);
  await openHome(page, rig);
  await page.goto(rig.base + "/schedules");
  const form = page.locator("summary").filter({ hasText: "Add a schedule" });
  if (await form.evaluate((el) => !el.parentElement.open)) await form.click();
  await page.getByLabel("Name", { exact: true }).fill("late");
  await page.getByLabel("Cron").fill("0 9 1 jan *");
  await page.getByRole("combobox", { name: "Project", exact: true }).selectOption("app");
  await page.getByLabel("Brief").fill("Wait.");
  await page.getByRole("button", { name: "Add schedule" }).click();
  const row = page.locator('[data-schedule="late"]');
  // serve pauses it at once, but its answer comes only after the list's own poll drew it again.
  const late = Promise.withResolvers();
  await page.route("**/schedules/late/pause", async (route) => {
    const response = await route.fetch();
    late.resolve(() => route.fulfill({ response }));
  });
  await row.getByRole("button", { name: "Pause" }).click();
  const answer = await late.promise;
  await expect(row.locator(".pill")).toHaveText("paused");
  // The next poll is 5 seconds away, so a refresh before that is the answer's.
  const again = page.waitForRequest((r) => r.method() === "GET" && new URL(r.url()).pathname === "/schedules", { timeout: 2_500 });
  await Promise.all([again, answer()]);
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Paused late");
  await row.getByRole("button", { name: "Remove" }).click();
  await page.getByRole("button", { name: "Confirm removal" }).click();
  await expect(row).toHaveCount(0);
});

test("a form acts in its tab from the moment it is drawn", async ({ page, rig }) => {
  test.setTimeout(60_000);
  await openHome(page, rig);
  await page.goto(rig.base + "/schedules");
  const form = page.locator("summary").filter({ hasText: "Add a schedule" });
  if (await form.evaluate((el) => !el.parentElement.open)) await form.click();
  await page.getByLabel("Name", { exact: true }).fill("soon");
  await page.getByLabel("Cron").fill("0 9 1 jan *");
  await page.getByRole("combobox", { name: "Project", exact: true }).selectOption("app");
  await page.getByLabel("Brief").fill("Wait.");
  const kept = await mark(page);
  // Clicks Pause in the same task as the swap that draws it, sooner than any person could.
  await page.evaluate(() => new MutationObserver((_, seen) => {
    const pause = [...document.querySelectorAll('[data-schedule="soon"] button')].find((b) => b.textContent === "Pause");
    if (!pause) return;
    seen.disconnect();
    pause.click();
  }).observe(document.body, { childList: true, subtree: true }));
  await page.getByRole("button", { name: "Add schedule" }).click();
  const row = page.locator('[data-schedule="soon"]');
  await expect(row.locator(".pill")).toHaveText("paused", { timeout: 10_000 });
  expect(await kept.same(), "the form was posted without htmx, which left the workspace").toBe(true);
  await row.getByRole("button", { name: "Remove" }).click();
  await page.getByRole("button", { name: "Confirm removal" }).click();
  await expect(row).toHaveCount(0);
});

for (const [what, answer] of [["ended", { status: 401, headers: { "HX-Redirect": "/elsewhere" } }], ["changed", { status: 200, headers: { "X-Munsu-Principal": "another", "HX-Redirect": "/elsewhere" } }]]) {
  test("a principal that " + what + " is seen though the asking part is gone", async ({ page, rig, allowed }) => {
    allowed.push(/status of 401 /);
    await openHome(page, rig);
    await expect(tab(page).locator("[id$=__home]")).toBeVisible();
    const kept = await mark(page), left = [];
    page.on("framenavigated", (f) => left.push(new URL(f.url()).pathname));
    await page.evaluate(() => sessionStorage.setItem("munsu.draft.x", "unsent"));
    const asked = Promise.withResolvers();
    await page.route(rig.base + "/tasks", (route) => (route.request().headers()["hx-request"] ? asked.resolve(route) : route.continue()));
    const route = await asked.promise;
    await page.evaluate(() => document.querySelector("[id$=__home]").remove());
    await route.fulfill({ contentType: "text/html", body: "<p>not for this window</p>", ...answer });
    // One without a sign-in goes to the start, another's window loads anew where it is.
    await expect.poll(() => left[0]).toBe(what === "ended" ? "/" : "/tasks");
    await page.waitForLoadState();
    expect(await kept.same()).toBe(false);
    expect(left).not.toContain("/elsewhere");
    expect(await page.evaluate(() => sessionStorage.getItem("munsu.draft.x"))).toBe(null);
  });
}
