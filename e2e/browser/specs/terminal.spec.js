// The workspace's seat terminal against a real tmux pane: typing, the hold, the key bar, pasting,
// an input method, the reader's place, a refused batch and a lost stream; then the drawing of
// synthetic frames for colours, wide text and large screens.
import { test, expect, openHome, checkView } from "../fixtures.js";

test("a seat's terminal in the workspace", async ({ page, rig, allowed }, info) => {
  const id = "term." + info.project.name;
  const seat = id + "/soldier-1";
  const held = () => rig.json("ls", id).tasks[0].seats.find((s) => s.name === "soldier-1").hold;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  const posts = [];
  page.on("request", (r) => { if (r.url().endsWith("/terminal/input")) posts.push(new URLSearchParams(r.postData()).get("data")); });
  await page.addInitScript(() => {
    window.EventSource = class extends EventSource {
      constructor(url) { super(url); window.workspaceStream = this; }
    };
  });
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/terminal");
  const status = page.locator("[data-term-status]");
  const rows = page.locator(".term-rows");
  const field = page.getByRole("textbox", { name: "Type into " + seat });
  const key = (name) => page.locator(`[data-term-key="${name}"]`);
  await expect(status).toHaveText("live");
  await expect(rows).toContainText("fake ready");
  await checkView(page, info, "workspace-terminal");
  await expect(page.getByRole("log", { name: "Terminal of " + seat })).toBeVisible();

  // Typing reaches the pane in order, holds the seat, and leaves the keyboard way out.
  await page.locator("[data-term-screen]").click();
  await expect(field).toBeFocused();
  const typed = "typed-in-" + info.project.name;
  await page.keyboard.type(typed);
  await expect.poll(() => rig.capture(seat)).toContain(typed);
  await expect(page.locator("[data-term-hold]")).toBeVisible();
  expect(held()).toBe(true);
  await expect(rows).toContainText(typed);
  await page.keyboard.press("Control+Backquote");
  await expect(page.locator("[data-term-screen]")).toBeFocused();
  const outside = posts.length;
  await page.keyboard.press("Tab");
  await page.keyboard.press("Escape");
  expect(posts.length).toBe(outside);
  await page.locator("[data-term-screen]").focus();
  await page.keyboard.press("Enter");
  await expect(field).toBeFocused();
  expect(posts.length).toBe(outside);

  // The key bar: Ctrl once, then g, is ^G; Esc and the up arrow are their sequences.
  await key("Ctrl").click();
  await expect(key("Ctrl")).toHaveAttribute("aria-pressed", "true");
  await page.keyboard.type("g");
  await expect(key("Ctrl")).toHaveAttribute("aria-pressed", "false");
  await key("Esc").click();
  await key("↑").click();
  await page.keyboard.type("end");
  await expect.poll(() => rig.capture(seat)).toContain(typed + "^G^[^[[Aend");

  // An input method's composition arrives once, as composed.
  const cdp = await page.context().newCDPSession(page);
  const before = posts.length;
  for (const part of ["t", "ti", "tiê", "tiến", "tiếng"]) await cdp.send("Input.imeSetComposition", { text: part, selectionStart: part.length, selectionEnd: part.length });
  expect(posts.length).toBe(before);
  await cdp.send("Input.insertText", { text: "tiếng Việt" });
  await expect.poll(() => posts.slice(before).join("")).toBe("tiếng Việt");
  await expect.poll(() => rig.capture(seat)).toContain("endtiếng Việt");
  const entered = posts.length;
  await key("Enter").click();
  await expect.poll(() => posts.slice(entered)).toEqual(["\r"]);

  // Pasting more than one line asks first.
  const paste = (text) => field.evaluate((el, t) => {
    const data = new DataTransfer();
    data.setData("text/plain", t);
    el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: data, cancelable: true }));
  }, text);
  const unpasted = posts.length;
  await paste("no-one\nno-two");
  await page.getByRole("button", { name: "Cancel" }).click();
  expect(posts.length).toBe(unpasted);
  await field.focus();
  await paste("yes-one\nyes-two");
  await page.getByRole("button", { name: "Paste", exact: true }).click();
  await expect.poll(() => posts.slice(unpasted).join("")).toBe("yes-one\ryes-two");

  // A paste spends an armed Ctrl, also one that is cancelled: the next key is itself.
  for (const [button, pasted] of [["Cancel", "a\nb"], ["", "g"]]) {
    await field.focus();
    await key("Ctrl").click();
    const from = posts.length;
    await paste(pasted);
    if (button) await page.getByRole("button", { name: button }).click();
    await expect(key("Ctrl")).toHaveAttribute("aria-pressed", "false");
    await field.focus();
    await page.keyboard.type("c");
    await expect.poll(() => posts.slice(from).join("")).toBe((button ? "" : pasted) + "c");
  }

  // A long paste is posted in batches of at most 16 KiB, in order. The pane reads a line at a
  // time and holds only a short one, so these posts are answered here.
  await page.route("**/terminal/input", (route) => route.fulfill({ status: 204 }));
  const long = "é".repeat(12000) + "-long-end";
  const unsent = posts.length;
  await field.focus();
  await paste(long);
  await expect.poll(() => posts.slice(unsent).join("")).toBe(long);
  expect(Math.max(...posts.slice(unsent).map((p) => Buffer.byteLength(p)))).toBeLessThanOrEqual(16 << 10);
  await page.unrouteAll({ behavior: "wait" });

  // A reader who scrolled up keeps their place; new output shows once they are back.
  await field.focus();
  for (let i = 0; i < 60; i++) await page.keyboard.press("Enter");
  await page.keyboard.type("bottom-mark");
  await expect(rows).toContainText("bottom-mark");
  const screen = page.locator("[data-term-screen]");
  await screen.evaluate((el) => { el.scrollTop = 0; });
  const jump = page.getByRole("button", { name: "Jump to latest" });
  // Scrolled up alone offers nothing; newer output below does.
  await page.waitForTimeout(500);
  await expect(jump).toHaveCount(0);
  rig.tmux("send-keys", "-t", rig.pane(seat), "-l", "--", "-later");
  await expect.poll(() => rig.capture(seat)).toContain("bottom-mark-later");
  await page.waitForTimeout(800);
  expect(await screen.evaluate((el) => el.scrollTop)).toBe(0);
  await expect(rows).not.toContainText("bottom-mark-later");
  await checkView(page, info, "workspace-terminal-behind");
  await jump.click();
  await expect(rows).toContainText("bottom-mark-later");
  await expect(jump).toHaveCount(0);
  expect(await screen.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight)).toBeLessThan(4);

  // Ctrl C goes to the seat while text elsewhere on the page is selected, and copies the
  // terminal's own selection. The posts are answered here: a real ^C would end the seat.
  await page.route("**/terminal/input", (route) => route.fulfill({ status: 204 }));
  const ctrlC = async (selector, sends) => {
    const from = posts.length;
    await field.focus();
    await page.evaluate((s) => {
      const range = document.createRange();
      range.selectNodeContents(document.querySelector(s));
      getSelection().removeAllRanges();
      getSelection().addRange(range);
    }, selector);
    expect(await page.evaluate(() => getSelection().isCollapsed)).toBe(false);
    await expect(field).toBeFocused();
    await page.keyboard.press("Control+c");
    if (sends) await expect.poll(() => posts.length).toBeGreaterThan(from);
    await page.waitForTimeout(300);
    await page.evaluate(() => getSelection().removeAllRanges());
    return posts.slice(from);
  };
  expect(await ctrlC(".term-rows > div:last-child")).toEqual([]);
  expect(await ctrlC(".keys .muted", true)).toEqual(["\x03"]);
  await page.unrouteAll({ behavior: "wait" });

  // Selected text stays selected while the seat prints, so it can be copied.
  await field.evaluate((el) => el.blur());
  await page.locator(".term-rows > div", { hasText: "bottom-mark-later" }).selectText();
  rig.tmux("send-keys", "-t", rig.pane(seat), "-l", "--", "-unseen");
  await expect.poll(() => rig.capture(seat)).toContain("later-unseen");
  await page.waitForTimeout(800);
  expect(await page.evaluate(() => getSelection().toString())).toContain("bottom-mark-later");
  await expect(rows).not.toContainText("unseen");
  await page.evaluate(() => getSelection().removeAllRanges());
  await expect(rows).toContainText("later-unseen");

  // A refused batch discards what queued behind it, and typing waits for Resume.
  const input = "**/terminal/input";
  allowed.push(/status of 409 .*terminal[/]input[)]$/);
  const blocked = Promise.withResolvers();
  await page.route(input, blocked.resolve, { times: 1 });
  await field.focus();
  await page.keyboard.type("x");
  const route = await blocked.promise;
  await page.keyboard.type("discard-me");
  await key("Ctrl").click();
  await route.fulfill({ status: 409, json: { refused: { why: "task busy" } } });
  await expect(page.locator("[data-term-notice]")).toContainText("discarded");
  await expect(page.locator("[data-term-key]:enabled")).toHaveCount(0);
  await expect(key("Ctrl")).toHaveAttribute("aria-pressed", "false");
  const rejected = posts.length;
  await page.keyboard.type("suffix");
  expect(posts.length).toBe(rejected);
  await page.getByRole("button", { name: "Resume typing" }).click();
  await expect(field).toBeFocused();
  await page.keyboard.type("M");
  await expect.poll(() => posts.slice(rejected)).toEqual(["M"]);
  expect(rig.capture(seat)).not.toMatch(/suffix|discard-me/);
  await checkView(page, info, "workspace-terminal-typing");

  // Typing that idles gives the hold back.
  await expect(page.locator("[data-term-hold]")).toHaveCount(0, { timeout: 30_000 });
  expect(held()).toBe(false);

  // Keys still queued when the stream is lost are never posted, however it is lost, also when the
  // page was too busy to redraw before their batch was due.
  for (const [loss, back] of [["error"], ["offline", "online"], ["pagehide", "pageshow"], ["end"]]) {
    await field.focus();
    const queued = posts.length;
    await field.evaluate((el, how) => {
      el.value = "never-sent";
      el.dispatchEvent(new InputEvent("input", { bubbles: true }));
      if (how === "error") window.workspaceStream.dispatchEvent(new Event("error"));
      else if (how === "end") window.workspaceStream.dispatchEvent(new MessageEvent("end", { data: '{"why":"synthetic end"}' }));
      else window.dispatchEvent(new Event(how));
      const until = Date.now() + 80;
      while (Date.now() < until);
    }, loss);
    await expect(status, loss).toHaveText("disconnected");
    await expect(page.locator("[data-term-notice]"), loss).toContainText("Queued keys discarded");
    await page.waitForTimeout(300);
    expect(posts.length, loss).toBe(queued);
    if (back) await page.evaluate((type) => window.dispatchEvent(new Event(type)), back);
    if (loss === "end") await page.reload();
    else await page.getByRole("button", { name: "Reopen terminal" }).click();
    await expect(status, loss).toHaveText("live");
  }

  // A lost stream closes the writable view, replays nothing and needs an explicit reopen.
  const lost = posts.length;
  await page.evaluate(() => {
    document.querySelector('[data-term-key="Ctrl"]').click();
    window.workspaceStream.dispatchEvent(new Event("error"));
  });
  await expect(status).toHaveText("disconnected");
  // Nothing was queued, so nothing is said to be discarded.
  await expect(page.locator("[data-term-notice]")).toContainText("Connection lost.");
  await expect(page.locator("[data-term-notice]")).not.toContainText("discarded");
  await expect(key("Ctrl")).toHaveAttribute("aria-pressed", "false");
  await expect(page.locator("[data-term-key]:enabled")).toHaveCount(0);
  await page.getByRole("button", { name: "Reopen terminal" }).click();
  await expect(status).toHaveText("live");
  await expect(rows).toContainText("bottom-mark-later");
  expect(posts.length).toBe(lost);

  // Closing the view leaves it, which ends the typing and its hold before it would idle out.
  const typeBye = async () => {
    await field.focus();
    await page.keyboard.type("bye");
    await expect(page.locator("[data-term-hold]")).toBeVisible();
    expect(held()).toBe(true);
  };
  await typeBye();
  const left = page.waitForRequest((r) => r.url().endsWith("/terminal/leave"));
  await page.getByRole("group", { name: "View" }).getByRole("button", { name: "Conversation" }).click();
  await left;
  await expect.poll(held, { timeout: 3_000 }).toBe(false);
  // Leaving the page does the same.
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/terminal");
  await expect(status).toHaveText("live");
  await typeBye();
  await page.goto(rig.base + "/tasks");
  await expect.poll(held, { timeout: 3_000 }).toBe(false);
  expect(rig.munsu("ls", id)).not.toContain(typed);

  // A read-only view takes no keys and reconnects by itself.
  const readOnly = await page.context().newPage();
  await readOnly.addInitScript(() => {
    window.EventSource = class extends EventSource {
      constructor(url) { super(url); window.workspaceStream = this; }
      addEventListener(type, f) {
        super.addEventListener(type, type !== "ch" ? f : (m) => {
          const d = JSON.parse(m.data);
          if (d.event === "view") d.data = { view: d.data.view, readOnly: { why: "synthetic reason", step: "" } };
          f(new MessageEvent("ch", { data: JSON.stringify(d) }));
        });
      }
    };
  });
  await readOnly.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/terminal");
  await expect(readOnly.locator("[data-term-notice]")).toContainText("synthetic reason");
  await expect(readOnly.locator(".term-field, [data-term-key]")).toHaveCount(0);
  await readOnly.evaluate(() => window.workspaceStream.dispatchEvent(new Event("error")));
  await expect(readOnly.locator("[data-term-status]")).toHaveText("reconnecting");
  await expect(readOnly.locator("[data-term-status]")).toHaveText("live");
  await expect(readOnly.locator(".term-rows")).toContainText("bye");
  await readOnly.close();
  rig.munsu("stop", id, "--discard");
});

test("terminal frames draw colours, wide text and large screens", async ({ page, rig }, info) => {
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks");
  const got = await page.evaluate(async () => {
    const url = document.querySelector('link[rel=modulepreload][href$="ui/terminal-screen.js"]').href;
    const { screen } = await import(url);
    const make = () => {
      const box = document.createElement("div");
      box.className = "term";
      box.style.width = "360px";
      box.style.height = "200px";
      const rows = document.createElement("div");
      rows.className = "term-rows";
      box.append(rows);
      document.body.append(box);
      return { box, rows, draw: screen(rows).draw };
    };
    const t = make();
    t.draw({
      lines: [
        "\x1b[31mred\x1b[0m \x1b[38;5;208morange\x1b[0m \x1b[38;2;1;2;3mtrue\x1b[0m \x1b[1;2;3;4;7mall\x1b[0m",
        "<img src=x onerror=alert(1)>\x1b]8;;javascript:alert(1)\x07link\x1b]8;;\x07\x1b]0;title\x07\x1b[2J\x1bcgone",
        "\x1b[42m\x1b[3X\x1b[3Cz\x1b[0m\x1b[2Cy",
        "漢字|e\u0301ế|",
        "abcdef|",
      ],
      rows: 5, x: 2, y: 4,
    });
    const span = (text) => [...t.rows.querySelectorAll("span")].find((s) => s.textContent === text);
    const all = span("all").style;
    const line = (i) => t.rows.children[i];
    const width = (i) => {
      const r = document.createRange();
      r.selectNodeContents(line(i));
      return r.getBoundingClientRect().width;
    };
    const cell = width(4) / 7;
    const out = {
      colours: [span("red").style.color, span("orange").style.color, span("true").style.color],
      all: [all.fontWeight, all.opacity, all.fontStyle, all.textDecorationLine, all.backgroundColor !== ""],
      hostile: line(1).textContent,
      elements: t.rows.querySelectorAll("img, a, script").length,
      erased: [line(2).textContent, line(2).firstChild.style.backgroundColor],
      columns: [width(3) / cell, width(4) / cell],
      cursor: t.rows.querySelector(".term-cursor").textContent,
    };
    // Only the rows that changed are drawn again, also when the output scrolled by one.
    const many = Array.from({ length: 2000 }, (_, i) => `\x1b[3${i % 8}mline ${i} ${"y".repeat(60)}\x1b[0m`);
    const four = [make(), make(), make(), make()];
    let start = performance.now();
    for (const f of four) f.draw({ lines: many, rows: 40, x: 0, y: -1 });
    four.at(-1).box.getBoundingClientRect();
    out.first = performance.now() - start;
    const kept = four[0].rows.children[1];
    const changes = new MutationObserver(() => {});
    changes.observe(four[0].rows, { childList: true, subtree: true });
    start = performance.now();
    for (const f of four) f.draw({ lines: [...many.slice(1), "new line"], rows: 40, x: 0, y: -1 });
    four.at(-1).box.getBoundingClientRect();
    out.next = performance.now() - start;
    out.touched = changes.takeRecords().length;
    out.moved = four[0].rows.children[0] === kept;
    out.sideways = document.scrollingElement.scrollWidth - innerWidth;
    for (const f of [t, ...four]) f.box.remove();
    return out;
  });
  expect(got.colours).toEqual(["rgb(204, 0, 0)", "rgb(255, 135, 0)", "rgb(1, 2, 3)"]);
  expect(got.all).toEqual(["700", "0.6", "italic", "underline", true]);
  expect(got.hostile).toBe("<img src=x onerror=alert(1)>linkgone");
  expect(got.elements).toBe(0);
  expect(got.erased).toEqual(["   z  y", "rgb(78, 154, 6)"]);
  expect(got.columns[0]).toBeCloseTo(8, 0);
  expect(got.columns[1]).toBeCloseTo(7, 0);
  expect(got.cursor).toBe("c");
  expect(got.moved).toBe(true);
  expect(got.touched).toBeLessThanOrEqual(3);
  expect(got.sideways).toBeLessThanOrEqual(0);
  info.annotations.push({ type: "draw", description: `four 2000-line terminals: first ${got.first.toFixed(0)} ms, next ${got.next.toFixed(0)} ms` });
  console.log(`${info.project.name}: four 2000-line terminals: first ${got.first.toFixed(0)} ms, next ${got.next.toFixed(0)} ms`);
  expect(got.first).toBeLessThan(3000);
  expect(got.next).toBeLessThan(500);
});

test("an ended seat shows its last screen and takes no keys until it is restarted", async ({ page, rig }, info) => {
  const id = "ended." + info.project.name;
  const seat = id + "/soldier-1";
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/terminal");
  const status = page.locator("[data-term-status]");
  const rows = page.locator(".term-rows");
  await expect(rows).toContainText("fake ready");
  const kill = () => process.kill(Number(rig.tmux("display-message", "-p", "-t", rig.pane(seat), "#{pane_pid}").trim()), "SIGKILL");
  // The watcher saves what it reads of the screen; then the process ends.
  rig.tmux("send-keys", "-t", rig.pane(seat), "-l", "--", "last-words");
  await expect(rows).toContainText("last-words");
  await page.waitForTimeout(3000);
  kill();
  await expect(status).toHaveText("ended");
  await expect(page.getByText("Last screen munsu kept, not live.")).toBeVisible();
  await expect(page.getByText("munsu restart " + seat)).toBeVisible();
  await expect(rows).toContainText("last-words");
  await expect(page.locator("[data-term-key], .term-field")).toHaveCount(0);
  await checkView(page, info, "workspace-terminal-ended");
  // A restart brings the live screen back by itself.
  rig.munsu("restart", seat);
  await expect(status).toHaveText("live");
  await expect(rows).toContainText("fake ready");
  await expect(page.getByText("Last screen munsu kept, not live.")).toHaveCount(0);
  await expect(page.getByRole("textbox", { name: "Type into " + seat })).toHaveCount(1);
  // An exited agent waits on the lead, whose task page and conversation say so and restart it.
  kill();
  await expect(status).toHaveText("ended");
  await page.goto(rig.base + "/tasks/" + id);
  await expect(page.locator(".next")).toContainText("soldier-1 exited: restart it");
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  await page.getByRole("button", { name: "Restart…" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Restart", exact: true }).click();
  await expect(page.getByRole("button", { name: "Restart…" })).toHaveCount(0);
  rig.munsu("stop", id, "--discard");
});
