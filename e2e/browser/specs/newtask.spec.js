// New task: what was typed outlives a closed dialog, and the project is the one being looked at
// or one the person chooses, never the first of the list.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome } from "../fixtures.js";

test("New task keeps its text and guesses no project", async ({ page, rig }, info) => {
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
    await dialog.getByRole("button", { name: "Start" }).click();
    await expect(dialog).toBeHidden();
    // The run on screen names its project, and the started text is gone.
    await page.goto(rig.base + "/tasks/kept." + info.project.name + "/seats/soldier-1/chat");
    await expect(page.getByRole("textbox", { name: /^Message to/ })).toBeVisible();
    if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
    await open();
    await expect(dialog.getByLabel("Brief")).toHaveValue("");
    if (info.project.name !== "phone") await expect(project).toHaveValue("app");
    rig.munsu("stop", "kept." + info.project.name, "--discard");
  } finally {
    fs.writeFileSync(config, one);
  }
});
