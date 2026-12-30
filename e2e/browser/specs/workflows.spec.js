// A formula run and decided in the browser at each viewport: the list counts
// the decision it awaits, the run page shows the graph and its seat's hand-in; a decision whose
// binding moved is refused, the bound one asks for its confirmation, which approves, and the
// approved branch launches.
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, mark, checkView } from "../fixtures.js";
import { openPage, tab } from "../workspace.js";

const formulaYAML = `name: wfweb
vars: {topic: {}}
steps:
  - id: build
    layout: webloop
    brief: "soldier: echo wf > wf.txt && git add wf.txt && git commit -qm wf && munsu done -m wf"
  - {id: go, kind: approval, of: build}
  - {id: ship, needs: [go], when: {step: go, outcome: approved}, layout: webloop, brief: "Wait for \${topic}."}
  - {id: shipped, kind: approval, of: ship}
`;

test("a workflow run awaits the lead, who approves it", async ({ page, rig, allowed }, info) => {
  fs.mkdirSync(path.join(rig.munsuHome, "formulas"), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(rig.munsuHome, "formulas", "wfweb.yaml"), formulaYAML, { mode: 0o600 });
  await openHome(page, rig);
  await page.goto(rig.base + "/workflows");
  await page.getByRole("link", { name: "Run wfweb" }).click();
  await page.getByLabel("topic").fill("shipping");
  await page.getByRole("combobox", { name: "Project", exact: true }).selectOption("app");
  // The chip of an approval is as wide as its words, beside the step's kind.
  const waits = tab(page).getByText("waits for your decision").first();
  expect(await waits.evaluate((e) => {
    const words = document.createRange();
    words.selectNodeContents(e);
    const box = e.getBoundingClientRect(), kind = e.previousElementSibling.getBoundingClientRect();
    return [Math.round(box.width - words.getBoundingClientRect().width) < 20, Math.abs(box.top + box.bottom - kind.top - kind.bottom) < 4];
  }), "a chip its words' width, on its kind's line").toEqual([true, true]);
  await checkView(page, info, "workflow-form");
  const run = { id: await page.locator('input[name="id"]').inputValue() };
  await page.getByRole("button", { name: "Run workflow" }).click();
  await page.getByRole("link", { name: "Open run" }).click();
  await expect(page).toHaveURL(rig.base + "/workflows/" + run.id);
  const status = () => rig.json("formula", "status", run.id);
  await rig.waitFor("the build hand-in", 90_000, () => status().steps[1].sha);
  const build = status().steps[0].task;

  expect(status().steps[2].brief).toBe("Wait for shipping.");
  await page.goto(rig.base + "/workflows");
  const row = page.locator(`[data-workflow="${run.id}"]`);
  await expect(row).toContainText("awaiting you");
  await checkView(page, info, "workflows");
  await row.getByRole("link", { name: "wfweb" }).click();
  await expect(page).toHaveURL(rig.base + "/workflows/" + run.id);
  await expect(page.locator('[data-step="go"]')).toHaveAttribute("data-state", "running");
  await expect(page.locator('[data-step="ship"]')).toHaveAttribute("data-state", "waiting");
  // The diagram's box holds what it says of the awaiting step, uncut.
  expect(await page.locator('[data-box="go"] .dg-sub').evaluate((e) => [e.textContent, e.scrollWidth - e.clientWidth])).toEqual(["approval · awaiting you", 0]);
  await expect(page.locator('[data-need="build"]').getByRole("link")).toHaveAttribute("href", "/tasks/" + build + "/inbox");
  const { sha } = status().steps[1];
  // A hand-in opens its task with the changes panel at it.
  await page.locator('[data-step="build"]').getByRole("link", { name: "Changes of build" }).click();
  await expect(page).toHaveURL((u) => u.pathname === "/tasks/" + build);
  await expect(page.locator(info.project.name === "phone" ? "#sheet" : "#panel")).toContainText(sha.slice(0, 7));
  await page.goBack();
  await expect(page).toHaveURL(rig.base + "/workflows/" + run.id);
  const decision = page.locator('[data-decision="go"]');
  await expect(decision).toContainText(build);
  // An agent's words and links share a line, and a step's rows stand evenly, with a link or without.
  const built = page.locator('[data-step="build"]');
  await expect(built.getByRole("link", { name: "Conversation of soldier-1" })).toBeVisible();
  const [middles, gaps] = await built.evaluate((step) => {
    const box = (n) => { const r = document.createRange(); r.selectNodeContents(n); return r.getBoundingClientRect(); };
    const agent = [...step.querySelector("[data-agent]").children].map(box);
    const rows = [];
    for (const t of [...step.querySelectorAll(".task-id, dd, .links > *")].map(box)) if (t.top > (rows.at(-1)?.bottom ?? -1e9)) rows.push(t);
    return [agent.map((r) => (r.top + r.bottom) / 2), rows.slice(1).map((r, i) => r.top - rows[i].bottom)];
  });
  expect(Math.max(...middles) - Math.min(...middles), "an agent's line").toBeLessThan(2);
  // The step's changes stand on that line wherever it has the room for them.
  const [fits, beside] = await built.evaluate((step) => {
    const of = (name) => step.querySelector('[aria-label="' + name + '"]').getBoundingClientRect(), last = of("Terminal of soldier-1"), box = of("Changes of build");
    return [step.getBoundingClientRect().right - last.right >= 16 + box.width, Math.abs(box.top + box.bottom - last.top - last.bottom) < 4];
  });
  expect(beside, "the changes are on the agent's line: " + fits).toBe(fits);
  expect(Math.max(...gaps) - Math.min(...gaps), "gaps between a step's rows: " + gaps).toBeLessThan(13);
  await checkView(page, info, "workflow-run");

  // A confirmation whose revision moved since the page showed it is refused in place, and the
  // page stays as it was.
  const kept = await mark(page);
  allowed.push(/status of 409 .*\/decide\)$/);
  // In one step: the poll renders the form again, with its own revision.
  await decision.getByRole("button", { name: /^Approve/ }).evaluate((b) => {
    b.form.querySelector('[name="revision"]').value = "7";
    b.form.requestSubmit(b);
  });
  await expect(tab(page).locator("[id$=__outcome] .outcome-refused")).toContainText("revision 0, not 7");
  await checkView(page, info, "workflow-refused");

  // The bound decision, rendered again by the poll, asks for its confirmation, which approves;
  // the approved branch launches.
  await expect(decision.locator('[name="revision"]').first()).toHaveValue("0", { timeout: 10_000 });
  await decision.getByRole("button", { name: /^Approve/ }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Approve go?");
  // The focus is on the block, not its button: Enter again confirms nothing, one Tab reaches it.
  const confirms = [];
  page.on("request", (r) => { if (r.method() === "POST" && r.url().endsWith("/confirm")) confirms.push(r.url()); });
  await expect(tab(page).locator("[id$=__outcome] .outcome")).toBeFocused();
  await page.keyboard.press("Enter");
  await page.keyboard.press("Tab");
  await expect(tab(page).locator("[id$=__outcome]").getByRole("button", { name: /^Confirm: Approve/ })).toBeFocused();
  expect(confirms).toEqual([]);
  expect(status().steps[1].attempts ?? [], "a request decided").toHaveLength(0);
  await page.keyboard.press("Enter");
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Approved go");
  await expect(page.locator('[data-step="go"]')).toHaveAttribute("data-outcome", "approved", { timeout: 10_000 });
  await expect(page.getByText("No step awaits a decision.")).toBeVisible();
  await expect(page.locator('[data-step="ship"]')).not.toHaveAttribute("data-state", "waiting", { timeout: 60_000 });
  expect(await kept.same(), "the run page reloaded").toBe(true);
  await checkView(page, info, "workflow-approved");

  // A live step says who works on it and for how long, and leads to its tabs.
  const live = page.locator('[data-step="ship"]');
  await expect(live.locator("[data-took]")).toHaveText(/^(<1|\d+)m$/, { timeout: 60_000 });
  await expect(page.locator('[data-box="ship"] .dg-run')).toHaveText(/^\S+ · (<1|\d+)m$/);
  expect(await page.locator('[data-box="ship"]').evaluate((e) => e.scrollHeight - e.clientHeight), "the box cuts its text").toBeLessThanOrEqual(0);
  await expect(live.getByRole("link", { name: "Changes of ship" }), "it has no hand-in").toHaveCount(0);
  // The approved step is merged into the run's branch and stopped before the next one starts.
  await expect(page.locator('[data-step="build"]')).toHaveAttribute("data-state", "done");
  expect(rig.task(build), "the merged step's task still runs").toBeFalsy();
  await page.emulateMedia({ colorScheme: "dark" });
  await checkView(page, info, "workflow-live-dark");
  await page.emulateMedia({ colorScheme: "light" });
  const { task } = status().steps[2];
  for (const [link, path] of [["Conversation of soldier-1", task + "/seats/soldier-1/chat"], ["Terminal of soldier-1", task + "/seats/soldier-1/terminal"]]) {
    await live.getByRole("link", { name: link }).click();
    await expect(page).toHaveURL((u) => u.pathname === "/tasks/" + path);
    await page.goBack();
    await expect(page).toHaveURL(rig.base + "/workflows/" + run.id);
  }

  const ship = status().steps[2].task;
  for (const id of [build, ship]) {
    if (id && rig.task(id)) rig.munsu("stop", id, "--discard");
  }
});

test("a settled run awaits the one approval of its result", async ({ page, rig }, info) => {
  fs.mkdirSync(path.join(rig.munsuHome, "formulas"), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(rig.munsuHome, "formulas", "wfresult.yaml"), formulaYAML.replace("wfweb", "wfresult").replace(/  - \{id: ship,[^]*$/, ""), { mode: 0o600 });
  const run = rig.json("formula", "run", "wfresult", "--project", "app", "--var", "topic=x");
  const status = () => rig.json("formula", "status", run.id);
  await rig.waitFor("the build hand-in", 90_000, () => status().steps[1].sha);
  const go = status().steps[1];
  const ask = rig.json("formula", "approve", run.id, "go", "--task", go.task, "--sha", go.sha, "--revision", "0");
  rig.munsu("formula", "confirm", run.id, "go", "--request", ask.id);
  await openHome(page, rig);
  await page.goto(rig.base + "/workflows/" + run.id);
  // Once every step settled the run's result awaits the one approval, below what to know of it.
  const result = tab(page).locator("[id$=__result]");
  await expect(result).toBeVisible({ timeout: 60_000 });
  await expect(page.locator("[data-run-state]")).toHaveText("awaiting you");
  const { head } = status();
  await checkView(page, info, "workflow-result");
  // The overview lists it among what waits on the Human, and leads there.
  await openPage(page, info, "Overview");
  if (info.project.name === "desktop") {
    // So does the navigation, by itself.
    await page.getByRole("group", { name: "Waiting on you" }).getByRole("button", { name: /^Result of wfresult/ }).click();
    await expect(page).toHaveURL((u) => u.pathname === "/workflows/" + run.id);
    await openPage(page, info, "Overview");
  }
  const waits = tab(page).locator(`[data-need="${run.id}"]`);
  await expect(waits).toContainText("the run's result awaits your approval");
  // No comma of the unread mail begins a line, however wide the note is.
  // The note is found and measured in one step, since the page may draw itself anew between two.
  expect(await page.evaluate(() => {
    const p = [...document.querySelectorAll("[data-stopped-mail]")].find((e) => e.getClientRects().length);
    const commas = [], walk = document.createTreeWalker(p, NodeFilter.SHOW_TEXT), first = [];
    for (let t; (t = walk.nextNode());) if (t.data.trim() === ",") commas.push(t);
    for (let w = 160; w <= 360; w += 5) {
      p.style.width = w + "px";
      for (const t of commas) {
        const r = document.createRange();
        r.setStart(t, t.data.indexOf(","));
        r.setEnd(t, t.data.indexOf(",") + 1);
        if (r.getBoundingClientRect().left - p.getBoundingClientRect().left < 14) first.push(w);
      }
    }
    p.style.width = "";
    return first;
  })).toEqual([]);
  await checkView(page, info, "overview-result");
  await waits.getByRole("link").click();
  await expect(page).toHaveURL((u) => u.pathname === "/workflows/" + run.id);
  await page.emulateMedia({ colorScheme: "dark" });
  expect(await page.locator('[data-box="go"] .dg-sub').evaluate((e) => [e.textContent, e.scrollWidth - e.clientWidth, e.scrollHeight - e.clientHeight])).toEqual(["approval · done approved", 0, 0]);
  await checkView(page, info, "workflow-result-dark");
  await page.emulateMedia({ colorScheme: "light" });
  await result.getByRole("link", { name: "Changes of the run" }).click();
  await expect(page).toHaveURL(rig.base + "/workflows/changes/" + run.id);
  await tab(page).locator(".rows a").first().click();
  await expect(tab(page).locator("[data-diff] pre")).toContainText("+");
  await checkView(page, info, "workflow-changes");
  await page.goto(rig.base + "/workflows/" + run.id);
  await result.getByRole("button", { name: "Approve result " + head.slice(0, 7) }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Result approved");
  await expect(result.locator("[data-merge-command]")).toContainText("merge --no-ff " + head, { timeout: 10_000 });
  await expect(page.locator('[data-need="result"]')).toHaveCount(0);
  expect(status().approved.sha).toBe(head);
  await checkView(page, info, "workflow-result-approved");
});

test("a failed workflow step can be retried twice on one page", async ({ page, rig }, info) => {
  const formulas = path.join(rig.munsuHome, "formulas");
  fs.mkdirSync(formulas, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(formulas, "retryweb.yaml"), `name: retryweb
steps:
  - {id: build, brief: Wait.}
  - {id: test, needs: [build], brief: Wait for build.}
  - {id: built, kind: approval, of: build}
  - {id: tested, kind: approval, of: test}
`, { mode: 0o600 });
  const run = rig.json("formula", "run", "retryweb", "--project", "app");
  const build = run.steps[0].task;
  const step = () => rig.json("formula", "status", run.id).steps[1];
  const queued = (id) => rig.json("queue").find((job) => job.id === id);
  await rig.waitFor("the first task to be live", 30_000, () => rig.task(build));
  await openHome(page, rig);
  // A step the queue holds is named as a started one is, and says what it waits for.
  await expect(page.getByRole(info.project.name === "phone" ? "button" : "treeitem", { name: /^retryweb · test \(\w{6}\), waits: / })).toBeVisible();
  await page.goto(rig.base + "/workflows/" + run.id);
  const kept = await mark(page);
  const row = page.locator('[data-step="test"]');
  const outcome = tab(page).locator("[id$=__outcome]");
  let previous;
  for (const attempt of [2, 3]) {
    const waiting = step().task;
    expect(queued(waiting)?.after).toContain(build);
    rig.munsu("queue", "cancel", waiting);
    await expect(row).toHaveAttribute("data-state", "failed", { timeout: 10_000 });
    await row.getByRole("button", { name: "Retry test" }).click();
    if (previous) await page.waitForFunction((el) => !el.isConnected, previous);
    await expect(outcome).toContainText("Retry queued");
    previous = await outcome.locator(".outcome").elementHandle();
    await expect(row).toHaveAttribute("data-state", "pending", { timeout: 10_000 });
    expect(step().attempts).toHaveLength(attempt);
    expect(step().task).not.toBe(waiting);
  }
  expect(await kept.same(), "Retry reloaded the run page").toBe(true);
  await checkView(page, info, "workflow-retried");
  rig.munsu("queue", "cancel", step().task);
  rig.munsu("stop", build, "--discard");
});

test("a step whose provider refused it needs you until its seat is restarted", async ({ page, rig }, info) => {
  const formulas = path.join(rig.munsuHome, "formulas");
  fs.mkdirSync(formulas, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(rig.munsuHome, "layouts", "webhl.yaml"), `name: webhl
roles:
  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}
`, { mode: 0o600 });
  fs.writeFileSync(path.join(formulas, "limitweb.yaml"), `name: limitweb
steps:
  - id: build
    layout: webhl
    brief: 'soldier: if [ -e "$FAKE_DIR/limit" ]; then rm "$FAKE_DIR/limit"; echo l > l.txt; git add l.txt; git commit -qm l; munsu done -m l; else echo "over the limit" > "$FAKE_DIR/limit"; fi'
`, { mode: 0o600 });
  rig.munsu("harness", "verify", "fake", "--project", "app", "--layout", "webhl", "--headless");
  const run = rig.json("formula", "run", "limitweb", "--project", "app");
  const build = run.steps[0].task;
  await openHome(page, rig);
  await page.goto(rig.base + "/workflows/" + run.id);
  const row = page.locator('[data-step="build"]');
  await expect(row).toHaveAttribute("data-state", "held", { timeout: 60_000 });
  await expect(row.locator(".pill").first()).toHaveText("needs you");
  await expect(row.getByRole("button", { name: "Retry build" })).toHaveCount(0);
  const need = page.locator('[data-need="build"]');
  await expect(need).toContainText("wait until it ends");
  await expect(need).toContainText("munsu restart " + build + "/soldier-1");
  await checkView(page, info, "workflow-held");
  await page.emulateMedia({ colorScheme: "dark" });
  await checkView(page, info, "workflow-held-dark");
  await page.emulateMedia({ colorScheme: "light" });
  rig.munsu("restart", build + "/soldier-1");
  await expect(row).toHaveAttribute("data-state", "done", { timeout: 60_000 });
  await expect(need).toHaveCount(0);
  // Its result would wait on the Human in every later spec.
  const status = () => rig.json("formula", "status", run.id);
  await rig.waitFor("the run's result", 30_000, () => status().state === "awaiting");
  rig.munsu("formula", "accept", run.id, "--sha", status().head);
});

test("a hand-in munsu repairs needs nobody until its repairs are used up", async ({ page, rig }, info) => {
  const formulas = path.join(rig.munsuHome, "formulas");
  fs.mkdirSync(formulas, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(rig.munsuHome, "layouts", "webfix.yaml"), `name: webfix
review_on_demand: true
roles:
  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}
`, { mode: 0o600 });
  // The second run, which is the repair, waits for the test's word and hands in no better.
  const word = path.join(rig.root, "fixweb." + info.project.name);
  fs.writeFileSync(path.join(formulas, "fixweb.yaml"), `name: fixweb
steps:
  - id: build
    layout: webfix
    repair: 1
    brief: 'soldier: if [ -e README ]; then git rm -q README; else until [ -e ${word} ]; do sleep 0.2; done; echo x > x.txt; git add x.txt; fi; git commit -qm x; munsu done -m x'
  - {id: ci, kind: check, of: build, trigger: true}
  - {id: go, kind: approval, of: build, needs: [ci]}
`, { mode: 0o600 });
  rig.munsu("harness", "verify", "fake", "--project", "app", "--layout", "webfix", "--headless");
  // The run has its own copy of the formula, whose file would lengthen the other specs' Workflows page.
  let run;
  try {
    run = rig.json("formula", "run", "fixweb", "--project", "app");
  } finally {
    fs.rmSync(path.join(formulas, "fixweb.yaml"));
  }
  const build = run.steps[0].task;
  const repair = () => rig.json("formula", "status", run.id).steps[0].repair_status;
  await openHome(page, rig);
  await rig.waitFor("the repair to run", 90_000, () => repair()?.state === "running");
  await page.goto(rig.base + "/tasks/" + build);
  const next = tab(page).locator(".next"), blocked = "is blocked by required checks: readme (exit 1)";
  await expect(next).toContainText(blocked + ". munsu repairs it, 1 of 1 used, running");
  await checkView(page, info, "task-repairing");
  // What munsu told the lead of the refusal, and at times of the run's end, is mail, a need until read.
  rig.munsu("inbox", build);
  await page.goto(rig.base + "/workflows/" + run.id);
  await expect(page.locator('[data-step="build"] [data-repair]')).toContainText("1 of 1 used, running");
  await expect(page.locator('[data-need="build"]')).toHaveCount(0);
  await checkView(page, info, "workflow-repairing");
  await page.emulateMedia({ colorScheme: "dark" });
  await checkView(page, info, "workflow-repairing-dark");
  await page.emulateMedia({ colorScheme: "light" });
  fs.writeFileSync(word, "");
  await expect(page.locator('[data-need="build"]')).toContainText(blocked, { timeout: 90_000 });
  await page.goto(rig.base + "/tasks/" + build);
  await expect(next).toContainText("Send the writer what to fix");
  rig.munsu("stop", build, "--discard");
});

test("a plan shows all it asks for before it runs", async ({ page, rig }, info) => {
  const formulas = path.join(rig.munsuHome, "formulas"), name = "planweb-" + info.project.name;
  fs.mkdirSync(formulas, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(formulas, name + ".yaml"), `name: ${name}
plan: {id: ${crypto.randomUUID()}, project: app, goal: "Ship <b>it</b>"}
steps:
  - {id: short, layout: webloop, brief: "Do <i>this</i>."}
  - {id: long, layout: webloop, needs: [short], brief: "${"Do that. ".repeat(120)}The end."}
  - {id: ok, kind: approval, of: long}
`, { mode: 0o600 });
  await openHome(page, rig);
  await page.goto(rig.base + "/workflows/new/" + name);
  await expect(page.locator("[data-goal]")).toContainText("Ship <b>it</b>");
  await expect(page.getByText("Do <i>this</i>.")).toBeVisible();
  await expect(page.getByText("waits for your decision")).toBeVisible();
  await expect(page.getByRole("combobox", { name: "Project", exact: true }).locator("option")).toHaveText(["app"]);
  // A long brief is folded, and the keyboard opens it.
  const end = page.getByText("The end.");
  await expect(end).toBeHidden();
  await checkView(page, info, "plan-form");
  await page.getByText("Brief of long").focus();
  await page.keyboard.press("Enter");
  await expect(end).toBeVisible();
  await page.emulateMedia({ colorScheme: "dark" });
  await checkView(page, info, "plan-form-dark");
  fs.rmSync(path.join(formulas, name + ".yaml"));
});

test("a schedule can be paused, resumed, run and removed", async ({ page, rig }, info) => {
  await openHome(page, rig);
  await openPage(page, info, "Schedules");
  const name = "daily-" + info.project.name;
  const summary = page.locator("summary").filter({ hasText: "Add a schedule" });
  if (await summary.evaluate((el) => !el.parentElement.open)) await summary.click();
  await page.getByLabel("Name", { exact: true }).fill(name);
  await page.getByLabel("Cron").fill("0 9 1 jan *");
  await page.getByRole("combobox", { name: "Project", exact: true }).selectOption("app");
  await page.getByLabel("Brief").fill("Wait.");
  await checkView(page, info, "schedule-add");
  await page.getByRole("button", { name: "Add schedule" }).click();
  const row = page.locator('[data-schedule="' + name + '"]');
  await row.getByRole("button", { name: "Pause" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Paused " + name);
  await expect(row.locator(".pill")).toHaveText("paused");
  await expect(page.getByLabel("Brief")).toHaveValue("Wait.");
  await row.getByRole("button", { name: "Resume" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Resumed " + name);
  await expect(row.locator(".pill")).toHaveText("active");
  await row.getByRole("button", { name: "Run now" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Started " + name);
  const task = row.getByRole("link");
  await expect(task).toContainText(name);
  const id = await task.innerText();
  await checkView(page, info, "schedule-run");
  await row.getByRole("button", { name: "Remove" }).click();
  await expect(tab(page).locator("[id$=__outcome]")).toContainText("Remove " + name + "?");
  await checkView(page, info, "schedule-remove");
  await page.getByRole("button", { name: "Confirm removal" }).click();
  await expect(row).toHaveCount(0);
  expect(rig.task(id)).toBeTruthy();
  rig.munsu("stop", id, "--discard");
});
