// The composer of the workspace: a message with a file and an @ name reaches the seat once.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, checkView, mark } from "../fixtures.js";

test("the composer sends a message with a pasted-in file and an @ name", async ({ page, rig }, info) => {
  const id = "compose." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  const box = await openChat(page, rig, id);
  const send = page.getByRole("button", { name: "Send", exact: true });
  await expect(send).toBeDisabled();

  await box.pressSequentially("Read @READ");
  await expect(page.getByRole("option", { name: /README/ })).toBeVisible();
  await box.press("Enter");
  await expect(box).toHaveValue(/^Read @README\S* $/);

  await page.locator(".composer input[type=file]").setInputFiles({ name: "shot.png", mimeType: "image/png", buffer: Buffer.from("pixels") });
  await expect(page.getByRole("button", { name: "Remove shot.png" })).toBeVisible();
  await expect(send).toBeEnabled();
  await checkView(page, info, "composer");

  // A pasted and a dropped image attach as a chosen one does.
  for (const [type, key, name] of [["paste", "clipboardData", "pasted.png"], ["drop", "dataTransfer", "dropped.png"]]) {
    await box.evaluate((el, [type, key, name]) => {
      const data = new DataTransfer();
      data.items.add(new File(["pixels"], name, { type: "image/png" }));
      const event = new Event(type, { bubbles: true, cancelable: true });
      Object.defineProperty(event, key, { value: data });
      el.dispatchEvent(event);
    }, [type, key, name]);
    await expect(page.getByRole("button", { name: "Remove " + name })).toBeVisible();
    await expect(send).toBeEnabled();
  }

  // Each refused file is named, and the terminal is no help with one.
  const big = (name) => ({ name, mimeType: "application/octet-stream", buffer: Buffer.alloc((10 << 20) + 1) });
  await page.locator(".composer input[type=file]").setInputFiles([big("one.bin"), big("two.bin")]);
  await expect(page.getByRole("alert")).toContainText("one.bin it is over 10 MiB");
  await expect(page.getByRole("alert")).toContainText("two.bin it is over 10 MiB");
  await expect(page.getByRole("button", { name: "Open the terminal" })).toHaveCount(0);

  // Long names are cut, not the row: each file and the send button stay on screen.
  const long = Array.from({ length: 6 }, (_, i) => ({ name: "Screenshot 2026-12-24 at 11.33.2" + i + " checkout page error state.png", mimeType: "image/png", buffer: Buffer.from("x") }));
  let up = 0, most = 0;
  const upload = (r) => r.url().endsWith("/attachments");
  page.on("request", (r) => { if (upload(r)) most = Math.max(most, ++up); });
  page.on("response", (r) => { if (upload(r)) up--; });
  await page.locator(".composer input[type=file]").setInputFiles(long);
  for (const f of long) await expect(page.getByRole("button", { name: "Remove " + f.name })).toBeVisible();
  await expect(send).toBeInViewport({ ratio: 1 });
  await expect(send).toBeEnabled();
  expect(most, "uploads at once, which refuse each other the task's lock").toBe(1);
  for (const f of long) {
    const b = await page.getByRole("button", { name: "Remove " + f.name }).boundingBox();
    expect(b.x + b.width).toBeLessThanOrEqual(page.viewportSize().width);
  }
  await checkView(page, info, "composer-files");
  for (const f of long) await page.getByRole("button", { name: "Remove " + f.name }).click();

  let sends = 0;
  page.on("request", (r) => { if (r.url().endsWith("/send")) sends++; });
  await send.click();
  await expect(page.getByRole("status").filter({ hasText: /^Sent\.$/ })).toHaveCount(1);
  await expect(page.getByText("reaches every seat")).toHaveCount(0);
  await expect(box).toHaveValue("");
  await expect(page.getByRole("button", { name: "Remove shot.png" })).toHaveCount(0);
  expect(sends).toBe(1);
  rig.munsu("stop", id, "--discard");
});

test("a draft outlives a reload and not the principal that typed it", async ({ page, rig }, info) => {
  const id = "draft." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  let box = await openChat(page, rig, id);
  await box.fill("half a thought");
  await page.reload();
  await expect(box).toHaveValue("half a thought");
  // As if a paired device had typed it: the draft bears another principal's marker.
  const kept = await page.evaluate(() => {
    const keys = Object.keys(sessionStorage).filter((k) => k.startsWith("munsu.draft."));
    for (const k of keys) sessionStorage.setItem(k, JSON.stringify({ ...JSON.parse(sessionStorage.getItem(k)), principal: "another" }));
    return keys.length;
  });
  expect(kept).toBe(1);
  await page.reload();
  box = await openChat(page, rig, id);
  await expect(box).toHaveValue("");
  rig.munsu("stop", id, "--discard");
});

test("a restart of serve keeps the page and its draft, and the live views come back", async ({ page, rig, allowed }, info) => {
  const id = "serve." + info.project.name;
  const box = await composer(page, rig, id);
  await box.fill("half a thought");
  // Until the conversation is drawn its request can meet a serve that is ending.
  await expect(page.locator(".log .redacted")).toBeVisible();
  allowed.push(/ERR_(CONNECTION_REFUSED|INCOMPLETE_CHUNKED_ENCODING|CONNECTION_RESET|EMPTY_RESPONSE)/);
  let kept = await mark(page);
  await rig.restartServe();
  rig.munsu("send", id + "/soldier-1", "sent after the restart");
  await expect(page.locator(".log").getByText("sent after the restart")).toBeVisible();
  await expect(box).toHaveValue("half a thought");
  expect(await kept.same(), "the page reloaded").toBe(true);

  // A terminal that takes keys opens again when asked, as after any lost stream.
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/terminal");
  const status = page.locator("[data-term-status]");
  await expect(status).toHaveText("live");
  kept = await mark(page);
  await rig.restartServe();
  await page.getByRole("button", { name: "Reopen terminal" }).click();
  await expect(status).toHaveText("live");
  expect(await kept.same(), "the page reloaded").toBe(true);
  rig.munsu("stop", id, "--discard");
});

// The fake harness keeps no session file, so serve's answers for a running turn are stood in for
// here; TestComposerStop proves what serve does with the key.
test("a running turn offers queue or steer, and takes one stop", async ({ page, rig }, info) => {
  const id = "stop." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  await page.route("**/composer?uuid=*", (route) => route.fulfill({ json: {
    uuid: "u", gen: 1, steer: { ok: true }, blocked: null, notes: [], stop: { ok: true }, turn: { id: "t1", state: "running" },
  } }));
  const keys = [];
  await page.route("**/interrupt", (route) => {
    keys.push(route.request().postDataJSON());
    return route.fulfill({ json: { stopped: false, text: "The interrupt key was sent, but the session file does not show that the turn stopped." } });
  });
  await openChat(page, rig, id);
  await page.getByRole("button", { name: "Steer" }).click();
  await expect(page.getByRole("button", { name: "Send as steer" })).toBeVisible();
  const stop = page.getByRole("button", { name: "Stop the turn" });
  await checkView(page, info, "composer-running");
  await stop.click();
  await expect(page.getByText("does not show that the turn stopped")).toBeVisible();
  await expect(stop).toBeDisabled();
  expect(keys.map((k) => [k.gen, k.turn])).toEqual([[1, "t1"]]);
  rig.munsu("stop", id, "--discard");
});

// Opens the conversation of seat soldier-1 of task id and returns its message box.
async function openChat(page, rig, id) {
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  return page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" });
}

// Opens seat soldier-1 of a fresh task and returns its message box.
async function composer(page, rig, id) {
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  return openChat(page, rig, id);
}

test("a reply to a send clears only what was sent", async ({ page, rig }, info) => {
  const id = "late." + info.project.name;
  let release;
  const held = new Promise((r) => (release = r));
  await page.route("**/send", async (route) => { await held; await route.continue(); });
  const box = await composer(page, rig, id);
  const file = (name) => page.locator(".composer input[type=file]").setInputFiles({ name, mimeType: "text/plain", buffer: Buffer.from(name) });
  await file("first.txt");
  await box.fill("the first");
  await page.getByRole("button", { name: "Send", exact: true }).click();
  await box.fill("the next thought");
  await file("second.txt");
  await expect(page.getByRole("button", { name: "Remove second.txt" })).toBeVisible();
  release();
  await expect(page.getByRole("status").filter({ hasText: /^Sent\.$/ })).toHaveCount(1);
  await expect(box).toHaveValue("the next thought");
  await expect(page.getByRole("button", { name: "Remove first.txt" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Remove second.txt" })).toBeVisible();
  await page.reload();
  await expect(box).toHaveValue("the next thought");
  rig.munsu("stop", id, "--discard");
});

test("a send that answers after the box was left clears that text alone", async ({ page, rig }, info) => {
  const id = "left." + info.project.name;
  const held = [];
  await page.route("**/send", async (route) => { await new Promise((r) => held.push(r)); await route.continue(); });
  const box = await composer(page, rig, id);
  const send = page.getByRole("button", { name: "Send", exact: true });
  // The terminal view of the tab takes the box down, and coming back builds it again.
  const leaveAndReturn = async () => {
    if (info.project.name === "phone") {
      await page.getByRole("button", { name: "Agent actions" }).click();
      await page.getByRole("menuitem", { name: "Show terminal" }).click();
    } else {
      await page.getByRole("button", { name: "Terminal", exact: true }).click();
    }
    await expect(box).toHaveCount(0);
    await page.getByRole("button", { name: "Conversation", exact: true }).click();
  };
  // Back on the box while the send is pending: what went leaves it once the answer comes.
  await box.fill("gone soon");
  await send.click();
  await leaveAndReturn();
  await expect(box).toHaveValue("gone soon");
  await expect.poll(() => held.length).toBe(1);
  held[0]();
  await expect(box).toHaveValue("");
  // Typed anew after leaving: the late answer leaves it.
  await box.fill("sent");
  await send.click();
  await leaveAndReturn();
  await box.fill("newer");
  await expect.poll(() => held.length).toBe(2);
  const answered = page.waitForResponse("**/send");
  held[1]();
  await (await answered).finished();
  await leaveAndReturn();
  await expect(box).toHaveValue("newer");
  rig.munsu("stop", id, "--discard");
});

test("an answer about another generation steers and stops nothing", async ({ page, rig }, info) => {
  const id = "gen." + info.project.name;
  await page.route("**/composer?uuid=*", (route) => route.fulfill({ json: {
    uuid: "u", gen: 2, steer: { ok: true }, blocked: null, notes: [], stop: { ok: true }, turn: { id: "t2", state: "running" },
  } }));
  const read = page.waitForResponse("**/composer?uuid=*");
  await composer(page, rig, id);
  await (await read).finished();
  await expect(page.getByText("The seat restarted")).toBeVisible();
  await expect(page.getByRole("button", { name: "Stop the turn" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "Steer" })).toHaveCount(0);
  rig.munsu("stop", id, "--discard");
});

// The fake harness keeps no session file, so the turn is unknown and only its hook says busy.
test("a busy seat with no readable session takes a steer and no stop", async ({ page, rig }, info) => {
  const id = "busy." + info.project.name;
  const box = await composer(page, rig, id);
  const busy = path.join(rig.munsuHome, "tasks", id, "seats", "soldier-1", "rw", "busy");
  const hook = (state) => fs.writeFileSync(busy, "gen=1 state=" + state + "\n");
  // The fake writes the file itself as it starts, idle last.
  await expect.poll(() => fs.existsSync(busy) && fs.readFileSync(busy, "utf8")).toBe("gen=1 state=idle\n");
  // A failed turn leaves neither the hook nor a session saying whether one runs.
  hook("failed");
  await expect(page.getByText("cannot tell whether a turn is running")).toBeVisible({ timeout: 15000 });
  // The Enter that ends an IME composition in Safari sends nothing.
  await box.fill("half");
  await box.dispatchEvent("keydown", { key: "Enter", keyCode: 229 });
  await expect(box).toHaveValue("half");
  await expect(page.getByRole("status").filter({ hasText: /^Sent\.$/ })).toHaveCount(0);
  hook("busy");
  await expect(page.getByRole("button", { name: "Steer" })).toBeVisible({ timeout: 15000 });
  await expect(page.getByRole("button", { name: "Stop the turn" })).toBeDisabled();
  await expect(page.getByText("munsu cannot stop a turn of fake from here")).toBeVisible();
  await expect(page.getByRole("button", { name: "Open the terminal" })).toBeVisible();
  await expect(page.getByText("model unknown")).toHaveCount(0);
  await expect(box).toHaveAttribute("placeholder", /queued after this turn/);
  rig.munsu("stop", id, "--discard");
});
