// A workflow built in the browser at each viewport: a task, a review gate and a branch for each
// outcome. It is saved, edited and saved again, refused over a file changed on disk, then run:
// the run page draws the same diagram from the run's steps with their states.
import fs from "node:fs";
import path from "node:path";
import { test, expect, signIn, mark, checkView } from "../fixtures.js";

const brief = [
  "Add made.txt.",
  "soldier: echo made > made.txt && git add made.txt && git commit -qm made && munsu done -m made",
  "reviewer: munsu done PASS -m ok",
].join("\n");

test("a workflow is created, edited and run from the browser", async ({ page, rig, allowed }, info) => {
  const name = "made-" + info.project.name;
  const file = path.join(rig.munsuHome, "formulas", name + ".yaml");
  const editor = page.locator("[id$=__editor]");
  const box = (id) => page.locator(`[data-box="${id}"]`);
  // step waits for the editor to show the step id, after the answer to the action before it.
  const editing = (id) => expect(page.locator(`[data-editing="${id}"]`)).toBeVisible();
  const add = async (n, id) => {
    await page.locator("[id$=__add-step]").click();
    await editing("step-" + n);
    await page.locator("[id$=__step-id]").fill(id);
  };
  const update = async (id) => {
    const answered = page.waitForResponse((r) => r.url().endsWith("/workflows/editor"));
    await page.locator("[id$=__apply]").click();
    await answered;
    await editing(id);
  };
  const save = async () => {
    await page.locator("[id$=__preview]").click();
    await expect(page.locator(".yaml")).toContainText("name: " + name);
    await page.locator("[id$=__save]").click();
  };

  await signIn(page, rig);
  await page.goto(rig.base + "/workflows");
  await page.getByRole("link", { name: "New workflow" }).click();
  const kept = await mark(page);
  await page.locator("[id$=__wf-name]").fill(name);
  await page.locator("[id$=__step-id]").fill("build");
  await page.locator("[id$=__step-layout]").fill("webloop");
  await page.locator("[id$=__step-brief]").fill(brief);

  await add(2, "review");
  // Choosing a kind alone redraws nothing; its button takes it.
  await page.locator("[id$=__step-brief]").fill("kept until the kind is taken");
  await page.locator("[id$=__step-kind]").selectOption("review");
  await expect(page.locator("[id$=__step-brief]")).toHaveValue("kept until the kind is taken");
  await page.locator("[id$=__apply-kind]").click();
  await expect(page.locator("[data-note]")).toContainText("no brief; dropped from review");
  await page.locator("[id$=__step-of]").selectOption("build");
  await page.locator("[id$=__step-trigger]").check();

  await add(3, "ship");
  await page.locator("[id$=__step-when]").selectOption("review|pass");
  await page.locator("[id$=__step-layout]").fill("webloop");
  await page.locator("[id$=__step-brief]").fill("Wait.");
  await add(4, "fix");
  await page.locator("[id$=__step-when]").selectOption("review|fail");
  await page.locator("[id$=__step-layout]").fill("webloop");
  await page.locator("[id$=__step-brief]").fill("Wait.");
  // Enter in a field takes the fields in, and nothing more.
  const entered = page.waitForResponse((r) => r.url().endsWith("/workflows/editor"));
  await page.locator("[id$=__step-layout]").press("Enter");
  await entered;
  await editing("fix");
  await update("fix");

  // Choosing another box keeps what was typed; a box is reachable by keyboard.
  await page.locator("[id$=__step-brief]").fill("Fix what the review found.");
  await box("build").focus();
  await page.keyboard.press("Enter");
  await editing("build");
  await expect(page.locator("[id$=__step-brief]")).toHaveValue(brief);
  await box("fix").click();
  await editing("fix");
  await expect(page.locator("[id$=__step-brief]")).toHaveValue("Fix what the review found.");
  await expect(box("review")).toHaveAccessibleName("review, review");
  await expect(editor.locator("[data-unsaved]")).toBeVisible();
  await checkView(page, info, "editor-draft");

  // Removing a step others name asks first.
  await box("review").click();
  await editing("review");
  await page.locator("[id$=__remove-step]").click();
  await expect(page.locator("[data-removing]")).toContainText("ship no longer needs review");
  await checkView(page, info, "editor-remove");
  await page.getByRole("button", { name: "Keep it" }).click();
  await expect(page.locator("[data-removing]")).toHaveCount(0);

  await page.locator("[id$=__preview]").click();
  await expect(page.locator(".yaml")).toContainText("when:");
  await checkView(page, info, "editor-preview");
  expect(fs.existsSync(file), "written before Save").toBe(false);
  await page.locator("[id$=__save]").click();
  await expect(page.locator("[id$=__editor-outcome]")).toContainText("Saved " + name);
  await expect(page).toHaveURL(rig.base + "/workflows/edit/" + name);
  await expect(editor.locator("[data-unsaved]")).toBeHidden();
  await checkView(page, info, "editor-saved");

  // A second save works from the same page.
  await box("ship").click();
  await editing("ship");
  await page.locator("[id$=__step-brief]").fill("Wait to ship.");
  await expect(editor.locator("[data-unsaved]")).toBeVisible();
  await save();
  await expect(page.locator("[id$=__editor-outcome]")).toContainText("Saved " + name);
  expect(fs.readFileSync(file, "utf8")).toContain("Wait to ship.");

  // A file changed on disk since is not overwritten, and the draft stays on screen.
  const outside = fs.readFileSync(file, "utf8") + "\n";
  fs.writeFileSync(file, outside);
  await page.locator("[id$=__step-brief]").fill("My unsaved brief.");
  allowed.push(/status of 409 .*\/workflows\/editor\)$/);
  await save();
  await expect(page.locator("[id$=__editor-outcome] .outcome-refused")).toContainText("changed since you opened it");
  await expect(page.locator("[id$=__step-brief]")).toHaveValue("My unsaved brief.");
  expect(fs.readFileSync(file, "utf8")).toBe(outside);
  expect(await kept.same(), "the editor reloaded").toBe(true);
  await checkView(page, info, "editor-stale");

  // Leaving with unsaved work asks.
  const asked = page.waitForEvent("dialog");
  const left = page.goto(rig.base + "/workflows");
  const dialog = await asked;
  expect(dialog.type()).toBe("beforeunload");
  await dialog.accept();
  await left;

  await page.getByRole("link", { name: "Run " + name, exact: true }).click();
  await page.getByRole("combobox", { name: "Project", exact: true }).selectOption("app");
  const run = await page.locator('input[name="id"]').inputValue();
  await page.getByRole("button", { name: "Run workflow" }).click();
  await page.getByRole("link", { name: "Open run" }).click();
  const status = () => rig.json("formula", "status", run);
  await expect(box("ship")).toHaveAccessibleName(/^ship, task, /);
  await expect(box("review")).toHaveAccessibleName("review, review, done pass", { timeout: 120_000 });
  await expect(box("fix")).toHaveAccessibleName("fix, task, skipped", { timeout: 30_000 });
  await expect(box("ship")).not.toHaveAccessibleName("ship, task, waiting", { timeout: 60_000 });
  await box("ship").click();
  await expect(page).toHaveURL(rig.base + "/workflows/" + run);
  await expect(page.locator("[id$=__step-ship]")).toBeFocused();
  await expect(page.locator("[id$=__step-ship]")).toBeInViewport();

  // The run page's refresh keeps where the diagram was scrolled, which a narrow screen needs.
  const size = page.viewportSize();
  // It is scrolled as the window becomes a phone's, before the workspace is drawn again as one.
  const scrolled = () => page.locator("[data-diagram]").evaluate((el) => el.scrollLeft);
  await page.locator("[data-diagram]").evaluate((el) => matchMedia("(max-width: 759px)").addEventListener("change", () => (el.scrollLeft = el.scrollWidth), { once: true }));
  await page.setViewportSize({ width: 320, height: size.height });
  await expect(page.getByRole("tree")).toHaveCount(0);
  const left320 = await scrolled();
  expect(left320).toBeGreaterThan(0);
  const drawn = await page.locator("[data-diagram]").elementHandle();
  await page.waitForFunction((el) => !el.isConnected, drawn, { timeout: 15_000 });
  await expect.poll(scrolled).toBe(left320);
  await page.setViewportSize(size);
  await checkView(page, info, "editor-run");

  for (const step of status().steps) {
    if (step.kind !== "review" && step.task && rig.task(step.task)) rig.munsu("stop", step.task, "--discard");
  }
});
