// The first thing a new user sees: a home with no project, served by a munsu serve of its own; then
// the same home when its tasks cannot be read.
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { test, expect, checkView } from "../fixtures.js";
import { openPage } from "../workspace.js";

test("a home without a project says what to do next", async ({ page, rig }, info) => {
  const home = fs.mkdtempSync(path.join(rig.root, "empty.")), mh = path.join(home, ".munsu");
  fs.mkdirSync(mh, { mode: 0o700 });
  fs.writeFileSync(path.join(mh, "config.yaml"), "projects: {}\n", { mode: 0o600 });
  let said = "";
  const serve = spawn(path.join(rig.bin, "munsu"), ["serve", "--listen", "127.0.0.1:0"], { env: { ...rig.env, HOME: home }, stdio: ["ignore", "pipe", "pipe"] });
  for (const out of [serve.stdout, serve.stderr]) out.on("data", (d) => { said += d; });
  try {
    await rig.waitFor("the link of the empty home", 15_000, () => /http:\/\/\S+\/open\?code=\S+/.test(said));
    const link = /http:\/\/\S+\/open\?code=\S+/.exec(said)[0];
    await page.goto(link);
    await expect(page).toHaveURL(new URL(link).origin + "/");
    const side = page.getByRole("navigation", { name: "Workbench" });
    await expect(side).toContainText("No project yet");
    await expect(side).toContainText("munsu init");
    await checkView(page, info, "empty-home");
    await page.getByRole("button", { name: "New task" }).click();
    await expect(page.getByRole("dialog", { name: "New task" }).getByLabel("Project")).toBeVisible();
    await page.keyboard.press("Escape");
    await openPage(page, info, "Settings");
    await expect(page.getByRole("button", { name: "Sign out" })).toBeVisible();
    await checkView(page, info, "empty-settings");

    fs.rmSync(path.join(mh, "tasks"), { recursive: true, force: true });
    fs.writeFileSync(path.join(mh, "tasks"), "");
    await page.goto(new URL(link).origin + "/");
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
