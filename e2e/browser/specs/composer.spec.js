// The composer of the workspace: a message with a file and an @ name reaches the seat once.
import fs from "node:fs";
import { test, expect, signIn, checkView } from "../fixtures.js";

test("the composer sends a message with a pasted-in file and an @ name", async ({ page, rig }, info) => {
  const id = "compose." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await signIn(page, rig);
  await page.goto(rig.base + "/ui/shell");
  await page.getByRole("button", { name: id + " / soldier-1" }).click();
  const box = page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" });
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

  let sends = 0;
  page.on("request", (r) => { if (r.url().endsWith("/send")) sends++; });
  await send.click();
  await expect(page.getByText("Sent to " + id + "/soldier-1")).toBeVisible();
  await expect(box).toHaveValue("");
  await expect(page.getByRole("button", { name: "Remove shot.png" })).toHaveCount(0);
  expect(sends).toBe(1);
  rig.munsu("stop", id, "--discard");
});

test("a draft outlives a reload and not the sign-in that typed it", async ({ page, rig, context }, info) => {
  const id = "draft." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await signIn(page, rig);
  const open = async () => {
    await page.goto(rig.base + "/ui/shell");
    await page.getByRole("button", { name: id + " / soldier-1" }).click();
    return page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" });
  };
  let box = await open();
  await box.fill("half a thought");
  await page.reload();
  box = await open();
  await expect(box).toHaveValue("half a thought");
  // Leave first: an open page that finds its sign-in gone goes to /login on its own.
  await page.goto("about:blank");
  await context.clearCookies();
  await signIn(page, rig);
  box = await open();
  await expect(box).toHaveValue("");
  rig.munsu("stop", id, "--discard");
});

// The fake harness keeps no session file, so serve's answers for a running turn are stood in for
// here; TestComposerStop proves what serve does with the key.
test("a running turn offers queue or steer, and takes one stop", async ({ page, rig }, info) => {
  const id = "stop." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await signIn(page, rig);
  await page.route("**/composer?uuid=*", (route) => route.fulfill({ json: {
    uuid: "u", gen: 1, steer: { ok: true }, blocked: null, notes: [], stop: { ok: true }, turn: { id: "t1", state: "running" },
  } }));
  const keys = [];
  await page.route("**/interrupt", (route) => {
    keys.push(route.request().postDataJSON());
    return route.fulfill({ json: { stopped: false, text: "The interrupt key was sent, but the session file does not show that the turn stopped." } });
  });
  await page.goto(rig.base + "/ui/shell");
  await page.getByRole("button", { name: id + " / soldier-1" }).click();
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
