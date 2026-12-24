// A seat's page at each viewport: its generation, policy and capabilities, a hold the CLI sees, an
// action from a page of another generation refused in place, and a confirmed restart, which the
// page follows without a reload, then a fork and a rewind from the page.
import { test, expect, openHome, mark, checkView } from "../fixtures.js";
import { tab } from "../workspace.js";

// shown is whether the action's result is on screen, inside its tab.
const shown = (outcome) =>
  expect
    .poll(() => outcome.locator(".outcome").evaluate((e) => {
      const r = e.getBoundingClientRect();
      const t = e.closest(".tab-body").getBoundingClientRect();
      return r.top >= t.top && r.bottom <= t.bottom;
    }), { message: "the outcome is off screen" })
    .toBe(true);

test("inspect a seat, hold it, refuse a stale action, restart it", async ({ page, rig, allowed }, info) => {
  const id = "inspect." + info.project.name;
  rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", "turns\nWait.", "--wait=false");
  const inspect = () => rig.json("inspect", id + "/soldier-1");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id);
  await expect(page.locator('[data-seat="soldier-1"] .pill')).toHaveText("alive", { timeout: 60_000 });
  await page.locator('[data-seat="soldier-1"]').getByRole("link", { name: "Inspect" }).click();
  // A live run needs no uuid in its address; the page still refreshes on the run it shows.
  await expect(page).toHaveURL(rig.base + `/tasks/${id}/seats/soldier-1`);
  await expect(page.locator("[id$=__seat-state]")).toHaveAttribute("hx-get", new RegExp("uuid=" + inspect().uuid));
  const state = page.locator("[id$=__seat-state]");
  const outcome = tab(page).locator("[id$=__outcome]");
  await expect(state).toHaveAttribute("data-gen", "1");
  await expect(page.locator('[data-session="1"]')).toContainText("pane · write");
  await expect(page.locator('[data-session="1"]')).toContainText("unknown");
  await expect(page.locator('[data-capability="fork"]')).toHaveAttribute("data-state", "supported");
  await expect(page.locator('[data-capability="rewind"]')).toHaveAttribute("data-state", "supported");
  await checkView(page, info, "seat");
  const kept = await mark(page);

  // The hold the page puts on is munsu's own, and comes off the same way.
  await page.getByRole("button", { name: "Put on hold" }).click();
  await expect(outcome).toContainText("is on hold");
  expect(inspect().hold, "munsu inspect shows the hold").toBe(true);
  await expect(state.locator("[data-held]")).toBeVisible();
  await page.getByRole("button", { name: "Take off hold" }).click();
  await expect(outcome).toContainText("is off hold");
  expect(inspect().hold, "munsu inspect shows the hold came off").toBe(false);

  // A page that shows another generation than the seat's changes nothing. The boxes checked before
  // a refresh stay checked.
  const restart = tab(page).locator("form").filter({ has: page.getByRole("button", { name: "Restart" }) });
  await restart.getByText("end generation 1").click();
  await restart.getByText("start a new conversation").click();
  await page.evaluate(() => { document.querySelector("[id$=__seat-state]").dataset.seen = "1"; });
  await expect(page.locator("[id$=__seat-state]:not([data-seen])")).toBeVisible({ timeout: 30_000 });
  await expect(restart.locator('[name="confirm"]')).toBeChecked();
  allowed.push(/status of 409 .*\/restart\)$/);
  await restart.evaluate((f) => { f.querySelector('[name="gen"]').value = "7"; });
  await restart.getByRole("button", { name: "Restart" }).click();
  await expect(outcome.locator(".outcome-refused")).toContainText("generation 1 now, not 7");
  expect(inspect().gen, "a refused restart started a generation").toBe(1);
  await checkView(page, info, "seat-refused");

  await restart.evaluate((f) => { f.querySelector('[name="gen"]').value = "1"; });
  await restart.getByRole("button", { name: "Restart" }).click();
  await expect(outcome).toContainText("restarted", { timeout: 60_000 });
  await expect(state).toHaveAttribute("data-gen", "2");
  await expect(page.locator('[data-session="1"]')).toHaveAttribute("data-outcome", "replaced");
  await expect(restart.locator('[name="confirm"]')).not.toBeChecked();
  expect(await kept.same(), "the seat page reloaded").toBe(true);
  await checkView(page, info, "seat-restarted");

  // The fork form posts in place and starts a task whose seat says where it came from.
  const fork = tab(page).locator("form").filter({ has: page.getByRole("button", { name: "Fork" }) });
  const forked = "fork." + info.project.name;
  await fork.getByLabel("New task id").fill(forked);
  await fork.getByText("start another agent from generation 2").click();
  await fork.getByRole("button", { name: "Fork" }).click();
  await expect(outcome).toContainText("Forked " + forked, { timeout: 60_000 });
  await shown(outcome);
  expect(rig.json("inspect", forked + "/soldier-1").forked.task).toBe(id);
  expect(await kept.same(), "the seat page reloaded").toBe(true);
  await checkView(page, info, "seat-forked");

  // A second turn, then the turns are read when asked for, and the seat goes back to the first.
  rig.munsu("send", id + "/soldier-1", "go on");
  const turns = () => rig.json("rewind", id + "/soldier-1").points;
  await expect.poll(() => turns().length, { timeout: 60_000 }).toBe(2);
  await expect(page.locator("[data-turn]")).toHaveCount(0);
  await page.getByRole("button", { name: "Rewind: list turns" }).click();
  await expect(page.locator("[data-turn]")).toHaveCount(2);
  const rewind = tab(page).locator("form").filter({ has: page.getByRole("button", { name: "Rewind", exact: true }) });
  await checkView(page, info, "seat-turns");
  await rewind.getByLabel("Go back to the end of").selectOption("bbbbbbb1");
  await rewind.getByText("drop the later turns").click();
  await rewind.getByRole("button", { name: "Rewind", exact: true }).click();
  await expect(outcome).toContainText("rewound", { timeout: 60_000 });
  await shown(outcome);
  await expect(state).toHaveAttribute("data-gen", "3");
  await expect(page.locator('[data-rewound="copied"]')).toContainText("bbbbbbb1", { timeout: 30_000 });
  expect(turns().map((p) => p.id), "the rewound conversation").toEqual(["bbbbbbb1"]);
  expect(await kept.same(), "the seat page reloaded").toBe(true);
  await checkView(page, info, "seat-rewound");

  // Once the task stops the page stays on that run, read-only.
  rig.munsu("stop", id, "--discard");
  await expect(state).toContainText("read-only", { timeout: 30_000 });
  await expect(page.getByRole("button", { name: "Restart" })).toHaveCount(0);
  await checkView(page, info, "seat-stopped");
});
