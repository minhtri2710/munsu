// New task: what was typed outlives a closed dialog, and the project is the one being looked at
// or one the person chooses, never the first of the list.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome } from "../fixtures.js";

test("New task keeps its text and guesses no project", async ({ page, rig, allowed }, info) => {
  const config = path.join(rig.munsuHome, "config.yaml"), one = fs.readFileSync(config, "utf8");
  const open = () => info.project.name === "phone"
    ? page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "New task" }).click()
    : page.getByRole("navigation", { name: "Workbench" }).getByRole("button", { name: "New task", exact: true }).first().click();
  const dialog = page.getByRole("dialog", { name: "New task" });
  const project = dialog.getByLabel("Project");
  await openHome(page, rig);
  try {
    // One project is chosen for the person.
    await open();
    await expect(project).toHaveValue("app");
    await page.keyboard.press("Escape");
    fs.writeFileSync(config, one + "  aaa-first:\n    path: " + rig.repo + "\n");
    await page.reload();
    await open();
    await expect(project).toHaveValue("");
    await dialog.getByLabel("Task id").fill("kept." + info.project.name);
    await dialog.getByLabel("Brief").fill("ten minutes of writing");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await open();
    await expect(dialog.getByLabel("Brief")).toHaveValue("ten minutes of writing");
    // No project, no start: the field's own check stops it.
    await dialog.getByRole("button", { name: "Start" }).click();
    expect(await project.evaluate((el) => el.validity.valueMissing)).toBe(true);
    await expect(dialog).toBeVisible();
    await project.selectOption("app");
    // By keyboard, a refusal takes the focus, and a start leaves it in the new task's tab.
    const start = dialog.getByRole("button", { name: "Start" }), layout = dialog.getByLabel("Layout");
    allowed.push(/status of 4\d\d .*\/tasks\)$/);
    await layout.fill("no-such-layout");
    await start.press("Enter");
    await expect(dialog.locator(".refusal")).toBeFocused();
    await layout.fill("");
    await start.press("Enter");
    await expect(dialog).toBeHidden();
    const inTab = () => page.evaluate(() => !!document.activeElement.closest(".tab-body:not([hidden])"));
    await expect.poll(inTab).toBe(true);
    // The run on screen names its project, and the started text is gone.
    await page.goto(rig.base + "/tasks/kept." + info.project.name + "/seats/soldier-1/chat");
    await expect(page.getByRole("textbox", { name: /^Message to/ })).toBeVisible();
    if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
    await open();
    await expect(dialog.getByLabel("Brief")).toHaveValue("");
    if (info.project.name !== "phone") {
      await expect(project).toHaveValue("app");
      await page.keyboard.press("Escape");
      // A stop's answers take the focus, and closing its dialog leaves it in the open tab.
      await page.getByRole("treeitem", { name: /^kept\.desktop, / }).hover();
      await page.getByRole("treeitem", { name: /^kept\.desktop, / }).getByRole("button").last().click();
      await page.getByRole("menuitem", { name: "Preview stop…" }).press("Enter");
      const stop = page.getByRole("dialog", { name: "Stop kept.desktop" });
      await stop.getByRole("checkbox").check();
      await stop.getByRole("button", { name: "Preview" }).press("Enter");
      await expect(stop.locator(".result")).toBeFocused();
      await stop.getByRole("button", { name: "Stop kept.desktop" }).press("Enter");
      await expect(stop.getByRole("button", { name: "Close", exact: true }).last()).toBeVisible();
      await expect(stop.locator(".result")).toBeFocused();
      await page.keyboard.press("Escape");
      await expect(stop).toBeHidden();
      await expect.poll(inTab).toBe(true);
      // Also once the open tab, which is of that run, shows its record.
      await expect(page.getByRole("textbox", { name: /^Message to/ })).toHaveCount(0);
      await expect.poll(inTab).toBe(true);
    } else rig.munsu("stop", "kept.phone", "--discard");
  } finally {
    fs.writeFileSync(config, one);
  }
});
