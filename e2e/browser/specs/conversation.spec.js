// A seat's conversation in the workspace, from a session file made up here: it follows the file,
// shows markup as text, redacts, and lets the machine's own browser change who else reads.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, checkView } from "../fixtures.js";

// A line as claude 2.1.354 writes it: these keys, of these types, on every entry, and in a
// message the ones below. Every value is made up.
const line = (o) => JSON.stringify({
  version: "2.1.354", sessionId: "s", session_id: "s", cwd: "/x", gitBranch: "main", userType: "external", entrypoint: "cli", isSidechain: false,
  ...o,
  ...(o.type === "user" && { message: { role: "user", ...o.message }, origin: { kind: "human" }, promptId: "p", permissionMode: "default", turnPosition: { promptIndex: 1, turnIndex: 1 }, sandboxed: false }),
  ...(o.type === "assistant" && { apiBlockIndex: 0, requestedModel: "m", thinkingDurationMs: 5, perTurnEffort: null,
    message: { id: "m", type: "message", role: "assistant", model: "m", container: null, context_management: null, diagnostics: null, stop_details: null, stop_sequence: null, usage: { input_tokens: 1 }, ...o.message } }),
}) + "\n";

// The seat's own session file, by the id munsu gave it: other seats write theirs at any time.
async function sessionFile(rig, id) {
  const seat = path.join(rig.munsuHome, "tasks", id, "seats", "soldier-1", "seat.yaml");
  const session = /^session: (\S+)$/m.exec(fs.readFileSync(seat, "utf8"))[1];
  const root = path.join(rig.home, ".claude", "projects");
  const found = () => fs.readdirSync(root, { recursive: true }).find((f) => f.endsWith(session + ".jsonl"));
  await expect.poll(() => found() !== undefined).toBe(true);
  return path.join(root, found());
}

test("a conversation is followed, redacted and drawn as text", async ({ page, rig }, info) => {
  const id = "talk." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m",
    "soldier: echo made > made.txt && git add made.txt && git commit -qm made && munsu done -m made");
  const file = await sessionFile(rig, id);
  fs.writeFileSync(file,
    line({ type: "user", uuid: "u1", timestamp: "2026-01-01T10:00:00Z", message: { content: "Run the tests, see https://example.com/a." } }) +
    line({ type: "assistant", uuid: "a1", parentUuid: "u1", timestamp: "2026-01-01T10:00:01Z", message: { content: [
      { type: "thinking", thinking: "Look first." },
      { type: "tool_use", id: "t1", name: "Bash", input: { command: "go test ./... --token ghp_0123456789abcdefghij" } },
    ], stop_reason: "tool_use" } }) +
    line({ type: "user", uuid: "r1", parentUuid: "a1", timestamp: "2026-01-01T10:00:02Z", message: { content: [{ type: "tool_result", tool_use_id: "t1", content: "ok" }] } }));

  // Mail with no header, and an answer that is only control sequences, must not break the page.
  const inbox = path.join(rig.munsuHome, "tasks", id, "seats", "soldier-1", "inbox");
  fs.mkdirSync(inbox, { recursive: true });
  fs.writeFileSync(path.join(inbox, "00000000-0000-4000-8000-000000000000"), "no header", { mode: 0o600 });
  fs.appendFileSync(file, line({ type: "assistant", uuid: "a0", parentUuid: "r1", timestamp: "2026-01-01T10:00:02Z",
    message: { content: [{ type: "text", text: "\u001b[0m\u001b[1m" }], stop_reason: "end_turn" } }));

  // An entry whose text is of another type is told of, and costs only itself.
  fs.appendFileSync(file, line({ type: "assistant", uuid: "a9", parentUuid: "a0", timestamp: "2026-01-01T10:00:02Z",
    message: { content: [{ type: "text", text: { later: "format" } }], stop_reason: "end_turn" } }));

  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const log = page.getByLabel("Conversation of " + id + "/soldier-1");
  await expect(log.getByText("Run the tests")).toBeVisible();
  await expect(log.getByRole("link", { name: "https://example.com/a" })).toBeVisible();
  await log.getByText("2 steps").click();
  await log.getByText("Bash", { exact: true }).click();
  await expect(log.getByLabel("Input")).toContainText("[redacted]");
  await expect(log.getByText("no result")).toHaveCount(0);
  await expect(log).not.toContainText("ghp_0123456789");

  fs.appendFileSync(file, line({ type: "assistant", uuid: "a2", parentUuid: "a9", timestamp: "2026-01-01T10:00:03Z",
    message: { content: [{ type: "text", text: "All pass <img src=x onerror=alert(1)> javascript:alert(1)" }], stop_reason: "end_turn" } }));
  await expect(log.getByText("All pass <img")).toBeVisible();
  await expect(log.getByText("munsu could not read 1 entry of this conversation")).toBeVisible();
  await expect(log).not.toContainText("later");
  await expect(log.locator("img")).toHaveCount(0);
  await expect(log.getByRole("link")).toHaveCount(1);
  await checkView(page, info, "conversation");
  // The hand-in is a card of the conversation, which opens its changes.
  await expect(log.getByText("Handed in")).toBeVisible();

  await page.goto(rig.base + "/settings");
  const allow = page.getByRole("switch", { name: "Paired devices read conversations" });
  await expect(allow).toHaveAttribute("aria-checked", "false");
  // The switch is drawn as the same pill at every size, its knob as far from the end it rests at as
  // from the top and the bottom, whatever room a finger gets around it.
  const drawn = () => allow.evaluate((e) => {
    const px = (v) => parseFloat(v) || 0, own = getComputedStyle(e), before = getComputedStyle(e, "::before"), k = getComputedStyle(e, "::after");
    const t = before.content === "none" ? { x: -px(own.borderLeftWidth), y: -px(own.borderTopWidth), w: e.offsetWidth, h: e.offsetHeight } : { x: px(before.left), y: px(before.top), w: px(before.width), h: px(before.height) };
    const x = px(k.left) + new DOMMatrix(k.transform).m41 - t.x, y = px(k.top) - t.y;
    return { w: t.w, h: t.h, left: x, right: t.w - x - px(k.width), top: y, bottom: t.h - y - px(k.height) };
  });
  await expect.poll(drawn).toMatchObject({ w: 44, h: 26, left: 4, top: 4, bottom: 4 });
  await allow.press("Space");
  await expect(allow).toHaveAttribute("aria-checked", "true");
  await expect.poll(drawn).toMatchObject({ w: 44, h: 26, right: 4, top: 4, bottom: 4 });
  await checkView(page, info, "conversation-access");
  await allow.press("Space");
  await expect(allow).toHaveAttribute("aria-checked", "false");
  rig.munsu("stop", id, "--discard");
});

test("the head of a group of steps counts what failed, in red only where the work stopped", async ({ page, rig }, info) => {
  const id = "failed." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Wait.");
  const file = await sessionFile(rig, id);
  let n = 0;
  const entry = (type, content, rest) => fs.appendFileSync(file, line({ type, uuid: "e" + ++n, ...(n > 1 && { parentUuid: "e" + (n - 1) }), timestamp: new Date(Date.UTC(2026, 0, 1, 10, 0, n)).toISOString(), message: { content }, ...rest }));
  const call = (name, bad) => {
    entry("assistant", [{ type: "tool_use", id: "t" + n, name, input: { command: name } }]);
    entry("user", [{ type: "tool_result", tool_use_id: "t" + (n - 1), content: "it says", ...(bad && { is_error: true }) }]);
  };
  fs.writeFileSync(file, "");
  entry("user", "Go.");
  call("First");
  call("Second", true);
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const group = page.getByLabel("Conversation of " + id + "/soldier-1").locator(".work"), chip = group.locator("> summary .chip");
  await expect(chip).toHaveText("1 failed");
  await expect(chip).toHaveClass(/\bbad\b/);
  // The agent goes on: only the call itself failed.
  call("Third", true);
  call("Fourth");
  await expect(chip).toHaveText("2 failed");
  await expect(chip).not.toHaveClass(/\bbad\b/);
  await group.locator("> summary").click();
  await expect(group.locator("details").filter({ hasText: "Second" }).locator(".chip.bad")).toHaveText("failed");
  await expect(group.locator("details .chip.bad")).toHaveCount(2);
  // The message box stands under the conversation's own edges.
  const tab = page.getByLabel("Conversation of " + id + "/soldier-1").locator("xpath=ancestor::*[.//form][1]");
  expect(await tab.evaluate((e) => {
    const box = e.querySelector(".composer .box").getBoundingClientRect(), log = e.querySelector(".log > .column"), r = log.getBoundingClientRect(), pad = parseFloat(getComputedStyle(log).paddingLeft);
    return [Math.round(box.left - r.left - pad), Math.round(r.right - pad - box.right)];
  })).toEqual([0, 0]);
  expect(await tab.locator(".how").evaluate((e) => {
    const left = (n) => { const r = document.createRange(); r.selectNodeContents(n); return r.getClientRects()[0].left; };
    return Math.round(left(e.firstChild) - left(e.querySelector("button").firstChild));
  })).toBe(0);
  await checkView(page, info, "conversation-failed-steps");
  entry("assistant", [{ type: "text", text: "API Error: 500" }], { isApiErrorMessage: true, error: "server_error" });
  await expect(chip).toHaveClass(/\bbad\b/);
  rig.munsu("stop", id, "--discard");
});

test("a dialog is answered in the terminal, which takes the focus", async ({ page, rig }, info) => {
  const id = "ask." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "need: NEED approve the tool call?");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const answer = page.getByRole("button", { name: "Answer in the terminal" });
  // Every 30 seconds the watcher reads the screens for a dialog.
  await expect(answer).toBeVisible({ timeout: 60_000 });
  // What waits at a dialog comes before what else waits, whatever its name.
  if (info.project.name === "phone") {
    const held = "a.phone", chips = page.getByRole("group", { name: "Waiting on you" }).getByRole("button");
    rig.munsu("start", held, "--project", "app", "-m", "Wait.");
    rig.munsu("hold", held + "/soldier-1");
    await page.goto(rig.base + "/tasks");
    await expect(chips.filter({ hasText: held })).toBeVisible();
    await expect(chips.first()).toContainText(id);
    rig.munsu("stop", held, "--discard");
    await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  }
  await answer.click();
  await expect(page.locator("[data-term-screen]")).toBeFocused();
  rig.munsu("stop", id, "--discard");
});

test("a question is acked beside its reply", async ({ page, rig }, info) => {
  const id = "ack." + info.project.name;
  const unacked = () => rig.task(id).unacked;
  rig.munsu("start", id, "--project", "app", "-m", "soldier: munsu send lead 'Which index?'");
  await expect.poll(unacked).toBe(1);
  await openHome(page, rig);
  // Only mail waits, so the way to what waits is the task's inbox.
  if (info.project.name === "phone") {
    await page.getByRole("group", { name: "Waiting on you" }).getByRole("button", { name: id }).click();
    await expect(page).toHaveURL(rig.base + "/tasks/" + id + "/inbox");
    await expect(page.getByRole("button", { name: "Ack", exact: true })).toBeInViewport();
  }
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const card = page.locator(".card").filter({ hasText: "Which index?" });
  const ack = card.getByRole("button", { name: "Ack" });
  await expect(ack).toBeVisible();
  await checkView(page, info, "conversation-ack");
  await ack.click();
  await expect(ack).toHaveCount(0);
  await expect(card.getByRole("button", { name: "Reply" })).toBeFocused();
  expect(unacked()).toBe(0);
  rig.munsu("stop", id, "--discard");
});

// What an answer marks up becomes elements; what it does not close, and anything that looks like
// markup or a script, stays as typed.
test("an answer's marks become elements and hostile text stays text", async ({ page, rig }, info) => {
  const id = "marks." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  const file = await sessionFile(rig, id);
  const text = [
    "## What is wrong", "", "It splits on **every newline** in `lines()`, not in __init__ or snake_case_name.", "",
    "- one", "- two with **weight**", "  1. nested", "",
    "| case | after |", "|---|---|", "| a very long cell that has to scroll inside its own box on a phone | **found** |", "",
    "```go", "a := \"**not bold**\" // [x](https://no.example)", "```", "",
    "`a` then an *emphasis with `*code*`* here, *see https://a.example/x* too", "", "2*3*4, *.go and *.js, a * b, _under_", "",
    "[the docs](https://user@evil.example/p) [bad](javascript:alert(1)) <b>raw</b> **open and `half", "", "https://a.example/q?password=hunter2horse [x](https://a.example/?password=hunter2horse)",
  ].join("\n");
  // What munsu types is told as its own; the same words after a person's draft stay theirs.
  const doorbell = ": munsu message waiting, run munsu inbox";
  fs.writeFileSync(file, line({ type: "user", uuid: "p1", message: { content: "Read $MUNSU_ROLE and $MUNSU_BRIEF; begin." } }) +
    line({ type: "user", uuid: "d1", parentUuid: "p1", message: { content: doorbell } }) +
    line({ type: "user", uuid: "d2", parentUuid: "d1", message: { content: "my half typed line" + doorbell } }) +
    line({ type: "user", uuid: "u1", parentUuid: "d2", message: { content: "go" } }) +
    line({ type: "assistant", uuid: "a1", parentUuid: "u1", message: { content: [{ type: "text", text }], stop_reason: "end_turn" } }));
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const log = page.getByLabel("Conversation of " + id + "/soldier-1");
  await expect(log.getByRole("heading", { name: "What is wrong" })).toBeVisible();
  await expect(log.locator(".msg strong")).toHaveText(["every newline", "weight", "found"]);
  // One star marks emphasis only where it opens and closes around words.
  await expect(log.locator(".msg em")).toHaveText(["emphasis with *code*", "see https://a.example/x"]);
  await expect(log).toContainText("2*3*4, *.go and *.js, a * b, _under_");
  await expect(log.locator(".msg li")).toHaveCount(3);
  await expect(log.locator(".msg ul ol li")).toHaveText("nested");
  await expect(log.locator(".msg table th")).toHaveText(["case", "after"]);
  await expect(log.locator(".msg pre")).toContainText('"**not bold**" // [x](https://no.example)');
  // The link shows the host it really goes to; only http and https are links.
  await expect(log.getByRole("link")).toHaveCount(2);
  await expect(log.getByRole("link", { name: "the docs" })).toHaveAttribute("href", "https://user@evil.example/p");
  await expect(log.locator(".md-host")).toHaveText("(evil.example)");
  await expect(log).toContainText("[bad](javascript:alert(1)) <b>raw</b> **open and `half");
  await expect(log).toContainText("__init__ or snake_case_name");
  await expect(log.locator(".msg b")).toHaveCount(0);
  await expect(log.locator(".msg.you")).toHaveText([/my half typed line: munsu message waiting/, /go$/]);
  await expect(log.getByText("munsu rang: mail waiting")).toBeVisible();
  await expect(log.getByText("munsu started the agent on its role and brief")).toBeVisible();
  await checkView(page, info, "conversation-marks");

  // A megabyte made to make a renderer go back over itself is drawn in time that grows with it.
  const slowest = await page.evaluate(async () => {
    const at = performance.getEntriesByType("resource").find((e) => e.name.endsWith("/ui/conversation.js")).name;
    const [{ Markdown }, { html, render }] = await Promise.all([import(at.replace("conversation.js", "markdown.js")), import(at.replace("conversation.js", "lib.js"))]);
    let worst = 0;
    const many = (unit) => unit.repeat(Math.ceil((1 << 20) / unit.length));
    // Shapes that end in what turns every earlier opening down.
    const texts = ["a" + many("\n") + "b", many("http://") + "[redacted]", many("[a](http://x/") + "[redacted])", many("**a ") + "\n\nb**"];
    texts.push(...["*", "*a ", "a* ", "*a* ", "**a", "a** ", "[a](", "[[[[", "` `` ", "```\n", "| a |\n|-|\n", "- x\n", "  - x\n", "http://.", "# ", "- a\n1. a\n"].map(many));
    for (const text of texts) {
      const box = document.createElement("div"), from = performance.now();
      render(html`<${Markdown} text=${text} />`, box);
      worst = Math.max(worst, performance.now() - from);
      render(null, box);
    }
    return worst;
  });
  expect(slowest).toBeLessThan(8000);
  rig.munsu("stop", id, "--discard");
});

// The place a conversation was being read at outlasts its tab going off screen.
test("a reader comes back to the place and the open folds", async ({ page, rig }, info) => {
  const id = "place." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  const file = await sessionFile(rig, id);
  fs.writeFileSync(file, Array.from({ length: 130 }, (_, i) =>
    line({ type: "user", uuid: "m" + i, parentUuid: i ? "m" + (i - 1) : null, message: { content: "entry " + i } })).join("") +
    line({ type: "assistant", uuid: "t", parentUuid: "m129", message: { content: [{ type: "tool_use", id: "c", name: "Bash", input: { command: "ls" } }], stop_reason: "tool_use" } }));
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const log = page.getByLabel("Conversation of " + id + "/soldier-1");
  await log.getByText("1 step").click();
  await log.getByRole("button", { name: "Show earlier" }).click();
  const at = log.getByText("entry 12", { exact: true });
  await at.evaluate((e) => e.scrollIntoView({ block: "start" }));
  await expect(at).toBeInViewport();
  // Only the conversation scrolls: nothing around it, up to the page, has room to, or bringing an
  // entry or a control into view would move the bars off screen.
  const around = () => log.evaluate((l) => {
    const out = [];
    for (let e = l.parentElement; e; e = e.parentElement) if (e.scrollTop || e.scrollHeight > e.clientHeight) out.push([e.id || e.className || e.tagName, e.scrollTop, e.scrollHeight - e.clientHeight]);
    return out;
  });
  expect(await around()).toEqual([]);
  if (info.project.name !== "phone") {
    await expect(page.getByRole("button", { name: "Terminal", exact: true })).toBeInViewport({ ratio: 1 });
    // A window too low for the side column, as a phone held sideways is with notes showing.
    const size = page.viewportSize();
    await page.setViewportSize({ width: 900, height: 300 });
    await page.getByRole("button", { name: "Other", exact: true }).focus();
    expect(await around()).toEqual([]);
    await page.setViewportSize(size);
    await at.evaluate((e) => e.scrollIntoView({ block: "start" }));
  }
  const view = async (name) => {
    if (info.project.name === "phone" && name === "Terminal") {
      await page.getByRole("button", { name: "Agent actions" }).click();
      await page.getByRole("menuitem", { name: "Show terminal" }).click();
    } else await page.getByRole("button", { name, exact: true }).click();
  };
  await view("Terminal");
  await expect(log).toHaveCount(0);
  await view("Conversation");
  await expect(at).toBeInViewport();
  await expect(log.locator("details.work")).toHaveAttribute("open", "");
  rig.munsu("stop", id, "--discard");
});

// A lost connection sends the page again: it is joined to what shows only where the two overlap.
test("a page sent again keeps what overlaps and never joins over a gap", async ({ page, rig, context, allowed }, info) => {
  const id = "again." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  const file = await sessionFile(rig, id);
  const said = (from, to, word, parent) => Array.from({ length: to - from }, (_, i) =>
    line({ type: "user", uuid: word + (from + i), parentUuid: i ? word + (from + i - 1) : parent, message: { content: word + " " + (from + i) } })).join("");
  fs.writeFileSync(file, said(0, 130, "entry", null));
  allowed.push(/ERR_INTERNET_DISCONNECTED/);
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const log = page.getByLabel("Conversation of " + id + "/soldier-1");
  await log.getByRole("button", { name: "Show earlier" }).click();
  await expect(log.getByText("entry 0", { exact: true })).toHaveCount(1);
  const away = async (change) => {
    await context.setOffline(true);
    await page.evaluate(() => window.dispatchEvent(new Event("offline")));
    change();
    await context.setOffline(false);
    await page.evaluate(() => window.dispatchEvent(new Event("online")));
  };
  // Reading further up, something new is offered and does not move the view; one's own message
  // is followed.
  const older = log.getByText("entry 40", { exact: true });
  await older.evaluate((e) => e.scrollIntoView({ block: "start" }));
  fs.appendFileSync(file, said(200, 201, "news", "entry129"));
  const jump = log.getByRole("button", { name: "Jump to latest" });
  await expect(jump).toBeVisible();
  await expect(older).toBeInViewport();
  await checkView(page, info, "conversation-jump");
  await jump.click();
  await expect(log.getByText("news 200", { exact: true })).toBeInViewport();
  await expect(jump).toHaveCount(0);
  await older.evaluate((e) => e.scrollIntoView({ block: "start" }));
  await page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" }).fill("my own words");
  await page.getByRole("button", { name: "Send", exact: true }).click();
  await expect(log.getByText("my own words")).toBeInViewport();
  await older.evaluate((e) => e.scrollIntoView({ block: "start" }));
  // Some more: the pages overlap, so what was read stays.
  await away(() => fs.appendFileSync(file, said(130, 135, "entry", "news200")));
  await expect(log.getByText("entry 134", { exact: true })).toHaveCount(1);
  await expect(log.getByText("entry 0", { exact: true })).toHaveCount(1);
  // The branch went back: what it left goes, what it kept stays.
  await away(() => fs.appendFileSync(file, said(0, 3, "instead", "entry120")));
  await expect(log.getByText("instead 2", { exact: true })).toHaveCount(1);
  await expect(log.getByText("entry 121", { exact: true })).toHaveCount(0);
  await expect(log.getByText("entry 0", { exact: true })).toHaveCount(1);
  // More than a page while away: no overlap, so the new page stands alone.
  await away(() => fs.appendFileSync(file, said(0, 150, "later", "instead2")));
  await expect(log.getByText("later 149", { exact: true })).toHaveCount(1);
  await expect(log.getByText("entry 0", { exact: true })).toHaveCount(0);
  await expect(log.getByRole("button", { name: "Show earlier" })).toBeVisible();
  rig.munsu("stop", id, "--discard");
});

test("a late page of earlier entries leaves the next conversation alone", async ({ page, rig }, info) => {
  const id = "paged." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  const file = await sessionFile(rig, id);
  fs.writeFileSync(file, Array.from({ length: 120 }, (_, i) =>
    line({ type: "user", uuid: "m" + i, parentUuid: i ? "m" + (i - 1) : null, message: { content: "entry " + i } })).join(""));

  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  let answer;
  const held = new Promise((r) => { answer = r; });
  await page.route("**/conversation?**", async (route) => { await held; await route.continue(); });
  const asked = page.waitForRequest("**/conversation?**");
  await page.getByRole("button", { name: "Show earlier" }).click();
  await asked;
  // A restart is another generation of the seat, so its conversation is drawn anew while the
  // answer for the old one is still on its way.
  await expect(page.getByRole("button", { name: "Reading…" })).toBeVisible();
  rig.munsu("restart", id + "/soldier-1");
  await expect(page.getByRole("button", { name: "Show earlier" })).toBeEnabled();
  const done = page.waitForResponse("**/conversation?**");
  answer();
  await (await done).finished();
  // The answer is acted on after its body is read; give that a frame before looking.
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => setTimeout(r, 100))));
  await expect(page.getByText("entry 0", { exact: true })).toHaveCount(0);
  rig.munsu("stop", id, "--discard");
});
