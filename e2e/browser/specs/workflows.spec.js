// A formula run from the CLI, read and decided in the browser at each viewport: the list counts
// the decision it awaits, the run page shows the graph and its seat's hand-in; a decision whose
// binding moved is refused, the bound one asks for its confirmation, which approves, and the
// approved branch launches.
import fs from "node:fs";
import path from "node:path";
import { test, expect, signIn, mark, checkView } from "../fixtures.js";

const formulaYAML = `name: wfweb
steps:
  - id: build
    layout: webloop
    brief: "soldier: echo wf > wf.txt && git add wf.txt && git commit -qm wf && munsu done -m wf"
  - {id: go, kind: approval, of: build}
  - {id: ship, needs: [go], when: {step: go, outcome: approved}, layout: webloop, brief: "Wait."}
`;

test("a workflow run awaits the lead, who approves it", async ({ page, rig, allowed }, info) => {
  fs.mkdirSync(path.join(rig.munsuHome, "formulas"), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(rig.munsuHome, "formulas", "wfweb.yaml"), formulaYAML, { mode: 0o600 });
  const run = rig.json("formula", "run", "wfweb", "--project", "app");
  const status = () => rig.json("formula", "status", run.id);
  await rig.waitFor("the build hand-in", 90_000, () => status().steps[1].sha);
  const build = status().steps[0].task;

  await signIn(page, rig);
  await page.goto(rig.base + "/workflows");
  const row = page.locator(`[data-workflow="${run.id}"]`);
  await expect(row).toContainText("awaiting you");
  await checkView(page, info, "workflows");
  await row.getByRole("link", { name: "wfweb" }).click();
  await expect(page).toHaveURL(rig.base + "/workflows/" + run.id);
  await expect(page.locator('[data-step="go"]')).toHaveAttribute("data-state", "running");
  await expect(page.locator('[data-step="ship"]')).toHaveAttribute("data-state", "waiting");
  const decision = page.locator('[data-decision="go"]');
  await expect(decision).toContainText(build);
  await checkView(page, info, "workflow-run");

  // A confirmation whose revision moved since the page showed it is refused in place, and the
  // page stays as it was.
  const kept = await mark(page);
  allowed.push(/status of 409 .*\/decide\)$/);
  await decision.locator("form").first().evaluate((f) => { f.querySelector('[name="revision"]').value = "7"; });
  await decision.getByRole("button", { name: /^Approve/ }).click();
  await expect(page.locator("#outcome .outcome-refused")).toContainText("revision 0, not 7");
  await checkView(page, info, "workflow-refused");

  // The bound decision, rendered again by the poll, asks for its confirmation, which approves;
  // the approved branch launches.
  await expect(decision.locator('[name="revision"]').first()).toHaveValue("0", { timeout: 10_000 });
  await decision.getByRole("button", { name: /^Approve/ }).click();
  await expect(page.locator("#outcome")).toContainText("Approve go?");
  expect(status().steps[1].attempts ?? [], "a request decided").toHaveLength(0);
  await page.locator("#outcome").getByRole("button", { name: /^Confirm: Approve/ }).click();
  await expect(page.locator("#outcome")).toContainText("Approved go");
  await expect(page.locator('[data-step="go"]')).toHaveAttribute("data-outcome", "approved", { timeout: 10_000 });
  await expect(page.getByText("No step awaits a decision.")).toBeVisible();
  await expect(page.locator('[data-step="ship"]')).not.toHaveAttribute("data-state", "waiting", { timeout: 60_000 });
  expect(await kept.same(), "the run page reloaded").toBe(true);
  await checkView(page, info, "workflow-approved");

  const ship = status().steps[2].task;
  for (const id of [build, ship]) {
    if (id && rig.task(id)) rig.munsu("stop", id, "--discard");
  }
});
