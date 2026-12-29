// The canvas beside a chat: the Human's own workflow, which he changes, saves and runs there, and the
// plans and runs of the chat, which it follows until he chooses. It has a rig of its own, as the chat's
// spec has.
import fs from "node:fs";
import path from "node:path";
import { test, expect, checkView } from "../fixtures.js";
import { setup } from "../rig.js";
import { tab } from "../workspace.js";

let rig, teardown;
test.beforeAll(async () => { ({ rig, teardown } = await setup({ lead: true })); });
test.afterAll(async () => { await teardown?.(); });

const log = (page) => tab(page).locator(".log");
const canvas = (page) => tab(page).getByRole("complementary", { name: "Canvas of this chat" });
const chooser = (page) => canvas(page).getByRole("button", { name: /^Choose what the canvas shows/ });
const node = (page, id) => canvas(page).locator('[data-box="' + id + '"]');
const field = (page, id) => canvas(page).locator("[id$=__" + id + "]");
const leave = (page) => page.getByRole("dialog", { name: "Leave unsaved changes?" });
const formula = (name) => path.join(rig.munsuHome, "formulas", name + ".yaml");

async function say(page, text) {
  await tab(page).getByRole("textbox", { name: /essage to your lead agent$/ }).fill(text);
  await tab(page).getByRole("button", { name: "Send", exact: true }).click();
}

async function begin(page, text, project = "app") {
  await page.goto(rig.base + "/chats/new");
  await tab(page).getByLabel("Harness").selectOption("fakelead");
  await tab(page).getByLabel("Project").selectOption(project);
  await say(page, text);
  await expect(page).toHaveURL(/\/chats\/(?!new)[\w-]+$/);
}

const toggle = (page) => tab(page).getByRole("button", { name: "Canvas", exact: true }).click();
async function choose(page, name) {
  await chooser(page).click();
  await page.getByRole("menu", { name: "Show on the canvas" }).getByRole("menuitemradio", { name }).click();
}

// written is a workflow of two tasks, each of which ends once its gate file is there.
function written(name) {
  const step = (id, more = "") => "  - {id: " + id + ", layout: planned" + more + ', brief: "soldier: until test -e ' + path.join(rig.root, "go-" + name + "-" + id) + "; do sleep 0.1; done; echo x > " + name + "-" + id + ".txt && git add -A && git commit -qm x && munsu done -m x\"}\n";
  fs.mkdirSync(path.dirname(formula(name)), { recursive: true });
  fs.writeFileSync(formula(name), "name: " + name + "\nsteps:\n" + step("build") + step("check") + step("ship", ", needs: [build]"), { mode: 0o600 });
}
const go = (name, id) => fs.writeFileSync(path.join(rig.root, "go-" + name + "-" + id), "");

// needs adds the need of the step on screen on check, the way the form does it.
async function needsCheck(page) {
  await node(page, "ship").click();
  await expect(canvas(page).locator('[data-editing="ship"]')).toBeVisible();
  await canvas(page).getByRole("checkbox", { name: /^check/ }).check();
}
async function save(page) {
  await field(page, "preview").click();
  await expect(canvas(page).locator(".yaml")).toBeVisible();
  await field(page, "save").click();
}

// fits checks that the chat beside the canvas can still be used: its box is on screen and wide enough.
async function fits(page) {
  const [box, view] = await Promise.all([tab(page).locator(".composer .box").boundingBox(), page.viewportSize()]);
  expect(box.width).toBeGreaterThanOrEqual(300);
  expect(box.x + box.width).toBeLessThanOrEqual(view.width);
  expect(box.y + box.height).toBeLessThanOrEqual(view.height);
}

test("a workflow is chosen, changed, saved and run beside the chat", async ({ page }, info) => {
  const name = "release-" + info.project.name;
  written(name);
  await begin(page, "hello", "docs");
  await toggle(page);
  await expect(canvas(page)).toContainText("Nothing on the canvas yet");
  await canvas(page).getByRole("button", { name, exact: true }).click();
  await expect(canvas(page).locator("[data-box]")).toHaveCount(3);
  await expect(chooser(page)).toHaveText(name);
  await fits(page);
  await checkView(page, info, "canvas-workflow");

  // One that needs no change is run as it is.
  await canvas(page).getByRole("button", { name: "Run " + name, exact: true }).click();
  await expect(canvas(page).getByRole("button", { name: "Run workflow" })).toBeVisible();
  await choose(page, name);

  await needsCheck(page);
  await expect(canvas(page).locator("[data-unsaved]")).toBeVisible();
  await save(page);
  await expect(canvas(page)).toContainText("Saved " + name);
  expect(fs.readFileSync(formula(name), "utf8")).toMatch(/needs:\s*(\[build, check\]|- build\s*- check)/);

  // The run form is here too, for the chat's project, and so is the run.
  await canvas(page).getByRole("link", { name: "Run " + name }).click();
  await expect(canvas(page).getByLabel("Project")).toHaveValue("docs");
  await canvas(page).getByLabel("Project").selectOption("app");
  await canvas(page).getByRole("button", { name: "Run workflow" }).click();
  await canvas(page).locator("[id$=__outcome] a").first().click();
  await expect(node(page, "build")).toContainText("running", { timeout: 60_000 });
  await expect(page).toHaveURL(/\/chats\/[\w-]+$/);

  // A change of the workflow is for its next run: this one keeps its steps. His choice outlives a reload.
  const run = rig.json("formula", "status").runs.find((r) => r.formula === name).id;
  await choose(page, name);
  await node(page, "check").click();
  await expect(canvas(page).locator('[data-editing="check"]')).toBeVisible();
  await field(page, "step-id").fill("inspect");
  await save(page);
  await expect(canvas(page)).toContainText("Saved " + name);
  expect(rig.json("formula", "status", run).steps.map((s) => s.id)).toEqual(["build", "check", "ship"]);
  await page.reload();
  await expect(node(page, "inspect")).toBeVisible();

  // The same workflow is in a tab at once, each with its own draft.
  await node(page, "ship").click();
  await field(page, "step-brief").fill("only on the canvas");
  await page.evaluate(() => { history.pushState({}, "", "/workflows/edit/none"); });
  await page.evaluate((to) => { history.replaceState({}, "", to); dispatchEvent(new PopStateEvent("popstate", { state: {} })); }, "/workflows/edit/" + name);
  await expect(tab(page).locator('[data-box="ship"]')).toBeVisible();
  await tab(page).locator('[data-box="ship"]').click();
  await expect(tab(page).locator("[id$=__step-brief]")).not.toHaveValue("only on the canvas");
  await page.goBack();
  await expect(field(page, "step-brief")).toHaveValue("only on the canvas");
  for (const id of ["build", "check", "ship"]) go(name, id);
});

test("the canvas follows the chat's plan and its run until another is chosen", async ({ page }, info) => {
  const name = info.project.name, own = "notes-" + name, gate = path.join(rig.root, "follow-" + name);
  written(own);
  const plan = (n, goal, brief) => {
    const file = path.join(rig.root, n + "-" + name + ".yaml");
    fs.writeFileSync(file, 'steps:\n  - {id: draft, layout: planned, brief: "' + brief + '"}\n  - {id: publish, needs: [draft], layout: planned, brief: "soldier: exit 1"}\n');
    return "run munsu plan --project app -m '" + goal + "' --file " + file;
  };
  await begin(page, "hello");
  await toggle(page);
  await expect(canvas(page)).toContainText("Nothing on the canvas yet");
  await say(page, plan("one", "Publish the notes", "soldier: until test -e " + gate + "; do sleep 0.1; done; exit 1"));
  await expect(chooser(page)).toHaveText("Publish the notes", { timeout: 15_000 });
  await expect(node(page, "publish")).toContainText("not started");
  // A plan is approved as it stands: nothing here changes it.
  await expect(canvas(page)).toContainText("To change this plan, ask the agent");
  await expect(canvas(page).locator("form")).toHaveCount(0);
  await fits(page);
  await checkView(page, info, "canvas-plan");

  await tab(page).getByRole("button", { name: "Approve", exact: true }).click();
  const yes = log(page).locator(".msg.you.answer");
  await expect(yes).toHaveCount(1);
  const run = /munsu formula run plan-(\w+) .* --digest \w+/.exec(await yes.locator("pre").textContent());
  await say(page, "run " + run[0]);
  await expect(node(page, "draft")).toContainText("running", { timeout: 60_000 });
  // A step leads to its agent.
  await node(page, "draft").click();
  const row = canvas(page).locator('[data-step="draft"]');
  await expect(row).toBeFocused();
  await row.getByRole("link", { name: "Conversation of soldier-1" }).click();
  await expect(page).toHaveURL(/\/tasks\/.*\/seats\/soldier-1/);
  await page.goBack();

  // His own choice stays when a newer plan comes, and following goes on when he asks for it.
  await choose(page, own);
  await expect(node(page, "ship")).toBeVisible();
  await say(page, plan("two", "Tidy the notes", "soldier: exit 1"));
  await expect(tab(page).locator(".plan-card")).toHaveCount(2, { timeout: 15_000 });
  await chooser(page).click();
  await expect(page.getByRole("menuitemradio", { name: /^Tidy the notes, a plan that waits/ })).toBeVisible();
  await checkView(page, info, "canvas-chooser");
  await page.keyboard.press("Escape");
  await expect(chooser(page)).toHaveText(own);
  await choose(page, /^Follow the newest/);
  await expect(chooser(page)).toHaveText("Tidy the notes");

  // A failed step says why.
  await choose(page, /^Publish the notes, running/);
  fs.writeFileSync(gate, "");
  await expect(canvas(page).locator('[data-step="draft"]')).toContainText("exited", { timeout: 60_000 });
  rig.munsu("stop", rig.json("ls").tasks.find((t) => t.id.startsWith(run[1])).id, "--discard");
  await expect(node(page, "draft")).toContainText("failed", { timeout: 30_000 });
  await node(page, "draft").click();
  await expect(canvas(page).locator('[data-step="draft"] .note.warn')).not.toHaveText("");
  await checkView(page, info, "canvas-failed");
});

test("an edit on the canvas is not lost unasked", async ({ page, allowed }, info) => {
  const phone = info.project.name === "phone", name = "guide-" + info.project.name, typed = "Do not lose me.", steps = path.join(rig.root, "auto-" + name + ".yaml");
  fs.writeFileSync(steps, 'steps:\n  - {id: only, layout: planned, brief: "soldier: exit 1"}\n');
  written(name);
  await begin(page, "hello");
  await toggle(page);
  await choose(page, name);
  await node(page, "ship").click();
  await expect(canvas(page).locator('[data-editing="ship"]')).toBeVisible();
  await field(page, "step-brief").fill(typed);
  const kept = () => expect(field(page, "step-brief")).toHaveValue(typed);

  // A plan the agent proposes, and the refresh that brings it.
  await say(page, "run munsu plan --project app -m 'Something newer' --file " + steps);
  await expect(tab(page).locator(".plan-card")).toHaveCount(1, { timeout: 15_000 });
  await kept();
  // Folding the canvas, and the work in its place.
  await toggle(page);
  await expect(canvas(page)).toHaveCount(0);
  await expect(tab(page).getByRole("complementary", { name: "Work of this chat" })).toBeVisible();
  await toggle(page);
  await kept();
  // Its size.
  await canvas(page).getByRole("button", { name: "Make the canvas larger" }).click();
  await kept();
  await checkView(page, info, "canvas-large");
  if (phone) {
    // There it takes the place of the chat, until what waits in the chat is asked for.
    await expect(tab(page).locator(".composer")).toBeHidden();
    await tab(page).getByRole("button", { name: "Show it" }).click();
    await expect(tab(page).getByRole("button", { name: "Approve", exact: true })).toBeInViewport({ ratio: 1 });
  } else {
    await fits(page);
    await canvas(page).getByRole("button", { name: "Make the canvas smaller" }).click();
  }
  await kept();
  await fits(page);
  // Another chat and back.
  const at = page.url();
  if (phone) await page.getByRole("button", { name: "Back", exact: true }).click();
  await page.getByRole("button", { name: "New chat", exact: true }).first().click();
  await expect(page).toHaveURL(/chats\/new$/);
  await page.goBack();
  if (phone) await page.goBack();
  await expect(page).toHaveURL(at);
  await kept();
  // The connection lost and found again.
  allowed.push(/ERR_INTERNET_DISCONNECTED \(http:\S+\/ui\/events\/[A-Z0-9]+\)$/);
  await page.context().setOffline(true);
  await page.evaluate(() => dispatchEvent(new Event("offline")));
  await page.context().setOffline(false);
  await expect(tab(page).locator(".doing")).toBeVisible();
  await kept();
  // Another choice asks first.
  await choose(page, /^Something newer/);
  await leave(page).getByRole("button", { name: "Cancel" }).click();
  await kept();
  await expect(chooser(page)).toHaveText(name);
  // So does leaving the page.
  const asked = page.waitForEvent("dialog");
  await page.close({ runBeforeUnload: true });
  await (await asked).dismiss();
  await kept();
  await choose(page, "New workflow");
  await leave(page).getByRole("button", { name: "Leave them" }).click();
  await expect(chooser(page)).toHaveText("New workflow");
  expect(fs.readFileSync(formula(name), "utf8")).not.toContain(typed);
});

test("a workflow changed on disk shows as it is now, unless that would lose an edit", async ({ page, allowed }, info) => {
  const name = "shared-" + info.project.name, change = (from, to) => fs.writeFileSync(formula(name), fs.readFileSync(formula(name), "utf8").replaceAll(from, to));
  written(name);
  await begin(page, "hello");
  await toggle(page);
  await choose(page, name);
  await expect(node(page, "ship")).toBeVisible();
  // The agent changes it as he watches.
  await say(page, "run sed -i.bak 's/id: ship/id: publish/' " + formula(name) + " && rm " + formula(name) + ".bak && munsu formula show " + name + " | tail -1");
  await expect(node(page, "publish")).toBeVisible({ timeout: 15_000 });
  await expect(node(page, "ship")).toHaveCount(0);

  // With an edit he is told and keeps it, and a save is refused.
  await node(page, "publish").click();
  await expect(canvas(page).locator('[data-editing="publish"]')).toBeVisible();
  await field(page, "step-brief").fill("Mine.");
  const notice = canvas(page).locator("[data-changed]");
  change("id: check", "id: inspect");
  await expect(page.locator("#toast")).toContainText("changed since you opened it", { timeout: 15_000 });
  await expect(notice).toContainText("changed since you opened it");
  await expect(field(page, "step-brief")).toHaveValue("Mine.");
  await expect(node(page, "check")).toBeVisible();
  await checkView(page, info, "canvas-changed");
  await field(page, "preview").click();
  await expect(notice).toBeVisible();
  allowed.push(/status of 409/);
  await field(page, "save").click();
  await expect(canvas(page)).toContainText("Not saved");
  await expect(field(page, "step-brief")).toHaveValue("Mine.");
  expect(fs.readFileSync(formula(name), "utf8")).not.toContain("Mine.");
  // The same workflow chosen again is read anew, once he gives his edit up.
  await choose(page, name);
  await leave(page).getByRole("button", { name: "Leave them" }).click();
  await expect(node(page, "inspect")).toBeVisible();
  await expect(notice).toHaveCount(0);

  // A file that does not read for a moment changes nothing but a word of it, and one removed goes.
  const good = fs.readFileSync(formula(name), "utf8");
  fs.writeFileSync(formula(name), "steps: [");
  await expect(notice).toContainText("does not read now", { timeout: 15_000 });
  await expect(node(page, "inspect")).toBeVisible();
  fs.writeFileSync(formula(name), good);
  await expect(notice).toHaveCount(0, { timeout: 15_000 });
  allowed.push(/status of 404/);
  fs.rmSync(formula(name));
  await expect(canvas(page)).toContainText(name + " is no longer there", { timeout: 15_000 });
});

test("what is on the canvas is named in the chat's box, and nothing is sent", async ({ page }, info) => {
  const name = "named-" + info.project.name, steps = path.join(rig.root, name + ".yaml"), text = tab(page).getByRole("textbox", { name: "Message to your lead agent" });
  fs.writeFileSync(steps, 'steps:\n  - {id: only, layout: planned, brief: "soldier: exit 1"}\n');
  written(name);
  await begin(page, "run munsu plan --project app -m 'Say; more' --file " + steps);
  const card = tab(page).locator(".plan-card");
  await expect(card).toHaveCount(1, { timeout: 15_000 });
  const plan = /plan-\w+/.exec(await card.getAttribute("aria-label"))[0];
  await expect(tab(page).locator(".doing > summary")).toContainText("1 thing waits on you");
  const posts = [];
  page.on("request", (r) => { if (r.method() === "POST" && !r.url().includes("/ui/events")) posts.push(r.url()); });
  await toggle(page);
  const mention = canvas(page).getByRole("button", { name: "Mention it in the chat" });
  await text.fill("My own words");
  await mention.click();
  await expect(text).toHaveValue("My own words\n\nPlan " + plan + " (munsu formula show " + plan + "): ");
  await choose(page, name);
  await canvas(page).getByRole("button", { name: "Make the canvas larger" }).click();
  await mention.click();
  const said = "My own words\n\nPlan " + plan + " (munsu formula show " + plan + "):\n\nWorkflow " + name + " (munsu formula show " + name + "): ";
  await expect(text).toHaveValue(said);
  await expect(text).toBeFocused();
  await page.keyboard.type("split it");
  await expect(text).toHaveValue(said + "split it");
  await mention.click();
  await expect(text).toHaveValue(said + "split it");
  expect(posts).toEqual([]);
});

test("a chosen workflow that is gone says so, and with none there is one to make", async ({ page, allowed }, info) => {
  const name = "old-" + info.project.name, other = "kept-" + info.project.name;
  written(name);
  written(other);
  await begin(page, "hello");
  await toggle(page);
  await choose(page, name);
  await expect(node(page, "ship")).toBeVisible();
  fs.rmSync(formula(name));
  allowed.push(/status of 404/);
  await page.reload();
  await expect(canvas(page)).toContainText(name + " is no longer there");
  await canvas(page).getByRole("button", { name: other, exact: true }).click();
  await expect(node(page, "ship")).toBeVisible();
  await expect(canvas(page)).not.toContainText("no longer there");

  await page.route("**/ui/workflows", (route) => route.fulfill({ json: [] }));
  await begin(page, "hello again");
  await toggle(page);
  await expect(canvas(page)).toContainText("There is no workflow yet");
  await checkView(page, info, "canvas-none");
  await canvas(page).getByRole("button", { name: "New workflow" }).click();
  await field(page, "wf-name").fill("first-" + info.project.name);
  await expect(canvas(page).locator("[data-box]")).toHaveCount(1);
});

test("the agent draws a diagram, and changes it when asked", async ({ page }, info) => {
  const name = "draft-" + info.project.name, phone = info.project.name === "phone", file = path.join(rig.root, "drawn-" + name + ".yaml");
  const drawn = (id) => canvas(page).locator('[data-drawn="' + id + '"]'), show = (n) => log(page).getByRole("button", { name: n + " Show the diagram" });
  const draw = async (n, boxes, arrows) => {
    fs.writeFileSync(file, JSON.stringify({ boxes: boxes.map(([id, text]) => ({ id, text })), arrows: arrows.map(([from, to, text = ""]) => ({ from, to, text })) }));
    await say(page, "run munsu diagram " + n + " --file " + file);
  };
  const form = ["form", "The user enters an email address and a password"], home = ["home", "Home page"], wrong = ["lost", "Offer a new password"];
  written(name);
  await begin(page, "hello");
  await draw("login-flow", [form, ["check", "Is the password right?"], home, wrong], [["form", "check"], ["check", "home", "yes"], ["check", "lost", "no"], ["lost", "form", "try again"]]);

  // It leads to the canvas from its place in the chat, and opens nothing by itself.
  await expect(show("login-flow")).toBeVisible({ timeout: 15_000 });
  await expect(canvas(page)).toHaveCount(0);
  await show("login-flow").click();
  await expect(chooser(page)).toHaveText("login-flow");
  await expect(drawn("form")).toContainText("email address");
  await expect(canvas(page).locator(".dg-new")).toHaveCount(0);
  // It reads from the top, whatever leads back.
  const [first, then, last] = await Promise.all(["form", "check", "home"].map((id) => drawn(id).boundingBox()));
  expect(first.y + first.height).toBeLessThan(then.y);
  expect(then.y + then.height).toBeLessThan(last.y);
  await expect(canvas(page).locator("form, a, .diagram button")).toHaveCount(0);
  await expect(canvas(page).getByRole("listitem")).toContainText(["The user enters", "Is the password", "Home page", "Offer a new", "Offer a new password → The user enters an email address and a password: try again"]);
  await fits(page);
  await checkView(page, info, "canvas-diagram");

  // Down, the canvas scrolls as one.
  expect(await canvas(page).locator(".diagram").evaluate((el) => el.scrollHeight - el.clientHeight)).toBeLessThanOrEqual(0);

  // The same name takes its place, with what is new marked.
  await draw("login-flow", [form, ["check", "Is the password right?"], ["otp", "Ask for the one-time code"], home, wrong], [["form", "check"], ["check", "otp", "yes"], ["otp", "home"], ["check", "lost", "no"], ["lost", "form", "try again"]]);
  await expect(drawn("otp")).toContainText("new", { timeout: 15_000 });
  await expect(canvas(page).locator(".dg-box.dg-new")).toHaveCount(1);
  await expect(canvas(page).locator(".dg-edge.dg-new")).toHaveCount(2);
  // A new arrow's head has its line's color.
  expect(await canvas(page).locator(".dg-edge.dg-new").first().evaluate((line) => {
    const head = line.ownerSVGElement.querySelector(line.getAttribute("marker-end").slice(4, -1) + " path");
    return getComputedStyle(head).fill === getComputedStyle(line).stroke;
  })).toBe(true);
  await expect(show("login-flow")).toHaveCount(1);
  await checkView(page, info, "canvas-diagram-changed");
  await canvas(page).getByRole("button", { name: "Mention it in the chat" }).click();
  await expect(tab(page).locator(".composer textarea")).toHaveValue("Diagram login-flow (munsu diagram login-flow): ");
  // The caret goes to the end a frame later, which must not fall into the middle of a fill.
  await expect(tab(page).locator(".composer textarea")).toBeFocused();
  // A drawing munsu refuses leaves the one there is.
  await draw("login-flow", [form], [["form", "nowhere"]]);
  await expect(log(page)).toContainText("leads to no box", { timeout: 15_000 });
  await expect(drawn("otp")).toBeVisible();

  // A wide one scrolls in itself.
  await draw("wide", ["a", "b", "c", "d", "e", "f"].map((id) => [id, "Service " + id]), []);
  await expect(chooser(page)).toHaveText("wide", { timeout: 15_000 });
  await expect(drawn("f")).toBeAttached();
  const wide = await canvas(page).locator(".diagram").evaluate((el) => [el.scrollWidth > el.clientWidth, document.documentElement.scrollWidth <= innerWidth]);
  expect(wide).toEqual([true, true]);

  // His choice stays, over a reload and with an edit he did not save.
  await choose(page, "login-flow, a diagram");
  await expect(drawn("otp")).toBeVisible();
  await page.reload();
  await expect(drawn("otp")).toContainText("new");
  await choose(page, name);
  await node(page, "ship").click();
  await field(page, "step-brief").fill("Do not lose me.");
  await draw("wide", [["a", "Only this"]], []);
  await expect(log(page)).toContainText('"boxes": 1', { timeout: 15_000 });
  await expect(show("wide")).toBeVisible();
  await expect(field(page, "step-brief")).toHaveValue("Do not lose me.");
  await show("wide").click();
  await leave(page).getByRole("button", { name: "Cancel" }).click();
  await expect(field(page, "step-brief")).toHaveValue("Do not lose me.");
  await show("wide").click();
  await leave(page).getByRole("button", { name: "Leave them" }).click();
  await expect(drawn("a")).toContainText("Only this");
  if (phone) await expect(tab(page).locator(".composer")).toBeVisible();
});

// crossed is what is wrong with an arrow: a line, another text or a box on its text, its text cut off,
// or its end beside the box it leads to.
const crossed = (page) => canvas(page).locator(".diagram svg").evaluate((svg) => {
  const texts = [...svg.querySelectorAll("text")].map((t) => [t.textContent.trim().replace(/\s+/g, " "), t.getBBox()]), out = [];
  const on = (b, x, y) => x > b.x - 1 && x < b.x + b.width + 1 && y > b.y && y < b.y + b.height;
  const lap = (a, b) => a.x < b.x + b.width && b.x < a.x + a.width && a.y < b.y + b.height && b.y < a.y + a.height;
  const lines = [...svg.querySelectorAll("path.dg-edge")], boxes = [...svg.querySelectorAll("foreignObject")].map((f) => f.getBBox());
  for (const line of lines) {
    const end = line.getPointAtLength(line.getTotalLength());
    if (!boxes.some((b) => Math.abs(end.y - b.y) < 1 && end.x >= b.x + 6 && end.x <= b.x + b.width - 6)) out.push("an arrow misses its box at " + Math.round(end.x));
  }
  texts.forEach(([said, b], i) => {
    for (const line of lines) {
      const length = line.getTotalLength();
      for (let at = 0; at <= length; at++) {
        const p = line.getPointAtLength(at);
        if (on(b, p.x, p.y)) { out.push("a line runs through " + said); break; }
      }
    }
    if (boxes.some((box) => lap(b, box))) out.push("a box covers " + said);
    if (texts.some(([, other], j) => j > i && lap(b, other))) out.push("another text covers " + said);
    if (b.x < 0 || b.x + b.width > svg.width.baseVal.value) out.push("cut off: " + said);
  });
  return { texts: texts.length, out };
});

test("an arrow's text has no line through it, and a diagram stands in the middle or scrolls from its left", async ({ page }, info) => {
  const file = path.join(rig.root, "read-" + info.project.name + ".yaml");
  const draw = async (name, boxes, arrows) => {
    fs.writeFileSync(file, JSON.stringify({ boxes: boxes.map((id) => ({ id, text: "Step " + id })), arrows: arrows.map(([from, to, text = ""]) => ({ from, to, text })) }));
    await say(page, "run munsu diagram " + name + " --file " + file);
    await expect(chooser(page)).toHaveText(name, { timeout: 15_000 });
    await expect(canvas(page).locator('[data-drawn="' + boxes.at(-1) + '"]')).toBeVisible();
  };
  // How far the diagram is from each side of its field.
  const sides = () => canvas(page).locator(".diagram").evaluate((el) => {
    const out = el.getBoundingClientRect(), in_ = el.firstElementChild.getBoundingClientRect();
    return [in_.left - out.left, out.left + el.clientWidth - in_.right];
  });
  await begin(page, "hello");
  await toggle(page);
  await draw("sign-in", ["open", "form", "check", "code", "home"],
    [["open", "form"], ["form", "check"], ["check", "code", "yes"], ["code", "home", "code is right"], ["check", "form", "no, try again"]]);
  expect(await crossed(page)).toEqual({ texts: 3, out: [] });
  const [left, right] = await sides();
  expect(left).toBeGreaterThan(8);
  expect(Math.abs(left - right)).toBeLessThanOrEqual(1);
  await checkView(page, info, "canvas-diagram-read");

  // Several arrows into one box, from beside and from below it.
  await draw("meet", ["a", "b", "c", "end", "after"],
    [["a", "end", "the first way in here"], ["b", "end", "second, rather long way"], ["c", "end"], ["end", "after", "then"], ["after", "end", "go back to the middle"]]);
  expect(await crossed(page)).toEqual({ texts: 4, out: [] });
  await checkView(page, info, "canvas-diagram-meet");

  await draw("row", ["a", "b", "c", "d", "e", "f"], []);
  const field = canvas(page).locator(".diagram");
  expect(await field.evaluate((el) => el.scrollLeft)).toBe(0);
  expect(Math.abs((await sides())[0])).toBeLessThanOrEqual(1);
  await field.evaluate((el) => { el.scrollLeft = el.scrollWidth; });
  expect(Math.abs((await sides())[1])).toBeLessThanOrEqual(1);
});
