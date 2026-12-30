// A workflow built in the browser at each viewport: a task, a review gate and a branch for each
// outcome. It is saved, edited and saved again, refused over a file changed on disk, then run:
// the run page draws the same diagram from the run's steps with their states.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, mark, checkView, room } from "../fixtures.js";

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

  await openHome(page, rig);
  await page.goto(rig.base + "/workflows");
  await page.getByRole("link", { name: "New workflow" }).click();
  const kept = await mark(page);
  await page.locator("[id$=__wf-name]").fill(name);
  // Undo goes back every change of a new workflow, keeps its name and the focus, and then has no more.
  const steps = page.locator("[data-box]"), undo = page.locator("[id$=__undo]");
  for (const n of [2, 3]) {
    await page.locator("[id$=__add-step]").click();
    await expect(steps).toHaveCount(n);
  }
  await undo.focus();
  for (const n of [2, 1]) {
    await page.keyboard.press("Enter");
    await expect(steps).toHaveCount(n);
    await expect(undo).toBeFocused();
  }
  await expect(undo).toBeDisabled();
  await expect(page.locator("[id$=__wf-name]")).toHaveValue(name);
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

  // Dragging from a box's dot to another box connects them, a cycle is refused at once, the same
  // drag disconnects, and Undo and Ctrl Z go back.
  const answer = async (act) => {
    const answered = page.waitForResponse((r) => r.url().endsWith("/workflows/editor"));
    await act();
    await answered;
    await expect(page.locator("[id$=__add-step]")).toBeEnabled();
  };
  const drag = async (from, to, says) => {
    const dot = page.locator('[data-dot][data-at="' + (await box(from).getAttribute("data-at")) + '"]');
    await dot.scrollIntoViewIfNeeded();
    const a = await dot.boundingBox(), b = await box(to).boundingBox();
    const x = a.x + a.width / 2, y = a.y + 10, tx = b.x + b.width / 2, ty = b.y + b.height / 2;
    if (info.project.name === "phone") {
      const touch = await page.context().newCDPSession(page);
      const send = (type, at) => touch.send("Input.dispatchTouchEvent", { type, touchPoints: at ? [{ x: at[0], y: at[1] }] : [] });
      await send("touchStart", [x, y]);
      await send("touchMove", [(x + tx) / 2, (y + ty) / 2]);
      await send("touchMove", [tx, ty]);
      await expect(page.locator("[data-hint]")).toContainText(says);
      await answer(() => send("touchEnd"));
      await touch.detach();
    } else {
      await page.mouse.move(x, y);
      await page.mouse.down();
      await page.mouse.move(tx, ty, { steps: 4 });
      await expect(page.locator("[data-hint]")).toContainText(says);
      await answer(() => page.mouse.up());
    }
  };
  const needs = (id, need) => expect(editor.getByRole("listitem").filter({ hasText: id + ", task" })).toContainText(need);
  await drag("ship", "fix", "Release to have fix wait on ship");
  await editing("fix");
  await needs("fix", "needs review and ship");
  allowed.push(/status of 400 .*\/workflows\/editor\)$/);
  await drag("fix", "build", "Release to have build wait on fix");
  await expect(page.locator("[data-note]")).toContainText("build cannot wait on fix, which would close a cycle");
  await drag("ship", "fix", "Release to disconnect fix from ship");
  await needs("fix", "needs review, when");
  await answer(() => page.locator("[id$=__undo]").click());
  await needs("fix", "needs review and ship");
  await box("fix").focus();
  await answer(() => page.keyboard.press("Control+z"));
  await needs("fix", "needs review, when");
  // The keyboard's way to the same edge, and Delete, which asks as the button does.
  await page.getByRole("checkbox", { name: "ship (task)" }).focus();
  await page.keyboard.press("Space");
  await update("fix");
  await needs("fix", "needs review and ship");
  await answer(() => page.locator("[id$=__undo]").click());
  await needs("fix", "needs review, when");
  await box("ship").focus();
  await answer(() => page.keyboard.press("Delete"));
  await expect(page.locator("[data-removing]")).toContainText("Remove ship?");
  await page.getByRole("button", { name: "Keep it" }).click();
  await expect(page.locator("[data-removing]")).toHaveCount(0);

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
  expect(await room(page.locator("[id$=__step-kind]")), "the kind is cut").toBeGreaterThanOrEqual(0);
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
  // The change adds the approvals without which nothing would review ship and fix.
  const saved = fs.readFileSync(file, "utf8"), indent = saved.match(/^ *(?=- )/m)[0];
  const outside = saved + ["ship", "fix"].map((of) => `${indent}- {id: ${of}-ok, kind: approval, of: ${of}}\n`).join("");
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
  await page.evaluate(() => addEventListener("resize", () => {
    const el = document.querySelector("[data-diagram]");
    el.scrollLeft = el.scrollWidth;
  }, { once: true }));
  await page.setViewportSize({ width: 320, height: size.height });
  await expect(page.getByRole("tree")).toHaveCount(0);
  await expect.poll(scrolled).toBeGreaterThan(0);
  const left320 = await scrolled();
  const drawn = await page.locator("[data-diagram]").elementHandle();
  await page.waitForFunction((el) => !el.isConnected, drawn, { timeout: 15_000 });
  await expect.poll(scrolled).toBe(left320);
  await page.setViewportSize(size);
  await checkView(page, info, "editor-run");

  for (const step of status().steps) {
    if (step.kind !== "review" && step.task && rig.task(step.task)) rig.munsu("stop", step.task, "--discard");
  }
});
