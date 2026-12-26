// The first thing a new user sees: a home with no project, served by a munsu serve of its own; then
// the same home when its tasks cannot be read.
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { test, expect, checkView } from "../fixtures.js";
import { openPage, tab } from "../workspace.js";

test("a home without a project says what to do next", async ({ page, rig }, info) => {
  const home = fs.mkdtempSync(path.join(rig.root, "empty.")), mh = path.join(home, ".munsu");
  fs.mkdirSync(mh, { mode: 0o700 });
  fs.writeFileSync(path.join(mh, "config.yaml"), "projects: {}\n", { mode: 0o600 });
  let said = "";
  const serve = spawn(path.join(rig.bin, "munsu"), ["serve", "--listen", "127.0.0.1:0"], { env: { ...rig.env, HOME: home }, stdio: ["ignore", "pipe", "pipe"] });
  for (const out of [serve.stdout, serve.stderr]) out.on("data", (d) => { said += d; });
  try {
    await rig.waitFor("the address of the empty home", 15_000, () => /Open the workbench: http:\/\/\S+\/\n/.test(said));
    const home = /Open the workbench: (\S+)/.exec(said)[1];
    await page.goto(home);
    await expect(page).toHaveURL(home + "chats/new");
    await expect(tab(page)).toContainText("munsu init");
    await checkView(page, info, "empty-chat");
    await page.goto(home + "tasks");
    const side = page.getByRole("navigation", { name: "Workbench" });
    await expect(side).toContainText("No project yet");
    await expect(side).toContainText("munsu init");
    await checkView(page, info, "empty-home");
    await page.getByRole("button", { name: "New task" }).click();
    // With no project there is nothing to fill in; once there is one, the form says first that no
    // watcher runs, which serve would refuse the start for, and still lets it be pressed.
    const dialog = page.getByRole("dialog", { name: "New task" });
    await expect(dialog).toContainText("munsu init");
    await expect(dialog.getByRole("textbox")).toHaveCount(0);
    await checkView(page, info, "new-task-no-project");
    fs.writeFileSync(path.join(mh, "config.yaml"), `projects: {app: {path: ${rig.repo}}}\n`, { mode: 0o600 });
    await expect(dialog.getByLabel("Project")).toHaveValue("app");
    await expect(dialog).toContainText("watcher is stopped");
    await expect(dialog.getByRole("button", { name: "Start" })).toBeEnabled();
    await checkView(page, info, "new-task-no-watcher");
    await page.keyboard.press("Escape");
    await openPage(page, info, "Settings");
    await expect(page.getByRole("button", { name: "Manage paired devices" })).toBeVisible();
    await expect(page.getByRole("button", { name: "Sign out" })).toHaveCount(0);
    await checkView(page, info, "empty-settings");

    fs.rmSync(path.join(mh, "tasks"), { recursive: true, force: true });
    fs.writeFileSync(path.join(mh, "tasks"), "");
    await page.goto(home + (info.project.name === "phone" ? "tasks" : ""));
    if (info.project.name === "desktop") await expect(tab(page)).toContainText("munsu doctor");
    await expect(side.getByRole("alert")).toContainText("the tasks cannot be read");
    await checkView(page, info, "tree-error");
    await page.getByRole("button", { name: /^Go to/ }).click();
    await expect(page.getByRole("dialog", { name: "Go to" }).getByRole("option", { name: "Settings" })).toBeVisible();
  } finally {
    // The page asks serve again once its stream ends, so it goes first.
    await page.goto("about:blank");
    serve.kill("SIGTERM");
    await new Promise((r) => (serve.exitCode !== null || serve.signalCode ? r() : serve.once("exit", r)));
  }
});
