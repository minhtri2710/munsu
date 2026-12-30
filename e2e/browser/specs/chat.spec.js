// The chat with the Human's lead agent: the page the workbench opens on. It has a rig of its own,
// whose only serve holds the chats and whose lead is e2e/testdata/fakelead, which does what a
// message says.
import fs from "node:fs";
import path from "node:path";
import { test, expect, checkView } from "../fixtures.js";
import { setup } from "../rig.js";
import { openPage, tab } from "../workspace.js";

let rig, teardown;
test.beforeAll(async () => { ({ rig, teardown } = await setup({ lead: true })); });
test.afterAll(async () => { await teardown?.(); });

const box = (page) => tab(page).getByRole("textbox", { name: /essage to your lead agent$/ });
const doing = (page) => tab(page).locator(".doing > summary");
const log = (page) => tab(page).locator(".log");
// below is how far the end of the conversation is under its view.
const below = (page) => log(page).evaluate((e) => e.scrollHeight - e.scrollTop - e.clientHeight);

async function say(page, text) {
  await box(page).fill(text);
  await tab(page).getByRole("button", { name: "Send", exact: true }).click();
}

// left is where an element's own text or content begins.
const left = (at) => at.evaluate((e) => e.getBoundingClientRect().left + parseFloat(getComputedStyle(e).borderLeftWidth) + parseFloat(getComputedStyle(e).paddingLeft));
const middle = (at) => at.evaluate((e) => { const r = e.getBoundingClientRect(); return r.top + r.height / 2; });

async function begin(page, text) {
  await page.goto(rig.base + "/chats/new");
  await tab(page).getByLabel("Harness").selectOption("fakelead");
  await say(page, text);
  await expect(page).toHaveURL(/\/chats\/(?!new)[\w-]+$/);
}

test("the first message starts the chat, and the last chat opens again", async ({ page }, info) => {
  await page.goto(rig.base + "/");
  await expect(page).toHaveURL(rig.base + "/chats/new");
  await checkView(page, info, "chat-new");
  // A select's text is on the message's line, and it keeps room for the arrow it draws itself.
  const pick = tab(page).getByLabel("Project");
  expect(Math.abs(await left(pick) - await left(box(page)))).toBeLessThanOrEqual(1);
  expect(await pick.evaluate((e) => [getComputedStyle(e).appearance, getComputedStyle(e).paddingRight])).toEqual(["none", "30px"]);
  await tab(page).getByLabel("Project").selectOption("docs");
  await tab(page).getByLabel("Harness").selectOption("fakelead");
  // What the agent says is text, whatever it looks like.
  const markup = '<img src=x onerror="document.title=1"><script>1</script> **bold**';
  await say(page, markup);
  await expect(log(page)).toContainText("you said <img src=x");
  await expect(log(page).locator("strong")).toHaveCount(2);
  await expect(log(page).locator("img, script")).toHaveCount(0);
  await expect(box(page)).toHaveValue("");
  await expect(doing(page)).toContainText("Done, waiting for you");
  await doing(page).click();
  await expect(tab(page).locator(".doing dl")).toContainText("docs");
  await expect(tab(page).locator(".doing dl")).toContainText("fake/lead");
  await checkView(page, info, "chat");
  const at = page.url();

  await begin(page, "second chat");
  await expect(log(page)).toContainText("you said second chat");
  await page.goto(rig.base + "/");
  await expect(log(page)).toContainText("you said second chat");
  await page.goto(rig.base + "/chats/new");
  const earlier = tab(page).locator(".new-chat .item");
  await expect(earlier).toHaveCount(2);
  const wide = await earlier.evaluateAll((rows) => rows.map((e) => e.getBoundingClientRect().right - innerWidth));
  expect(Math.max(...wide), "an earlier chat runs off the screen").toBeLessThanOrEqual(0);
  await page.goto(rig.base + "/");
  await expect(log(page)).toContainText("you said second chat");
  if (info.project.name === "phone") {
    await page.getByRole("button", { name: "Back", exact: true }).click();
    // The bar's items are as wide as each other, with their icons on one line and their labels on one.
    const bar = page.getByRole("navigation", { name: "Sections" }), items = await bar.getByRole("button").evaluateAll((all) => all.map((e) => {
      const icon = e.querySelector("svg").getBoundingClientRect(), label = e.querySelector("span"), mark = document.createElement("i");
      mark.style.display = "inline-block";
      label?.append(mark);
      const baseline = label && mark.getBoundingClientRect().bottom;
      mark.remove();
      return { width: e.getBoundingClientRect().width, icon: icon.top + icon.height / 2, baseline };
    }));
    expect(items).toHaveLength(4);
    for (const what of ["width", "icon", "baseline"]) for (const it of items) expect(Math.abs(it[what] - items[0][what]), what + " of " + JSON.stringify(items)).toBeLessThan(0.5);
    await checkView(page, info, "bar");
    await bar.getByRole("button", { name: "New", exact: true }).click();
    await expect(page).toHaveURL(rig.base + "/chats/new");
    await expect(box(page)).toBeVisible();
    await expect(bar.locator("[aria-current=page]")).toHaveText("New");
    await bar.getByRole("button", { name: /^Tasks/ }).click();
  }
  await page.getByRole("group", { name: "Chats" }).getByRole("button", { name: /<img/ }).click();
  await expect(page).toHaveURL(at);
  await expect(log(page)).toContainText("you said <img");
});

test("a new chat offers what is unfinished in its project, and puts it in the box", async ({ page }, info) => {
  const file = path.join(rig.root, "docs", "send this now");
  fs.writeFileSync(file, "x");
  const posts = [];
  page.on("request", (r) => { if (r.method() === "POST" && r.url().includes("/ui/chats")) posts.push(r.url()); });
  await page.goto(rig.base + "/chats/new");
  await tab(page).getByLabel("Project").selectOption("docs");
  const offers = tab(page).getByRole("group", { name: "Unfinished here" }), one = offers.getByRole("button", { name: /1 uncommitted change/ });
  // However long its title, it is whole.
  expect(await one.locator("b").evaluate((b) => {
    // The text node stays the page's own: a new one would leave the title there twice.
    const was = b.firstChild.data;
    b.firstChild.data = "1 local branch has commits not in the branch the project is on, and more";
    const whole = b.scrollWidth <= b.clientWidth && b.getBoundingClientRect().right <= b.closest(".item").getBoundingClientRect().right;
    b.firstChild.data = was;
    return whole;
  })).toBe(true);
  await expect(offers.getByRole("button")).toHaveCount(1);
  await expect(one.locator("b")).toHaveText("1 uncommitted change in the checkout");
  await expect(offers).not.toContainText("send this now");
  await box(page).fill("my own words");
  // The box does not move when the offers come or are taken.
  const top = await box(page).evaluate((e) => e.getBoundingClientRect().top);
  await one.click();
  await one.click();
  await expect(box(page)).toHaveValue(/^my own words\n\nThis project's checkout has 1 uncommitted change\.[^\n]*$/);
  expect(await box(page).evaluate((e) => e.getBoundingClientRect().top)).toBe(top);
  // Both lists stand as far under their headings.
  const under = (e) => e.nextElementSibling.getBoundingClientRect().top - e.getBoundingClientRect().bottom;
  expect(await offers.getByRole("heading").evaluate(under)).toBe(await tab(page).getByRole("heading", { name: "Earlier chats" }).evaluate(under));
  await checkView(page, info, "chat-new-offers");
  // It is his to change, and another project has its own.
  await box(page).press("End");
  await box(page).pressSequentially(" Now.");
  await expect(box(page)).toHaveValue(/ Now\.$/);
  await tab(page).getByLabel("Project").selectOption("app");
  await expect(offers).toHaveCount(0);
  await expect(box(page)).toHaveValue(/^my own words/);
  await box(page).fill("");
  expect(posts).toEqual([]);
  await expect(page).toHaveURL(rig.base + "/chats/new");
  fs.rmSync(file);
});

test("a turn streams, takes queued and steered messages, survives a reload and stops", async ({ page }, info) => {
  await begin(page, "slow");
  await expect(tab(page).locator(".msg.writing")).toContainText("word2");
  await expect(log(page).locator(".entry")).toContainText(["slow", "word0 to word9"]);
  await expect(tab(page).locator(".msg.writing")).toHaveCount(0);

  await say(page, "hold");
  await expect(doing(page)).toContainText("Running bash");
  await say(page, "after this");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("after this");
  await page.reload();
  await expect(doing(page)).toContainText("Running bash");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("after this");
  await checkView(page, info, "chat-running");
  await tab(page).getByRole("button", { name: "Steer", exact: true }).click();
  await say(page, "look here");
  await expect(log(page)).toContainText("you said look here");
  await expect(log(page)).toContainText("you said after this");

  await say(page, "hold");
  await expect(doing(page)).toContainText("Running bash");
  await say(page, "keep me");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("keep me");
  await tab(page).getByRole("button", { name: "Stop the turn" }).click();
  await expect(log(page)).toContainText("You stopped this turn.");
  await expect(box(page)).toHaveValue("keep me");
  await expect(log(page)).not.toContainText("you said keep me");
});

// grow puts px of room after the end of the conversation, in the same task as a press of Show it when
// show says so or his scroll up by that much, and returns once the scroll events and the layout of that are over.
const grow = (page, px, { show, up = 0 } = {}) => log(page).evaluate(async (e, [px, show, up]) => {
  if (show) [...e.closest(".view").querySelectorAll("button")].find((b) => b.textContent === "Show it").click();
  e.scrollTop -= up;
  const room = e.querySelector("[data-room]") || e.firstElementChild.appendChild(document.createElement("div"));
  room.dataset.room = "";
  room.style.height = px + "px";
  for (let i = 0; i < 5; i++) await new Promise(requestAnimationFrame);
}, [px, show, up]);

test("a reader at the end stays there, and one who scrolled up, however little, is not moved", async ({ page }) => {
  await begin(page, "run seq 80");
  await expect(doing(page)).toContainText("Done, waiting for you");
  await expect.poll(() => below(page)).toBeLessThan(2);
  await say(page, "run sleep 2; seq 100 180");
  await expect(doing(page)).toContainText("Running bash");
  await expect.poll(() => below(page)).toBeLessThan(2);
  const at = await log(page).evaluate((e) => { e.scrollTop -= 30; return e.scrollTop; });
  await expect(log(page)).toContainText("180", { timeout: 15_000 });
  await expect(doing(page)).toContainText("Done, waiting for you");
  expect(await log(page).evaluate((e) => e.scrollTop)).toBe(at);
  await log(page).getByRole("button", { name: "Jump to latest" }).click();
  await expect.poll(() => below(page)).toBeLessThan(2);
  // What takes room beside the conversation does not hide its end either.
  await box(page).fill("one\ntwo\nthree\nfour");
  await expect.poll(() => below(page)).toBeLessThan(2);
  const size = page.viewportSize();
  await page.setViewportSize({ width: size.width - 40, height: size.height - 200 });
  await expect.poll(() => below(page)).toBeLessThan(2);
  await page.setViewportSize(size);
  await expect.poll(() => below(page)).toBeLessThan(2);
  // He scrolls up just as it grows.
  await grow(page, 0);
  await grow(page, 200, { up: 100 });
  expect(await below(page)).toBeGreaterThan(290);
});

// before puts entries, each a message, before the first of the chat last written to. The file is another
// one then, as munsu reads only what one gained.
const before = (messages) => {
  const root = path.join(rig.home, ".pi", "agent", "sessions"), session = path.join(root, fs.readdirSync(root, { recursive: true }).filter((f) => f.endsWith(".jsonl")).sort((a, b) => fs.statSync(path.join(root, a)).mtimeMs - fs.statSync(path.join(root, b)).mtimeMs).at(-1));
  const [head, first, ...rest] = fs.readFileSync(session, "utf8").trim().split("\n").map((l) => JSON.parse(l));
  const old = messages.map((message, i) => ({ type: "message", id: "old" + i, parentId: i ? "old" + (i - 1) : null, timestamp: "2026-01-01T10:00:00Z", message }));
  fs.writeFileSync(session + ".new", [head, ...old, { ...first, parentId: old.at(-1).id }, ...rest].map((l) => JSON.stringify(l) + "\n").join(""));
  fs.renameSync(session + ".new", session);
};

test("a turn that is over folds to its reply, and one that runs, failed or was stopped does not", async ({ page }, info) => {
  const file = path.join(rig.root, "folds-" + info.project.name), gate = file + ".go";
  fs.writeFileSync(file + ".yaml", "steps: [{id: a, layout: planned, brief: x}]\n");
  const turns = log(page).locator(".turn"), step = (cmd) => log(page).getByText("Next is " + cmd, { exact: true });
  await begin(page, "run seq 80");
  await expect(log(page)).toContainText("done: 1");
  // A lone group of steps is a line already.
  await expect(turns).toHaveCount(0);
  await say(page, "steps munsu plan --project app -m 'Fold' --file " + file + ".yaml;false;true");
  await expect(log(page)).toContainText("all done", { timeout: 15_000 });
  await expect(turns).toHaveText(/^\s*Took .+ · 3 steps · 3 messages\s*1 failed$/);
  await expect(step("false")).toHaveCount(0);
  // What waits on him is never in it.
  const yes = log(page).getByRole("button", { name: "Approve", exact: true });
  await expect(yes).toBeVisible();
  await checkView(page, info, "chat-folded");
  await page.reload();
  await expect(yes).toBeVisible();
  await expect(turns).toHaveAttribute("aria-expanded", "false");
  // It opens where it is.
  await turns.evaluate((e) => e.scrollIntoView({ block: "center" }));
  await grow(page, 0);
  const top = () => turns.first().evaluate((e) => Math.round(e.getBoundingClientRect().top)), at = await top();
  await turns.click();
  await expect(step("false")).toBeVisible();
  await grow(page, 0);
  expect(Math.abs(await top() - at)).toBeLessThanOrEqual(1);
  await checkView(page, info, "chat-unfolded");

  await say(page, "steps true;until test -e " + gate + "; do sleep .1; done".replaceAll("; ", " \n "));
  await expect(step("true")).toHaveCount(2);
  await expect(doing(page)).toContainText("Running bash");
  await expect(turns).toHaveCount(1);
  // Nothing moves under a reader who is further up as it ends: it folds once he is at the end again.
  await expect.poll(() => below(page)).toBeLessThan(2);
  const read = await log(page).evaluate((e) => { e.scrollTop -= 60; return e.scrollTop; });
  await grow(page, 0);
  fs.writeFileSync(gate, "");
  await expect(log(page).getByText("all done", { exact: true })).toHaveCount(2);
  await expect(doing(page)).toContainText("waits on you");
  await grow(page, 0);
  expect(await log(page).evaluate((e) => e.scrollTop)).toBe(read);
  await expect(turns).toHaveCount(1);
  await log(page).getByRole("button", { name: "Jump to latest" }).click();
  await expect(turns).toHaveCount(2);
  await expect.poll(() => below(page)).toBeLessThan(2);
  // The one he opened stays open.
  await expect(turns.first()).toHaveAttribute("aria-expanded", "true");
  await expect(step("true")).toHaveCount(1);

  await say(page, "steps date;fail");
  await expect(log(page)).toContainText("The harness reported an error");
  await say(page, "steps uname;hold");
  await expect(doing(page)).toContainText("Running bash make");
  await tab(page).getByRole("button", { name: "Stop the turn" }).click();
  await expect(log(page)).toContainText("You stopped this turn.");
  await page.reload();
  await expect(turns).toHaveCount(2);
  await expect(step("date")).toHaveCount(1);
  await expect(step("uname")).toHaveCount(1);
  await yes.click();
  await expect(yes).toHaveCount(0);
  await expect(doing(page)).toContainText("Done, waiting for you");

  // A turn whose start is on an earlier page says that it counts no more than the rest.
  const said = (role, text, more = [], stopReason) => ({ role, content: [{ type: "text", text }, ...more], stopReason });
  before([said("user", "long ago"), ...Array.from({ length: 130 }, (_, i) => said("assistant", "old step " + i, [{ type: "toolCall", id: "o" + i, name: "bash", arguments: { command: "ls" } }], "toolUse")), said("assistant", "old answer", [], "stop")]);
  await page.reload();
  await expect(turns.first()).toHaveText(/^\s*at least \d+ steps · \d+ messages/);
  const answer = log(page).getByText("old answer", { exact: true }), sits = () => answer.evaluate((e) => Math.round(e.getBoundingClientRect().top));
  await answer.evaluate((e) => e.scrollIntoView({ block: "center" }));
  await grow(page, 0);
  const sat = await sits();
  await log(page).getByRole("button", { name: "Show earlier" }).evaluate((e) => e.click());
  await expect(turns.first()).toHaveText(/^\s*Took under 1 s · 130 steps · 130 messages/);
  await expect(log(page)).toContainText("long ago");
  await expect(log(page)).not.toContainText("old step");
  expect(Math.abs(await sits() - sat)).toBeLessThanOrEqual(1);
});

const toEnd = (page) => log(page).evaluate((e) => { e.scrollTop = e.scrollHeight; });

test("a card he asked for stays in view until he goes to the end or writes", async ({ page }, info) => {
  const answer = (name) => log(page).getByRole("button", { name, exact: true }), done = () => expect(doing(page)).not.toContainText(/Running|Writing|Working|Thinking/);
  await begin(page, "run seq 80");
  await expect(log(page)).toContainText("done: 1");
  await say(page, "ask select");
  await expect(answer("Allow")).toBeVisible();
  await expect.poll(() => below(page)).toBeLessThan(2);
  // It was in view already, so nothing scrolls.
  await grow(page, 2000, { show: true });
  await expect(answer("Allow")).toBeInViewport({ ratio: 1 });
  await grow(page, 0);
  // From further up it is brought near the end, which is not his going there.
  await log(page).evaluate((e) => { e.scrollTop = 0; });
  await grow(page, 0, { show: true });
  expect(await below(page)).toBeLessThan(48);
  await grow(page, 2000);
  await expect(answer("Allow")).toBeInViewport({ ratio: 1 });
  await toEnd(page);
  await grow(page, 2000);
  await grow(page, 3000);
  expect(await below(page)).toBeLessThan(2);
  await grow(page, 0);
  await answer("Block").click();
  await expect(log(page)).toContainText("answered Block");

  // Far up, with the conversation growing before the scroll to it is told.
  const file = path.join(rig.root, "stays-" + info.project.name), gate = file + ".go";
  fs.writeFileSync(file + ".yaml", "steps: [{id: a, layout: planned, brief: x}]\n");
  await say(page, "run munsu plan --project app -m 'Stay' --file " + file + ".yaml");
  await expect(answer("Approve")).toBeVisible({ timeout: 15_000 });
  await say(page, "run seq 200 400");
  await expect(log(page)).toContainText("done: 200");
  await done();
  await expect.poll(() => below(page)).toBeLessThan(2);
  await grow(page, 2000, { show: true });
  await expect(answer("Approve")).toBeInViewport({ ratio: 1 });
  await grow(page, 0);

  // His message from before he asked comes after it, and the next one is followed.
  await say(page, "run until test -e " + gate + "; do sleep .1; done; seq 500 700");
  await expect(doing(page)).toContainText("Running bash");
  await say(page, "sent before");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("sent before");
  await grow(page, 0, { show: true });
  fs.writeFileSync(gate, "");
  await expect(log(page)).toContainText("you said sent before");
  await done();
  await grow(page, 0);
  await expect(answer("Approve")).toBeInViewport({ ratio: 1 });
  await say(page, "sent after");
  await expect(log(page)).toContainText("you said sent after");
  await expect.poll(() => below(page)).toBeLessThan(2);
  // The other chats of the rig count what waits here.
  await answer("Approve").click();
  await expect(answer("Approve")).toHaveCount(0);
});

test("a card he asked for ends the way back to an earlier place", async ({ page }, info) => {
  const file = path.join(rig.root, "back-" + info.project.name + ".yaml"), yes = log(page).getByRole("button", { name: "Approve", exact: true });
  fs.writeFileSync(file, "steps: [{id: a, layout: planned, brief: x}]\n");
  await begin(page, "run munsu plan --project app -m 'Back' --file " + file);
  const chat = page.url();
  await expect(yes).toBeVisible({ timeout: 15_000 });
  await expect(doing(page)).toContainText("1 thing waits on you");
  // More than a page of entries, all older than the plan.
  before(Array.from({ length: 130 }, (_, i) => ({ role: "user", content: [{ type: "text", text: "entry " + i }] })));
  const at = log(page).getByText("entry 12", { exact: true });
  await page.reload();
  await expect(log(page)).toContainText("entry 129");
  await log(page).getByRole("button", { name: "Show earlier" }).click();
  await at.evaluate((e) => e.scrollIntoView({ block: "start" }));
  await grow(page, 0);
  await openPage(page, info, "Settings");
  let answer;
  const held = new Promise((r) => { answer = r; });
  await page.route("**/conversation?**", async (route) => { await held; await route.continue(); });
  const asked = page.waitForRequest("**/conversation?**");
  await page.goBack();
  if (info.project.name === "phone") await page.goBack();
  await expect(page).toHaveURL(chat);
  await asked;
  await expect(yes).toBeVisible();
  await grow(page, 0, { show: true });
  await expect(yes).toBeInViewport({ ratio: 1 });
  answer();
  await expect(at).toHaveCount(1);
  await grow(page, 2000);
  await expect(yes).toBeInViewport({ ratio: 1 });
  await yes.click();
  await expect(yes).toHaveCount(0);
});

test("the agent's questions are answered in the chat", async ({ page }, info) => {
  await begin(page, "ask select");
  const ask = tab(page).getByRole("group", { name: "The agent asks: Sure?" });
  await expect(doing(page)).toContainText("Waiting for your answer");
  await checkView(page, info, "chat-asks");
  // With no work there is no board, and the line at the top leads to the question.
  await expect(tab(page).getByRole("complementary", { name: "Work of this chat" })).toHaveCount(0);
  await tab(page).getByRole("button", { name: "Show it" }).click();
  await expect(ask.getByRole("button", { name: "Allow" })).toBeFocused();
  // The options are a list, one under another.
  const [allow, block] = await Promise.all(["Allow", "Block"].map((name) => ask.getByRole("button", { name }).boundingBox()));
  expect(block.y).toBeGreaterThanOrEqual(allow.y + allow.height);
  await ask.getByRole("button", { name: "Block" }).click();
  await expect(log(page)).toContainText("answered Block");
  await expect(ask).toHaveCount(0);
  // A question tool puts a whole sentence on each button, and a title may hold a path: both wrap
  // inside the card.
  await say(page, "ask choice");
  const merge = ask.getByRole("button", { name: /^1\. Merge/ });
  await expect(merge).toBeVisible();
  // An option's name and its description are drawn apart, and neither is lost.
  await expect(merge.getByText("1. Merge (Recommended)", { exact: true })).toBeVisible();
  await expect(merge.getByText(/^bring the finished change into main/)).toBeVisible();
  expect(await ask.evaluate((e) => [...e.querySelectorAll("b, button")].filter((b) => b.getBoundingClientRect().right > e.getBoundingClientRect().right).length)).toBe(0);
  await checkView(page, info, "chat-asks-choice");
  await merge.click();
  await expect(log(page)).toContainText("answered 1. Merge");
  await say(page, "ask confirm");
  await ask.getByRole("button", { name: "Yes" }).click();
  await expect(log(page)).toContainText("answered true");
  await say(page, "ask editor");
  await expect(ask.getByRole("textbox")).toHaveValue("draft");
  await ask.getByRole("textbox").fill("two\nlines");
  await ask.getByRole("button", { name: "Answer" }).click();
  await expect(log(page)).toContainText("answered two");
  await say(page, "ask input");
  await ask.getByRole("button", { name: "Dismiss" }).click();
  await expect(log(page)).toContainText("answered nothing");
});

test("an extension's notices wrap, and only a warning outlasts its turn", async ({ page }, info) => {
  // Plain words, so that redaction leaves it whole.
  const path = "/var/folders/" + "longfolder".repeat(30);
  await begin(page, `/notify info Judge allowed ${path}`);
  const lines = log(page).locator(".mark-line");
  // The log cuts off what is wider than it, so each line is measured by itself.
  const fits = () => expect.poll(() => lines.evaluateAll((ls) => ls.filter((l) => l.scrollWidth > l.clientWidth).length)).toBe(0);
  await expect(lines.filter({ hasText: "Judge allowed" })).toBeVisible();
  await fits();
  await say(page, `notify warning Judge blocked ${path}`);
  await expect(log(page)).toContainText("told");
  await expect(lines.filter({ hasText: "Judge allowed" })).toHaveCount(0);
  await expect(lines.filter({ hasText: "Judge blocked" })).toHaveClass(/warn/);
  await fits();
  await checkView(page, info, "chat-notice");
});

test("a failure is said with its next step, and the next message goes on", async ({ page, allowed }, info) => {
  await begin(page, "crash");
  const bad = tab(page).getByRole("alert");
  await expect(bad.first()).toContainText("The turn was cut off");
  await expect(bad.first()).toContainText("Next step");
  await checkView(page, info, "chat-crashed");
  await say(page, "fail");
  await expect(bad.first()).toContainText("429 rate limit");
  await say(page, "untrusted");
  await expect(log(page)).toContainText("does not trust app yet");
  await expect(bad).toHaveCount(0);

  await say(page, "hold");
  await expect(doing(page)).toContainText("Running bash");
  allowed.push(/ERR_|Failed to (fetch|load)|status of 50/);
  await rig.restartServe();
  // The turn goes on under the next serve, and is stopped there.
  await expect(doing(page)).toContainText("Running bash");
  await expect(bad).toHaveCount(0);
  await tab(page).getByRole("button", { name: "Stop the turn" }).click();
  await expect(doing(page)).not.toContainText("Running bash");
  await say(page, "are you there");
  await expect(log(page)).toContainText("you said are you there");

  // A harness that is not installed says so, and the message is not lost.
  allowed.push(/status of 409/);
  await page.goto(rig.base + "/chats/new");
  await tab(page).getByLabel("Harness").selectOption("pi");
  await say(page, "nobody home");
  await expect(bad.first()).toContainText("Next step");
  await expect(box(page)).toHaveValue("nobody home");
  await checkView(page, info, "chat-no-harness");
});

test("a page left open over a restart of serve shows the whole reply once", async ({ page, allowed }) => {
  allowed.push(/ERR_|Failed to (fetch|load)|status of 50/);
  await begin(page, "slow 80");
  await expect(log(page)).toContainText("word3 ");
  const starts = () => fs.readFileSync(path.join(rig.home, "fakelead.log"), "utf8").match(/start pid/g).length;
  const n = starts();
  await rig.restartServe();
  await expect(log(page)).toContainText(/word0 word1 .*word40 /);
  await expect(log(page)).toContainText("word0 to word79");
  await expect(doing(page)).toContainText("Done, waiting for you");
  await expect(log(page).getByText("slow 80", { exact: true })).toHaveCount(1);
  await expect(log(page).getByText(/word0/)).toHaveCount(1);
  await expect(tab(page).getByRole("alert")).toHaveCount(0);
  expect(starts(), "another agent was started").toBe(n);
});

test("why the agent took no message shows on every page of the chat until it takes one", async ({ page, context, allowed }, info) => {
  const file = path.join(rig.home, "fakelead.refuse"), bad = (at) => tab(at).getByRole("alert");
  const words = "Add a page that lists the open orders. Show me the plan first.";
  const told = async (at) => {
    await expect(bad(at)).toHaveCount(1);
    await expect(bad(at)).toContainText(/did not take the message.*No API key found.*Next step.*send your message again/s);
    await expect(doing(at)).toContainText("did not take the message");
    await expect(tab(at)).not.toContainText("Nothing said yet");
  };
  allowed.push(/status of 409/);
  fs.writeFileSync(file, "No API key found for the provider.\n\nUse /login to log into a provider via OAuth or API key. See:\n  /opt/agent/install/releases/1.0.0/node_modules/@scope/coding-agent/docs/providers.md");
  try {
    await begin(page, words);
    await told(page);
    await expect(box(page)).toHaveValue(words);
    await checkView(page, info, "chat-refused");
    await page.reload();
    await told(page);
    await expect(box(page)).toHaveValue(words);
    if (info.project.name === "desktop") await expect(page.getByRole("group", { name: "Chats" }).getByRole("button", { name: /^Add a page/ }).first()).toContainText("failed", { timeout: 15_000 });
    const other = await context.newPage();
    await other.goto(page.url());
    await told(other);
    fs.rmSync(file);
    await tab(page).getByRole("button", { name: "Send", exact: true }).click();
    await expect(log(page)).toContainText("you said Add a page");
    await expect(box(page)).toHaveValue("");
    for (const at of [page, other]) await expect(bad(at)).toHaveCount(0);
    await other.close();

    // A later one is told once where he sent it, brought into view, and its words are text.
    await say(page, "run seq 80");
    await expect(log(page)).toContainText("done: 1");
    await expect(doing(page)).toContainText("Done, waiting for you");
    await log(page).evaluate((e) => { e.scrollTop = 0; });
    fs.writeFileSync(file, "No API key found for <b>it</b> with ghp_0123456789abcdefghij");
    await say(page, "one more");
    await told(page);
    await expect(bad(page)).toContainText("<b>it</b> with [redacted]");
    await expect(bad(page)).toBeInViewport({ ratio: 1 });
    await expect(box(page)).toHaveValue("one more");
    await checkView(page, info, "chat-refused-later");
  } finally {
    fs.rmSync(file, { force: true });
  }

  // A message that is too long says nothing of the agent.
  allowed.push(/status of 400/);
  await begin(page, "a".repeat(257 << 10));
  await expect(bad(page)).toHaveCount(1);
  await expect(bad(page)).toContainText("over 256 KiB");
  await expect(doing(page)).toContainText("Ready for your first message");
  await page.reload();
  await expect(doing(page)).toContainText("Ready for your first message");
  await expect(bad(page)).toHaveCount(0);
});

test("a chat closes to go on in a terminal, and opens here again", async ({ page }, info) => {
  await begin(page, "remember this");
  await expect(log(page)).toContainText("you said remember this");
  await expect(doing(page)).toContainText("Done, waiting for you");
  await tab(page).getByRole("button", { name: "Chat actions" }).click();
  await page.getByRole("menuitem", { name: "Close and go on in a terminal" }).click();
  const said = page.getByRole("dialog", { name: "Go on in a terminal" });
  await expect(said).toContainText("fakelead --session-id");
  await checkView(page, info, "chat-to-terminal");
  await page.keyboard.press("Escape");
  await expect(box(page)).toHaveCount(0);
  await tab(page).getByRole("button", { name: "Open it here again" }).click();
  await say(page, "and now");
  await expect(log(page)).toContainText("you said and now");
  await expect(log(page)).toContainText("you said remember this");
});

test("a plan is approved in the chat, its work shows beside it, and its result is approved there", async ({ page, allowed }, info) => {
  const steps = path.join(rig.root, "steps-" + info.project.name + ".yaml"), phone = info.project.name === "phone";
  const plan = (brief) => fs.writeFileSync(steps, `steps:
  - {id: build, layout: planned, brief: "soldier: ${brief} > ${info.project.name}.txt && git add -A && git commit -qm work && munsu done -m work"}
  - {id: polish, needs: [build], layout: planned, brief: "soldier: echo more > more-${info.project.name}.txt && git add -A && git commit -qm more && munsu done -m more"}
`);
  plan("echo one");
  await begin(page, "run munsu plan --project app -m 'Ship <b>it</b>' --file " + steps + " --json");
  const cards = tab(page).getByRole("region", { name: /^Plan plan-/ });
  await expect(cards).toHaveCount(1);
  await expect(cards).toContainText("Ship <b>it</b>");
  await expect(cards).toContainText("waits for your approval");
  // One after another, each number is one step, whose layout and brief are one press away.
  await expect(cards.locator(".plan-steps > li")).toHaveCount(2);
  const polish = cards.locator(".plan-steps > li").nth(1);
  await expect(polish.locator("pre")).toBeHidden();
  await polish.locator("summary").click();
  await expect(polish).toContainText(/polish.*layout planned.*echo/s);
  await polish.locator("summary").click();
  await expect(doing(page)).toContainText("1 thing waits on you");
  await expect(page).toHaveTitle(/^\(1\) /, { timeout: 15_000 });
  await checkView(page, info, "chat-plan");
  // The header's items share a centre, and a step's number its name's, from the goal's left edge.
  const head = tab(page).locator(".chat-head"), name_ = cards.locator(".plan-steps summary b").first();
  const centres = await Promise.all([doing(page), head.getByRole("button", { name: "Show it" }), head.locator(".chip"), head.getByRole("button", { name: "Chat actions" })].map(middle));
  expect(Math.max(...centres) - Math.min(...centres), "chat header " + centres).toBeLessThanOrEqual(1);
  const number = await cards.locator(".plan-steps summary").first().evaluate((s) => {
    const n = getComputedStyle(s, "::before"), r = s.getBoundingClientRect();
    return { text: n.content, left: r.left + parseFloat(getComputedStyle(s).paddingLeft) };
  });
  expect(number.text).toContain("counter(step)");
  expect(Math.abs(number.left - await left(cards.locator(".goal")))).toBeLessThanOrEqual(1);
  expect(await name_.evaluate((b) => b.closest("li").getBoundingClientRect().left - b.closest("ol").getBoundingClientRect().left)).toBe(0);

  // The plan changes under the page: a yes to the old one is refused and the new one is shown.
  const [, name] = /plan (plan-\w+)/i.exec(await cards.getAttribute("aria-label"));
  const { digest } = JSON.parse(fs.readFileSync(path.join(rig.home, "fakelead.log"), "utf8").split(" ran munsu plan").at(-1).match(/\{[^}]*\}/)[0]);
  plan("echo two");
  allowed.push(/status of 409/);
  await page.route("**/ui/chats/*/plan", async (route) => {
    rig.munsu("plan", "--project", "app", "-m", "Ship it all", "--file", steps, "--name", name, "--digest", digest);
    await route.continue();
  }, { times: 1 });
  await cards.getByRole("button", { name: "Approve", exact: true }).click();
  await expect(cards.first()).toContainText("no longer the plan you were shown");
  await expect(cards).toHaveCount(2);
  await expect(cards.first()).toContainText("replaced");
  await expect(cards.last()).toContainText("Ship it all");
  await cards.last().getByRole("button", { name: "Approve", exact: true }).dblclick();
  await expect(cards.last().locator(".card-head")).toContainText("approved");
  await expect(cards.getByRole("button", { name: "Approve", exact: true })).toHaveCount(0);
  await expect(log(page).locator(".msg.you").filter({ hasText: "I approve plan" })).toHaveCount(1);
  await expect(log(page)).toContainText("you said I approve plan");

  // His yes reads as a line, and opens to what the agent got.
  const yes = log(page).locator(".msg.you").filter({ hasText: "I approve plan" });
  await expect(yes).toHaveText(new RegExp("^You approved " + name));
  await expect(yes.locator("pre")).toBeHidden();
  await checkView(page, info, "chat-plan-answered");
  await yes.locator("summary").click();
  const sent = await yes.locator("pre").innerText(), run = /munsu formula run .* --digest \w+/.exec(sent)[0];
  expect(fs.readFileSync(path.join(rig.home, "fakelead.log"), "utf8")).toContain("took " + sent + "\n");
  // Nothing he writes himself reads so, however alike it is.
  await say(page, sent + "\nand more");
  await expect(log(page).locator(".msg.you").last()).toContainText("and more");
  await expect(log(page).locator(".msg.you").last().locator("summary")).toHaveCount(0);
  await expect(log(page)).toContainText("and more", { timeout: 15_000 });
  await say(page, "run " + run + " --json");
  const work = tab(page).getByRole("complementary", { name: "Work of this chat" });
  await expect(work).toBeVisible({ timeout: 15_000 });
  if (phone) await work.getByRole("button", { name: /^Work/ }).click();
  await expect(work.getByRole("region", { name: "Run Ship it all" })).toContainText("polish");
  await expect(cards.last().locator(".card-head")).toContainText("has its run");
  await expect(work.getByRole("button", { name: /^Talk to / }).first()).toBeVisible({ timeout: 60_000 });
  await expect(doing(page)).toContainText("its work goes on");
  await checkView(page, info, "chat-work");
  // The words of the Work line stand on one line, those in its chip too.
  expect(await work.locator(".work-head").evaluate((head) => {
    const mark = document.createElement("i");
    mark.style.display = "inline-block";
    return new Set([...head.querySelectorAll(":scope > :is(b, .muted, .chip)")].map((e) => { e.prepend(mark); const y = mark.getBoundingClientRect().bottom; mark.remove(); return y; })).size;
  })).toBe(1);

  // The card of the result is there before what it says of the files, which then makes it longer.
  let read;
  const held = new Promise((r) => { read = r; });
  await page.route("**/ui/chats/*/results/*", async (route) => { await held; await route.continue(); }, { times: 1 });
  await log(page).evaluate((e) => { e.scrollTop = e.scrollHeight; });
  const result = tab(page).getByRole("region", { name: "Result of Ship it all" });
  await expect(result).toBeVisible({ timeout: 120_000 });
  await expect(result).toContainText("Reading what changed");
  await expect(log(page)).toContainText("the run is awaiting your approval of");
  await expect(doing(page)).toContainText("1 thing waits on you");
  read();
  await expect(result).toContainText("2 files changed");
  await expect.poll(() => below(page)).toBeLessThan(2);
  await expect(result).toContainText("waits for your approval");
  await expect(result).not.toContainText("merge --no-ff");
  const merge = result.getByRole("button", { name: "Merge into main" });
  await expect(merge).toHaveCount(0);
  const proof = result.getByRole("list", { name: "Checks and reviews" });
  await expect(proof.locator("li")).toHaveText(["munsu checked this exact result, passed: readme", "2 of 2 review votes passed, each on one step"]);
  await expect(proof.locator(".warn")).toHaveCount(0);
  await expect(result.locator(".fold dl")).toBeHidden();
  await result.getByText("By step", { exact: true }).click();
  await expect(result.locator(".fold dl")).toContainText(/build \w{7}1 of 1 reviewers passed it/);
  await result.getByText("By step", { exact: true }).click();
  if (phone) await work.getByRole("button", { name: /^Work/ }).click();
  await checkView(page, info, "chat-result");
  // What waits is one press away, however far up it is.
  await log(page).evaluate((e) => { e.scrollTop = 0; });
  await tab(page).getByRole("button", { name: "Show it" }).click();
  await expect(result.getByRole("button", { name: "Approve result" })).toBeInViewport({ ratio: 1 });
  await expect(result.getByRole("button", { name: "Approve result" })).toBeFocused();
  const dirty = path.join(rig.repo, "dirty.txt");
  fs.writeFileSync(dirty, "x");
  await result.getByRole("button", { name: "Approve result" }).click();
  await expect(tab(page).getByRole("button", { name: "Show it" })).toHaveCount(0);
  // What must be known before the merge is above its command, and what is for later below.
  await expect(result).toContainText(/uncommitted.*merge --no-ff.*once it is merged.*branch -D/, { timeout: 15_000 });
  await expect(result.getByLabel("Merge command")).toBeHidden();
  // Refused, it says why and what to do, and the button is there for when that is done.
  allowed.push(/status of 409/);
  const tip = () => rig.git("rev-parse", "main"), was = tip();
  await merge.click();
  await expect(result).toContainText("1 uncommitted or untracked files", { timeout: 15_000 });
  await expect(result).toContainText("then merge again");
  // The note it had of that gives way, so the reason is read once.
  await expect.poll(async () => (await result.innerText()).split("uncommitted or untracked files").length - 1).toBe(1);
  await checkView(page, info, "chat-result-refused");
  expect(tip()).toBe(was);
  fs.rmSync(dirty);
  await expect(result.getByRole("button", { name: "Approve result" })).toHaveCount(0);
  await expect(work).toHaveCount(0);
  // The agent hears of it with nothing typed.
  await expect(log(page).locator(".msg:not(.you)").filter({ hasText: /its result \w{40} is approved/ })).toHaveCount(1);
  await expect(doing(page)).toContainText("Done, waiting for you");
  await checkView(page, info, "chat-result-approved");
  await merge.click();
  await expect(result.locator(".card-head")).toContainText("merged", { timeout: 30_000 });
  await expect(merge).toHaveCount(0);
  await expect(result).not.toContainText("merge --no-ff");
  // That it is merged is said in words, and the command that clears up is a tap away.
  await expect(result).toContainText("merged into main");
  await expect(result).not.toContainText(/[0-9a-f]{40}/);
  const spare = result.getByLabel("Cleanup command");
  await expect(spare).toBeHidden();
  await result.getByText("Delete the run's branch in a terminal").click();
  await expect(spare).toContainText(/branch -D munsu\/run-/);
  await result.getByText("Delete the run's branch in a terminal").click();
  expect(rig.git("rev-parse", "main^1")).toBe(was);
  await expect(log(page).locator(".msg:not(.you)").filter({ hasText: /its result \w{40} is merged into main as/ })).toHaveCount(1, { timeout: 15_000 });
  await checkView(page, info, "chat-result-merged");
  // The cards stay where they arose.
  await say(page, "what now");
  await expect(log(page)).toContainText("you said what now");
  await page.reload();
  await expect(log(page).locator(".entry").last()).toContainText("you said what now");
  await expect(cards).toHaveCount(2);
  await result.getByRole("button", { name: "See the diff" }).click();
  await expect(tab(page)).toContainText(info.project.name + ".txt");
});

test("a result nobody checked or reviewed says so on its card", async ({ page }, info) => {
  const name = info.project.name, layouts = path.join(rig.munsuHome, "layouts"), formulas = path.join(rig.munsuHome, "formulas");
  fs.writeFileSync(path.join(layouts, "bare.yaml"), fs.readFileSync(path.join(layouts, "planned.yaml"), "utf8").replace("name: planned", "name: bare") + "review_on_demand: true\n");
  fs.mkdirSync(formulas, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(formulas, "page-" + name + ".yaml"), `name: page-${name}
steps:
  - {id: write, layout: bare, brief: "soldier: echo ${name} > ${name}.txt && git add -A && git commit -qm work && munsu done -m work"}
  - {id: look, kind: approval, of: write}
`, { mode: 0o600 });
  await begin(page, "run munsu formula run page-" + name + " --project docs --json");
  const given = /"id": "([0-9a-f-]{36})"/;
  await expect(log(page)).toContainText(given);
  const id = given.exec(await log(page).textContent())[1];
  let look;
  await rig.waitFor("a hand-in to look at", 60_000, () => (look = rig.json("formula", "status", id).steps.find((s) => s.id === "look")).sha);
  const asked = rig.json("formula", "approve", id, "look", "--task", look.task, "--sha", look.sha, "--revision", "0");
  rig.munsu("formula", "confirm", id, "look", "--request", asked.id);
  const result = tab(page).getByRole("region", { name: "Result of page-" + name }), proof = result.getByRole("list", { name: "Checks and reviews" });
  await expect(proof.locator("li.warn")).toHaveText(["No check of this result is on record", "Not passed by a reviewer: write"], { timeout: 60_000 });
  await expect(proof.locator("li")).toHaveCount(2);
  await result.getByText("By step", { exact: true }).click();
  await expect(result.locator(".fold dl")).toContainText(/not reviewed; an approval let it in\s*not checked alone/);
  await checkView(page, info, "chat-result-bare");
});

// aligned checks a board as it is drawn: no row runs over it, each step stands on the first line of its
// row, each joins the tracks of what it waits on, rows touch, so that a track has no gap, and a mark is
// set off in the colour it stands on.
async function aligned(work) {
  const faults = await work.evaluate((aside) => {
    const out = [], list = aside.querySelector(".work-list"), mid = (r) => r.top + r.height / 2;
    // lineOf is the middle of the first line of e.
    const lineOf = (e) => { const r = document.createRange(); r.selectNodeContents(e); return mid(r.getClientRects()[0]); };
    if (list.scrollWidth > list.clientWidth) out.push("the board scrolls sideways");
    const edge = aside.getBoundingClientRect().right;
    for (const e of list.querySelectorAll("*")) if (e.getBoundingClientRect().right > edge + 1) out.push(e.className + " runs over the board");
    // A tab's body lies over its pane, not in it, so the colour under the board is found by place.
    const at = list.getBoundingClientRect(), ground = document.elementsFromPoint(at.left + 1, at.top + 1).filter((e) => !aside.contains(e))
      .map((e) => getComputedStyle(e).backgroundColor).find((c) => c !== "rgba(0, 0, 0, 0)");
    for (const b of list.querySelectorAll(".badge")) if (!getComputedStyle(b).boxShadow.startsWith(ground)) out.push("a mark's ring is not the colour under it");
    for (const ol of list.querySelectorAll("ol")) {
      const rows = [...ol.children];
      rows.forEach((li, i) => {
        const r = li.getBoundingClientRect(), svg = li.querySelector("svg").getBoundingClientRect(), badge = li.querySelector(".at .badge"), name = li.querySelector(".work-step > b, .fold > span");
        if (i && Math.abs(rows[i - 1].getBoundingClientRect().bottom - r.top) > 1) out.push("a gap over row " + i);
        if (Math.abs(svg.height - r.height) > 1) out.push("tracks shorter than row " + i);
        if (badge && Math.abs(mid(badge.getBoundingClientRect()) - lineOf(name)) > 1) out.push(name.textContent + " is off its mark");
        if (name && name.getBoundingClientRect().left < svg.right) out.push(name.textContent + " is over the tracks");
        // What leaves a row at its foot is what enters the next at its head.
        const xs = (at, end) => [...new Set([...at.querySelectorAll(".tracks > svg > *")].flatMap((l) => {
          if (l.tagName === "line") return end === "foot" ? (l.getAttribute("y2") === "100%" ? [+l.getAttribute("x1")] : []) : (l.getAttribute("y1") === "0" ? [+l.getAttribute("x1")] : []);
          return end === "head" ? [parseFloat(l.getAttribute("d").slice(1))] : [];
        }))].sort((a, b) => a - b).join();
        if (i && xs(rows[i - 1], "foot") !== xs(li, "head")) out.push("tracks break over row " + i + ": " + xs(rows[i - 1], "foot") + " | " + xs(li, "head"));
      });
      // A step's name is under its run's, and a state ends where the run's does or keeps the room of a menu.
      const above = ol.parentElement.querySelector(".nav"), plain = !ol.querySelector(".side > .ib"), names = [...ol.querySelectorAll(".work-step > b")].map((e) => e.getBoundingClientRect().left);
      if (Math.max(...names) - Math.min(...names) > 1 || !ol.querySelector(".tracks path") && Math.abs(names[0] - above.querySelector(".name").getBoundingClientRect().left) > 1) out.push("names begin apart from their run's: " + names);
      const ends = [...ol.querySelectorAll(".side > .chip, .side > .state")].map((e) => e.getBoundingClientRect().right);
      for (const p of ol.querySelectorAll("li > p:not(.sr)")) if (Math.abs(p.getBoundingClientRect().right - above.querySelector(".chip").getBoundingClientRect().right) > 1) out.push("a line ends apart from the run's state: " + p.textContent);
      if (Math.max(...ends) - Math.min(...ends) > 1) out.push("states end apart: " + ends);
      if (plain && Math.abs(ends[0] - above.querySelector(".chip").getBoundingClientRect().right) > 1) out.push("states end apart from their run's: " + ends[0]);
    }
    return out;
  });
  expect(faults).toEqual([]);
}

test("the board beside a chat follows its work from the plan to the end", async ({ page }, info) => {
  const name = info.project.name, phone = name === "phone", steps = path.join(rig.root, "board-" + name + ".yaml");
  const gate = (id) => path.join(rig.root, "go-" + name + "-" + id), go = (id) => fs.writeFileSync(gate(id), "");
  const step = (id, needs, says = "") => `  - {id: ${id}, needs: [${needs}], layout: planned, brief: "soldier: ${says}until test -e ${gate(id)}; do sleep 0.1; done; echo ${id} > ${id}-${name}.txt && git add -A && git commit -qm ${id} && munsu done -m ${id}"}\n`;
  const wide = [1, 2, 3, 4, 5, 6].map((n) => "a-rather-long-name-of-parallel-step-" + n);
  const said = "reads every one of the pages that name the old address, " + "and then some more ".repeat(4);
  fs.writeFileSync(steps, "steps:\n" + step("one", "") + step("two", "one") + wide.map((id, i) => step(id, "two", i ? "" : "munsu status -m '" + said + "' --percent 40; ")).join("") + step("join", wide.join(", ")));
  await begin(page, "run munsu plan --project app -m 'A board with a goal that is far too long for one line of it' --file " + steps);
  const work = tab(page).getByRole("complementary", { name: "Work of this chat" }), at = (id) => work.locator(`[data-step="${id}"]`);
  await expect(work).toBeVisible({ timeout: 15_000 });
  // The folded board has the run's line, one line however long its words are.
  const line = work.locator(".progress"), head = work.getByRole("button", { name: /^Work/ }), told = async (text) => {
    await expect(line).toHaveText(text, { timeout: 60_000 });
    const box = await line.evaluate((e) => ({ high: e.clientHeight, over: e.getBoundingClientRect().right - e.closest("aside").getBoundingClientRect().right, last: e.lastChild.scrollWidth - e.lastChild.clientWidth }));
    // Folded beside the chat, it is as narrow as the board's name and breaks.
    const beside = !phone && await head.getAttribute("aria-expanded") === "false";
    expect([beside || box.high <= 20, box.over <= 0, box.last <= 0], JSON.stringify(box)).toEqual([true, true, true]);
  };
  if (!phone) await head.click();
  await told(/^A board with a goal.*waits for your approval9 steps$/);
  expect((await work.boundingBox()).width).toBeLessThan(phone ? 390 : 260);
  await checkView(page, info, "board-plan-folded");
  await head.click();
  await told("9 steps");
  // The card's waves: what can run at the same time is one number.
  const waves = tab(page).locator(".plan-steps > li");
  await expect(waves).toHaveCount(4);
  await expect(waves.nth(2)).toContainText("6 can run at the same time");
  await expect(waves.nth(2).locator("li")).toHaveCount(6);
  await expect(waves.nth(3)).not.toContainText("after");
  const order = () => work.locator("ol > li").evaluateAll((rows) => rows.map((r) => r.dataset.step || r.innerText.trim().replace(/\s+/g, " ")));
  await expect.poll(order).toEqual(["Now waits for your approval", "To come", "one", "two", ...wide, "join"]);
  await expect(at("two")).toContainText(/not started.*after one/s);
  await aligned(work);
  await checkView(page, info, "board-plan");
  // However much a step waits on, its name is whole.
  expect(await tab(page).locator(".plan-steps summary > b").last().evaluate((e) => e.getClientRects().length + " " + (e.offsetHeight < 30))).toBe("1 true");
  // The plan's row leads to its card, which alone has the answer.
  await work.getByRole("region", { name: /^Plan A board/ }).getByRole("button").click();
  const approve = tab(page).getByRole("button", { name: "Approve", exact: true });
  await expect(approve).toBeInViewport({ ratio: 1 });
  await approve.click();
  await expect.poll(order).toContain("Now approved, your agent starts it");
  const yes = log(page).locator(".msg.you.answer");
  await expect(yes).toHaveCount(1);
  await say(page, "run " + /munsu formula run .* --digest \w+/.exec(await yes.locator("pre").textContent())[0]);

  await expect.poll(order).toEqual(["Now", "one", "To come", "two", ...wide, "join"]);
  await expect(at("one")).toContainText("running");
  go("one");
  await expect(at("two")).toHaveAttribute("data-part", "now", { timeout: 60_000 });
  expect(await order()).toEqual(["one", "Now", "two", "To come", ...wide, "join"]);
  go("two");
  await expect(work.locator('[data-part="now"]')).toHaveCount(6, { timeout: 60_000 });
  await told("2 of 9 done · 6 running");
  // What finished folds to one row, and opens.
  expect(await order()).toEqual(["2 steps finished", "Now", ...wide, "To come", "join"]);
  await expect(at(wide[0]).locator(".said")).toContainText("reads every one of the pages");
  // What it reported is under its name, not beside it.
  expect(await at(wide[0]).locator(".said").evaluate((e) => e.getBoundingClientRect().top - e.previousElementSibling.getBoundingClientRect().bottom)).toBeGreaterThanOrEqual(-1);
  await aligned(work);
  // A row whose step takes all the room shows no separator with no formula before it.
  if (info.project.name === "desktop") expect(await page.locator(".tree .nm").evaluateAll((names) => names.map((n) => {
    const seen = (e, end) => { const a = n.getBoundingClientRect(), b = e.getBoundingClientRect(); return b.top < a.bottom - 2 && b.bottom > a.top + 2 && b.right - end > a.left + 2; };
    return [n.textContent, seen(n.firstElementChild, 12), seen(n.querySelector(".dot-sep"), 0)];
  }).filter(([, formula, dot]) => formula !== dot))).toEqual([]);
  await checkView(page, info, "board-wide");
  const fold = work.getByRole("button", { name: "2 steps finished" });
  await expect(fold).toHaveAttribute("aria-expanded", "false");
  await fold.focus();
  await page.keyboard.press("Enter");
  await expect(fold).toHaveAttribute("aria-expanded", "true");
  expect(await order()).toEqual(["2 steps finished", "one", "two", "Now", ...wide, "To come", "join"]);
  await aligned(work);
  await checkView(page, info, "board-open");
  wide.forEach(go);
  await expect(at("join")).toHaveAttribute("data-part", "now", { timeout: 90_000 });
  await expect(work.getByRole("button", { name: "8 steps finished" })).toBeVisible();
  go("join");
  await expect.poll(order, { timeout: 60_000 }).toContain("Now the result waits for your approval");
  await told("9 of 9 done");
  await aligned(work);
  await head.click();
  await told(/the result waits for your approval9 of 9 done$/);
  await checkView(page, info, "board-done-folded");
});

test("a step whose agent ended needs you, and a failed one says what it holds up", async ({ page }, info) => {
  const name = info.project.name, steps = path.join(rig.root, "fails-" + name + ".yaml");
  fs.writeFileSync(steps, `steps:\n  - {id: check, layout: planned, brief: "soldier: exit 1"}\n  - {id: ship, needs: [check], layout: planned, brief: "soldier: exit 1"}\n`);
  await begin(page, "run munsu plan --project app -m 'One that fails' --file " + steps);
  const work = tab(page).getByRole("complementary", { name: "Work of this chat" }), at = (id) => work.locator(`[data-step="${id}"]`);
  await tab(page).getByRole("button", { name: "Approve", exact: true }).click();
  const yes = log(page).locator(".msg.you.answer");
  await expect(yes).toHaveCount(1);
  const run = /munsu formula run plan-(\w+) .* --digest \w+/.exec(await yes.locator("pre").textContent());
  await say(page, "run " + run[0]);
  if (name === "phone") await work.getByRole("button", { name: /^Work/ }).click();
  // The run still calls it running; its only agent is gone.
  await expect(at("check").locator(".side")).toContainText("needs you", { timeout: 60_000 });
  await expect(at("check")).toContainText("soldier-1 exited");
  await expect(work.locator(".progress")).toHaveText("1 needs you: check0 of 2 done");
  // A plan that has its run is its goal, over the rest.
  const card = tab(page).locator(".plan-card");
  await expect(card.locator(".plan-steps")).toBeHidden();
  await card.locator(".plan-over > summary").click();
  await expect(card.locator(".plan-steps > li")).toHaveCount(2);
  await aligned(work);
  await checkView(page, info, "board-step-needs");
  rig.munsu("stop", rig.json("ls").tasks.find((t) => t.id.startsWith(run[1])).id, "--discard");
  await expect(at("check").locator(".side")).toContainText("failed", { timeout: 30_000 });
  await expect(at("ship")).toContainText(/blocked.*check failed/s);
  await expect(work).toContainText("stopped by a failure");
  await aligned(work);
  await checkView(page, info, "board-failed");
  // Later it is folded, and says so.
  await page.reload();
  await expect(work.getByRole("button", { name: /^Work/ })).toHaveAttribute("aria-expanded", "false");
  await expect(work.getByRole("button", { name: /^Work/ })).toContainText("1 failed");
  await expect(work.locator(".progress")).toHaveText("One that fails1 failed: check0 of 2 done · 1 blocked");
  // Beside the chat its counts break where the board ends, and none from its word.
  expect(await work.locator(".counts > span").evaluateAll((all) => all.map((e) => e.getClientRects().length))).toEqual([1, 1]);
  if (info.project.name !== "phone") expect(await work.locator(".counts").evaluate((e) => e.scrollWidth - e.clientWidth)).toBeLessThanOrEqual(0);
  await checkView(page, info, "board-failed-folded");
});

test("the folded board cuts no run's name to a stump, and keeps the step that holds it up", async ({ page }, info) => {
  const name = info.project.name, phone = name === "phone", steps = path.join(rig.root, "stump-" + name + ".yaml");
  const gate = path.join(rig.root, "stump-go-" + name);
  const step = (id, needs, does) => `  - {id: ${id}, needs: [${needs}], layout: planned, brief: "soldier: ${does}"}\n`;
  fs.writeFileSync(steps, "steps:\n" + step("login", "", "exit 1") + step("styles", "", "until test -e " + gate + "; do sleep 0.1; done; exit 1") + step("tests", "login", "exit 1") + step("docs", "login", "exit 1"));
  const work = tab(page).getByRole("complementary", { name: "Work of this chat" }), head = work.getByRole("button", { name: /^Work/ });
  const run = async (goal, n) => {
    await say(page, "run munsu plan --project app -m '" + goal + "' --file " + steps);
    await tab(page).getByRole("button", { name: "Approve", exact: true }).click();
    const yes = log(page).locator(".msg.you.answer");
    await expect(yes).toHaveCount(n);
    const said = /munsu formula run plan-(\w+) .* --digest \w+/.exec(await yes.last().locator("pre").textContent());
    await say(page, "run " + said[0]);
    if (await head.getAttribute("aria-expanded") === "true") await head.click();
    const line = (text, count) => expect(work.locator(".work-head > .progress").filter({ hasText: text })).toHaveCount(count, { timeout: 60_000 });
    await line(/needs you: login0 of 4 done · 1 running$/, 1);
    rig.munsu("stop", rig.json("ls").tasks.find((t) => t.id.startsWith(said[1]) && t.id.endsWith(".1")).id, "--discard");
    await line(/1 failed: login0 of 4 done · 1 running · 2 blocked$/, n);
  };
  // Of each line: how wide its name shows, whether it or its step is cut, and how high it is.
  const lines = () => work.locator(".work-head > .progress").evaluateAll((all) => all.map((e) => {
    // A part of a pixel over already draws the dots, which scrollWidth does not tell.
    const name = e.querySelector(".name"), stuck = e.querySelector(".stuck"), cut = (x) => {
      const text = document.createRange();
      text.selectNodeContents(x);
      return text.getBoundingClientRect().width > x.getBoundingClientRect().width + 0.01;
    };
    return { wide: name.clientWidth, stump: name.clientWidth > 1 && cut(name) && name.clientWidth < 80, step: !cut(stuck), one: e.clientHeight <= 20 };
  }));
  await begin(page, "hello");
  await run("A goal too long to stand beside what holds its run up", 1);
  const [only] = await lines();
  expect(only).toMatchObject({ stump: false, step: true });
  // Its name is read all the same.
  await expect(head).toHaveAccessibleName(/A goal too long/);
  if (phone) expect([only.wide <= 1, only.one]).toEqual([true, true]);
  await checkView(page, info, "board-held");
  // Several runs are told apart by name.
  await run("Another goal as long, to be told from the first one", 2);
  for (const l of await lines()) {
    expect(l).toMatchObject({ stump: false, step: true });
    expect(l.wide).toBeGreaterThanOrEqual(80);
    if (phone) expect(l.one).toBe(true);
  }
  await checkView(page, info, "board-held-two");
  fs.writeFileSync(gate, "");
});

test("what waits on you is on the board too, and is answered once", async ({ page, context }, info) => {
  const name = info.project.name, phone = name === "phone", file = (n) => path.join(rig.root, "waits-" + n + "-" + name + ".yaml");
  for (const n of ["first", "second"]) fs.writeFileSync(file(n), "steps:\n  - {id: " + n + ', layout: planned, brief: "soldier: echo ' + n + " > " + n + "-" + name + '.txt && git add -A && git commit -qm x && munsu done -m x"}\n');
  await begin(page, "run munsu plan --project app -m 'The first of two' --file " + file("first"));
  const work = tab(page).getByRole("complementary", { name: "Work of this chat" }), needs = work.getByRole("region", { name: "Needs you" });
  await tab(page).getByRole("button", { name: "Approve", exact: true }).click();
  const yes = log(page).locator(".msg.you.answer");
  await expect(yes).toHaveCount(1);
  await say(page, "run " + /munsu formula run .* --digest \w+/.exec(await yes.locator("pre").textContent())[0]);
  await expect(tab(page).getByRole("region", { name: "Result of The first of two" })).toBeVisible({ timeout: 120_000 });
  await say(page, "run munsu plan --project app -m 'The second of two' --file " + file("second"));
  await expect(doing(page)).toContainText("2 things wait on you", { timeout: 15_000 });
  // The window's title counts the other chats of the rig as well.
  const counted = async () => +(/^\((\d+)\)/.exec(await page.title())?.[1] || 0);
  await expect(work.getByRole("button", { name: /^Work/ })).toContainText("2 need you");
  let before;
  await expect.poll(async () => { const was = before; before = await counted(); return was === before && before >= 2; }, { intervals: [2500] }).toBe(true);
  if (phone) await work.getByRole("button", { name: /^Work/ }).click();
  await expect(needs.getByRole("button")).toHaveCount(2);

  // Two windows answer at once: the agent gets the first, and the other is told.
  await say(page, "ask select");
  const other = await context.newPage(), ask = (at) => at.getByRole("group", { name: "The agent asks: Sure?" });
  await other.goto(page.url());
  await expect(ask(log(other))).toBeVisible();
  // A board beside the chat has the question itself; one above it has a row for it, so it shows once.
  const row = needs.getByRole("button", { name: /^Sure\?/ });
  await expect(ask(phone ? log(page) : needs)).toBeVisible();
  await expect(ask(tab(page))).toHaveCount(phone ? 1 : 2);
  await expect(row).toHaveCount(phone ? 1 : 0);
  await expect(doing(page)).toContainText("3 things wait on you");
  await expect(work.getByRole("button", { name: /^Work/ })).toContainText("3 need you");
  await expect.poll(counted).toBe(before + 1);
  await aligned(work);
  await checkView(page, info, "board-needs");
  let release;
  const late = new Promise((r) => { release = r; });
  await other.route("**/ui/chats/*/answer", async (route) => { await late; await route.continue(); });
  const crossed = other.waitForRequest("**/ui/chats/*/answer");
  await ask(log(other)).getByRole("button", { name: "Block" }).click();
  await crossed;
  await ask(phone ? log(page) : needs).getByRole("button", { name: "Allow" }).click();
  await expect(log(page)).toContainText("answered Allow");
  await expect(ask(tab(page))).toHaveCount(0);
  await expect(row).toHaveCount(0);
  await expect(ask(tab(other))).toHaveCount(0);
  release();
  await expect(tab(other)).toContainText("answered already, here or in another window");
  await expect(log(other)).toContainText("answered Allow");
  expect((await log(other).innerText()).match(/answered (Allow|Block)/g)).toEqual(["answered Allow"]);
  await checkView(other, info, "chat-late-answer");
  await other.close();
  await expect(doing(page)).toContainText("2 things wait on you");

  // Above the chat, as in a narrow window too, each row leads to its own question, however far up he is.
  await say(page, "ask confirm select");
  const size = page.viewportSize(), exact = (n) => tab(page).getByRole("group", { name: "The agent asks: " + n, exact: true });
  if (!phone) {
    await page.setViewportSize({ width: 1000, height: size.height });
    await work.getByRole("button", { name: /^Work/ }).click();
  }
  for (const [title, first, button] of [[/^Sure\? 2/, "Sure? 2", "Allow"], [/^Sure\?(?! 2)/, "Sure?", "Yes"]]) {
    await log(page).evaluate((e) => { e.scrollTop = 0; });
    await needs.getByRole("button", { name: title }).click();
    await expect(exact(first)).toHaveCount(1);
    await expect(exact(first).getByRole("button", { name: button })).toBeFocused();
    await expect(exact(first).getByRole("button", { name: button })).toBeInViewport({ ratio: 1 });
  }
  await checkView(page, info, "board-asks-rows");
  if (!phone) await page.setViewportSize(size);

  // Answered in the chat it leaves the board.
  await log(page).getByRole("button", { name: "Yes" }).click();
  await expect(log(page)).toContainText("answered true");
  await expect(exact("Sure?")).toHaveCount(0);
  await expect(exact("Sure? 2")).toHaveCount(phone ? 1 : 2);
  await expect(needs.getByRole("button", { name: /^Sure\?/ })).toHaveCount(phone ? 1 : 0);
  await exact("Sure? 2").last().getByRole("button", { name: "Block" }).click();
  await expect(exact("Sure? 2")).toHaveCount(0);
  await expect(needs.getByRole("button")).toHaveCount(2);

  // A plan and a result have their answer on their card, where the board leads.
  await needs.getByRole("button", { name: /^The first of two/ }).click();
  await expect(tab(page).getByRole("button", { name: "Approve result" })).toBeInViewport({ ratio: 1 });
  await needs.getByRole("button", { name: /^The second of two/ }).click();
  await expect(tab(page).getByRole("button", { name: "Approve", exact: true })).toBeInViewport({ ratio: 1 });

  // A closed chat asks nothing.
  await tab(page).getByRole("button", { name: "Chat actions" }).click();
  await page.getByRole("menuitem", { name: "Close and go on in a terminal" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Close", exact: true }).last().click();
  await expect(doing(page)).toContainText("Closed");
  await expect(needs).toHaveCount(0);
  await expect(work.getByRole("button", { name: /^Work/ })).not.toContainText("need");
});

test("a plan is declined with a reason", async ({ page }, info) => {
  const steps = path.join(rig.root, "no-" + info.project.name + ".yaml");
  fs.writeFileSync(steps, "steps: [{id: a, layout: planned, brief: x}]\n");
  await begin(page, "run munsu plan --project app -m 'Rewrite it' --file " + steps);
  const card = tab(page).getByRole("region", { name: /^Plan plan-/ });
  // The very words of a no, said before he gives it, stay his own message.
  const words = "I decline plan " + /plan-\w+/.exec(await card.getAttribute("aria-label"))[0] + " at digest " + await card.locator("code").getAttribute("title") + ". Do not run it.\nWhy: too big";
  await say(page, words);
  await expect(log(page)).toContainText("you said I decline plan");
  await card.getByRole("button", { name: "Decline…" }).click();
  await card.getByRole("textbox", { name: "Why not" }).fill("too big");
  await checkView(page, info, "chat-plan-decline");
  await card.getByRole("button", { name: "Decline the plan" }).click();
  await expect(card.locator(".card-head")).toContainText("declined");
  await expect(card).toContainText("You said: too big");
  const no = log(page).locator(".msg.you.answer");
  await expect(no.locator("summary")).toContainText(/You declined plan-\w+: too big/);
  await no.locator("summary").click();
  await expect(no.locator("pre")).toHaveText(words);
  await expect(log(page).locator(".msg.you:not(.answer)").filter({ hasText: "I decline plan" })).toHaveCount(1);
  await expect(card.getByRole("button")).toHaveCount(0);
});

test("the message box stays above a keyboard the browser lays over the page", async ({ page }, info) => {
  test.skip(info.project.name !== "phone", "a phone's keyboard");
  // Chromium shrinks the page itself, so the smaller visual viewport of Safari is played.
  await page.addInitScript(() => {
    const v = new EventTarget();
    Object.assign(v, { scale: 1, height: innerHeight });
    Object.defineProperty(window, "visualViewport", { value: v });
  });
  await begin(page, "hello");
  await expect(log(page)).toContainText("you said hello");
  const size = page.viewportSize().height, bottom = () => box(page).evaluate((e) => e.getBoundingClientRect().bottom);
  const keyboard = (h) => page.evaluate((height) => { visualViewport.height = height; visualViewport.dispatchEvent(new Event("resize")); }, size - h);
  await keyboard(330);
  expect(await bottom()).toBeLessThanOrEqual(size - 330);
  await checkView(page, info, "chat-keyboard");
  await keyboard(0);
  expect(await bottom()).toBeGreaterThan(size - 330);
});

test("an agent of the chat's work is opened, messaged and stopped from beside the chat", async ({ page }, info) => {
  const id = "side." + info.project.name, work = tab(page).getByRole("complementary", { name: "Work of this chat" });
  await begin(page, "run munsu start " + id + " --project app -m 'Say hello.'");
  const chat = page.url(), unfold = async () => {
    await expect(work).toBeVisible({ timeout: 15_000 });
    if (info.project.name === "phone") await work.getByRole("button", { name: /^Work/ }).click();
  };
  await unfold();
  await work.getByRole("button", { name: new RegExp("^Talk to soldier-1 of " + id) }).click();
  await expect(page).toHaveURL(new RegExp("/tasks/" + id + "/seats/soldier-1"));
  await tab(page).getByRole("textbox", { name: /^Message to/ }).fill("hello from beside");
  await tab(page).getByRole("button", { name: "Send", exact: true }).click();
  await expect(tab(page)).toContainText("hello from beside");
  await expect(tab(page).getByRole("textbox", { name: /^Message to/ })).toHaveValue("");

  await page.goto(chat);
  await unfold();
  await work.getByRole("button", { name: "Actions of " + id, exact: true }).click();
  await page.getByRole("menuitem", { name: "Preview stop…" }).click();
  const stop = page.getByRole("dialog", { name: "Stop " + id });
  await stop.getByRole("checkbox").check();
  await stop.getByRole("button", { name: "Preview" }).click();
  await stop.getByRole("button", { name: "Stop " + id }).click();
  await stop.getByRole("button", { name: "Close", exact: true }).last().click();
  await expect(work).toHaveCount(0, { timeout: 15_000 });
});
