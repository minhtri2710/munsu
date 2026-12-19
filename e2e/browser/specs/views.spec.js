// The views outside a task's loop: sign-in (refused, then signed in), the devices page, the
// inbox of every task and a missing page, each checked for sideways scroll and tap targets.
import { test, expect, signIn, checkView } from "../fixtures.js";

test.describe("sign-in", () => {
  test("refuses a wrong token, then signs in", async ({ page, rig, allowed }, info) => {
    await page.goto(rig.base + "/");
    await expect(page).toHaveURL(rig.base + "/login");
    await expect(page.getByRole("heading", { name: "Sign in to the workbench" })).toBeVisible();
    await checkView(page, info, "sign-in");

    // The refused sign-in answers 401, the one console error this test expects.
    allowed.push(/status of 401 .*\/login\)$/);
    await page.getByLabel("API token").fill("not-the-token-" + "x".repeat(32));
    await page.getByRole("button", { name: "Sign in" }).click();
    await expect(page.getByRole("alert")).toContainText("not valid");
    await checkView(page, info, "sign-in-refused");

    await signIn(page, rig);
    await expect(page.getByRole("heading", { name: "Tasks", level: 1 })).toBeVisible();
  });
});

test.describe("other views", () => {
  test("devices, inbox and a missing page", async ({ page, rig, allowed }, info) => {
    await signIn(page, rig);
    await page.getByRole("link", { name: "Devices" }).click();
    await expect(page).toHaveURL(rig.base + "/devices");
    await expect(page.getByText("LAN pairing is off")).toBeVisible();
    await checkView(page, info, "devices");

    await page.getByRole("link", { name: "Inbox", exact: true }).click();
    await expect(page).toHaveURL(rig.base + "/inbox");
    await expect(page.getByRole("heading", { name: "Messages to the lead" })).toBeVisible();
    await checkView(page, info, "inbox-every-task");

    // Keyboard shortcuts, on a desktop: ? lists them, g t and g i go to tasks and the inbox, /
    // focuses the task filter, Ctrl K opens the go-to palette and Esc closes it.
    if (info.project.name === "desktop") {
      await page.keyboard.press("?");
      await expect(page.getByRole("dialog", { name: "Keyboard shortcuts" })).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(page.getByRole("dialog", { name: "Keyboard shortcuts" })).toBeHidden();
      await page.keyboard.press("g");
      await page.keyboard.press("t");
      await expect(page).toHaveURL(rig.base + "/");
      // / focuses the filter while a task is live, else opens the palette; either way the keys
      // typed next go into a field, not to the shortcuts.
      await page.keyboard.press("/");
      await expect(page.locator(":focus")).toHaveAttribute("type", "search");
      await page.keyboard.type("gi");
      await expect(page).toHaveURL(rig.base + "/");
      await page.keyboard.press("Escape");
      await expect(page.getByRole("dialog", { name: "Go to" })).toBeHidden();
      await page.evaluate(() => document.activeElement?.blur());
      await page.keyboard.press("Control+k");
      await expect(page.getByRole("dialog", { name: "Go to" })).toBeVisible();
      await page.keyboard.type("devices");
      await page.keyboard.press("Enter");
      await expect(page).toHaveURL(rig.base + "/devices");
      await page.keyboard.press("g");
      await page.keyboard.press("i");
      await expect(page).toHaveURL(rig.base + "/inbox");
    }

    // The missing page answers 404, the one console error this test expects.
    allowed.push(/status of 404 .*\/nowhere\)$/);
    const res = await page.goto(rig.base + "/nowhere");
    expect(res.status()).toBe(404);
    await expect(page.getByText("Nothing here")).toBeVisible();
    await checkView(page, info, "not-found");
    await page.getByRole("link", { name: "Back to tasks" }).click();
    await expect(page).toHaveURL(rig.base + "/");
  });
});
