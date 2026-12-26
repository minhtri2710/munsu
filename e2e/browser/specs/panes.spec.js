// The workspace's own parts: panes and tabs that keep what is typed in them, the layout across a
// reload, the banner of a task that waits, a part that fails, and two windows of four live panes.
import { test, expect, openHome, checkView } from "../fixtures.js";
import { agent, tab, task } from "../workspace.js";

test.use({ serviceWorkers: "block" });

const start = (rig, id) => rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", "Wait.");
const chat = (id) => "/tasks/" + id + "/seats/soldier-1/chat";

test("panes split, resize, take a tab and come back after a reload", async ({ page, rig }, info) => {
  test.skip(info.project.name === "phone", "a phone shows one screen at a time");
  const id = "panes.desktop";
  start(rig, id);
  await openHome(page, rig);
  await agent(page, info, id, "soldier-1").click();
  const box = page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" });
  await box.fill("kept while its tab moves");
  await box.evaluate((el) => { el.dataset.same = "1"; });
  const panes = page.locator("[data-pane]");
  const split = (name) => panes.first().getByRole("button", { name, exact: true }).click();
  await split("Split right");
  await split("Split down");
  await split("Split down");
  await expect(panes).toHaveCount(4);
  await expect(panes.first().getByRole("button", { name: "Split right: four panes at most" })).toBeDisabled();
  await checkView(page, info, "four-panes");

  // A separator takes the keyboard, and reports its place.
  const sep = page.getByRole("separator", { name: "Resize panes left and right" });
  const was = Number(await sep.getAttribute("aria-valuenow"));
  await sep.focus();
  await page.keyboard.press("ArrowRight");
  await expect(sep).toHaveAttribute("aria-valuenow", String(was + 5));

  // Moving the tab to another pane neither rebuilds it nor loses what was typed.
  await panes.first().getByRole("tab", { name: id + " / soldier-1" }).click();
  await panes.first().getByRole("button", { name: "Pane actions" }).click();
  await page.getByRole("menuitem", { name: "Move tab to pane 4" }).click();
  await expect(panes.last().getByRole("tab", { name: id + " / soldier-1" })).toHaveAttribute("aria-selected", "true");
  await expect(box).toHaveValue("kept while its tab moves");
  await expect(box).toHaveAttribute("data-same", "1");

  const tabs = await page.getByRole("tab").allInnerTexts();
  await page.reload();
  await expect(panes).toHaveCount(4);
  expect(await page.getByRole("tab").allInnerTexts()).toEqual(tabs);
  for (const n of [4, 3, 2]) await page.getByRole("button", { name: "Close pane " + n }).click();
  await expect(panes).toHaveCount(1);
  rig.munsu("stop", id, "--discard");
});

test("a task that waits shows in the filters and the banner", async ({ page, rig }, info) => {
  const id = "calm." + info.project.name, held = "held." + info.project.name;
  for (const t of [id, held]) start(rig, t);
  rig.munsu("hold", held + "/soldier-1");
  // A stream's first tree can be a second old, and a hold it lacks would raise the count later.
  await expect.poll(async () => (await (await page.request.get(rig.base + "/ui/tree")).json()).runs.find((r) => r.id === held)?.needs).toEqual(["soldier-1 is on hold"]);
  await openHome(page, rig);
  await expect(task(page, info, held)).toHaveAccessibleName(/needs you: soldier-1 is on hold/);
  const show = page.getByRole("group", { name: "Show" });
  await show.getByRole("button", { name: /^Needs you/ }).click();
  await expect(task(page, info, id)).toHaveCount(0);
  await checkView(page, info, "filter-needs-you");
  if (info.project.name === "desktop") {
    // The narrower tree of a smaller window still holds every filter.
    const size = page.viewportSize();
    for (const width of [768, 1024]) {
      await page.setViewportSize({ width, height: 900 });
      const spill = await show.evaluate((el) => el.lastElementChild.getBoundingClientRect().right - el.getBoundingClientRect().right);
      expect(spill, "the filters spill out at " + width).toBeLessThanOrEqual(0);
    }
    await page.setViewportSize(size);
  }
  await show.getByRole("button", { name: /^All/ }).click();
  await agent(page, info, id, "soldier-1").click();
  const banner = page.getByRole("region", { name: "Waiting on you" });
  await expect(banner).toContainText(held + " · soldier-1 is on hold");
  await checkView(page, info, "banner");
  await banner.getByRole("button", { name: /^Open/ }).last().click();
  await expect(banner).toHaveCount(0);
  await expect(page).toHaveURL(rig.base + "/tasks/" + held);
  await expect(page.locator("[data-pane]")).toHaveCount(info.project.name === "phone" ? 0 : 2);

  // The count is in the title from the start, and is said only once it rises.
  const said = page.getByRole("status").filter({ hasText: /needs? you$/ });
  const n = Number(/^\((\d+)\) /.exec(await page.title())?.[1]);
  expect(n).toBeGreaterThan(0);
  await expect(said).toHaveCount(0);
  rig.munsu("hold", id + "/soldier-1");
  await expect(said).toHaveText(n + 1 + " tasks need you");
  await expect(page).toHaveTitle(new RegExp("^\\(" + (n + 1) + "\\) "));
  rig.munsu("hold", id + "/soldier-1", "--off");
  await expect(said).toHaveCount(0);
  for (const t of [id, held]) rig.munsu("stop", t, "--discard");
});

test("the first Tab offers a way past the tree to the focused pane's message box", async ({ page, rig }, info) => {
  test.skip(info.project.name === "phone", "a phone shows one screen at a time");
  const id = "skip." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const box = page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" });
  await expect(box).toBeVisible();
  // One pane, then four: the box is the focused pane's.
  for (const splits of [0, 3]) {
    for (let i = 0; i < splits; i++) await page.getByRole("button", { name: "Split right", exact: true }).first().click();
    if (splits) await box.click();
    await page.evaluate(() => document.activeElement.blur());
    await page.reload();
    await expect(box).toBeVisible();
    await page.keyboard.press("Tab");
    await expect(page.getByRole("button", { name: "Skip to the open tab" })).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(box).toBeFocused();
  }
  rig.munsu("stop", id, "--discard");
});

test("the keyboard alone moves between panes and tree rows", async ({ page, rig }, info) => {
  test.skip(info.project.name === "phone", "a phone shows one screen at a time");
  const id = "keys.desktop";
  start(rig, id);
  await openHome(page, rig);
  await page.goto(rig.base + "/workflows");
  const panes = page.locator("[data-pane]"), first = panes.first();
  const choose = async (name) => {
    await page.keyboard.press("Control+k");
    await page.keyboard.type(name);
    await page.keyboard.press("Enter");
    await expect(page.getByRole("dialog")).toHaveCount(0);
  };
  await first.getByRole("button", { name: "Split right", exact: true }).click();
  await expect(panes.last()).toHaveClass(/focused/);
  await choose("Schedules");
  await expect(panes.last().getByRole("tab", { name: "Schedules" })).toHaveAttribute("aria-selected", "true");
  // What is chosen next opens in the pane the focus went to.
  const back = first.getByRole("tab", { name: "Workflows" });
  const stops = await page.locator("a[href], button, input, select, textarea, summary, [tabindex]").count();
  for (let i = 0; i < stops && !(await back.evaluate((el) => el === document.activeElement)); i++) await page.keyboard.press("Shift+Tab");
  await expect(back).toBeFocused();
  await expect(first).toHaveClass(/focused/);
  await choose("Devices");
  await expect(first.getByRole("tab", { name: "Devices" })).toHaveAttribute("aria-selected", "true");
  // One that is open in the other pane goes there and stays, though the dialog gives the focus back.
  await first.getByRole("tab", { name: "Devices" }).focus();
  await choose("Schedules");
  await expect.poll(() => page.evaluate(() => document.activeElement.closest("[data-tab]")?.getAttribute("aria-label"))).toBe("Schedules");
  await expect(panes.last()).toHaveClass(/focused/);

  // The row the arrows reached is the tree's one stop, so Shift+Tab leaves the tree.
  await page.getByRole("treeitem").first().focus();
  await page.keyboard.press("ArrowDown");
  await expect(page.getByRole("treeitem").nth(1)).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(page.locator("[role=treeitem]:focus")).toHaveCount(0);
  rig.munsu("stop", id, "--discard");
});

test("columns that do not fit show one pane, never slivers", async ({ page, rig }, info) => {
  test.skip(info.project.name === "phone", "a phone shows one screen at a time");
  await openHome(page, rig);
  await page.goto(rig.base + "/workflows");
  const pane = page.locator("#panes .pane");
  for (let i = 0; i < 3; i++) await page.getByRole("button", { name: "Split right", exact: true }).first().click();
  await expect(pane).toHaveCount(4);
  await page.setViewportSize({ width: 900, height: 700 });
  await expect(pane).toHaveCount(1);
  await expect(page.getByRole("button", { name: /^Split right:/ })).toBeDisabled();
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect(pane).toHaveCount(4);
});

// The docked changes panel takes room too, and a resize across that limit draws again.
test("the changes panel counts against the columns", async ({ page, rig }, info) => {
  test.skip(info.project.name === "phone", "a phone shows one screen at a time");
  const id = "cols." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id);
  const pane = page.locator("#panes .pane");
  await page.getByRole("button", { name: "Split right", exact: true }).first().click();
  await pane.first().getByRole("tab", { name: id }).click();
  await page.getByRole("button", { name: "Changes and review" }).click();
  await expect(pane).toHaveCount(2);
  await page.setViewportSize({ width: 1150, height: 800 });
  await expect(pane).toHaveCount(1);
  // No way adds a column here: not the strip, not the palette.
  await expect(page.getByRole("button", { name: /^Split right:/ })).toBeDisabled();
  await page.keyboard.press("Control+k");
  await expect(page.getByRole("option", { name: "Split down" })).toBeVisible();
  await expect(page.getByRole("option", { name: "Split right" })).toHaveCount(0);
  await page.keyboard.press("Escape");
  // What is asked beside opens as a tab of the pane on screen.
  const other = "cols2." + info.project.name;
  rig.munsu("start", other, "--project", "app", "-m", "Say hello.");
  await page.getByRole("treeitem", { name: new RegExp("^" + other.replaceAll(".", "\\.") + ", ") }).click({ modifiers: ["Alt"] });
  await expect(pane).toHaveCount(1);
  await expect(pane.getByRole("tab", { name: other, selected: true })).toBeVisible();
  await expect(page.locator(".tab-body:not([hidden])")).toHaveAttribute("aria-label", other);
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect(pane).toHaveCount(2);
  rig.munsu("stop", other, "--discard");
  rig.munsu("stop", id, "--discard");
});

test("a part that fails leaves the rest of the workspace working", async ({ page, rig }, info) => {
  const id = "fault." + info.project.name;
  start(rig, id);
  await page.route("**/ui/changes.js", (route) => route.fulfill({ contentType: "text/javascript", body: 'export const Changes = () => { throw new Error("made to fail"); }; export const Diff = Changes, HandinCard = Changes, VerdictCard = Changes;' }));
  await openHome(page, rig);
  await page.goto(rig.base + chat(id));
  await page.getByRole("button", { name: "Changes and review" }).click();
  await expect(page.getByRole("alert")).toContainText("This part of the page failed");
  await expect(page.getByRole("alert")).toContainText("made to fail");
  await checkView(page, info, "part-failed");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Close changes" }).click();
  await page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" }).fill("still works");
  rig.munsu("stop", id, "--discard");
});

test("two windows of four live panes each answer at once", async ({ page, rig }, info) => {
  test.skip(info.project.name === "phone", "a phone shows one screen at a time");
  const ids = [1, 2, 3, 4].map((n) => "live" + n);
  for (const t of ids) start(rig, t);
  await openHome(page, rig);
  // The page saves its own layout once its first tab has loaded.
  await expect(tab(page).getByText("active tasks")).toBeVisible();
  const pane = (n) => ({ id: n, tabs: [{ id: n + 10, path: "/tasks/live" + n + "/seats/soldier-1/" + (n % 2 ? "terminal" : "chat"), title: "" }], active: 0 });
  await page.evaluate((l) => localStorage.setItem("munsu.layout", JSON.stringify(l)), { focus: 1, root: { dir: "row", ratio: 0.5, a: { dir: "col", ratio: 0.5, a: pane(1), b: pane(2) }, b: { dir: "col", ratio: 0.5, a: pane(3), b: pane(4) } } });
  const windows = [page, await page.context().newPage()], streams = [0, 0];
  for (const [i, w] of windows.entries()) {
    w.on("request", (r) => { if (r.method() === "GET" && r.url().endsWith("/ui/events")) streams[i]++; });
    // The address of a tab the layout has already, so none is added.
    await w.goto(rig.base + "/tasks/live1/seats/soldier-1/terminal");
    await expect(tab(w)).toHaveCount(4);
    await expect(w.locator("[data-term-status]")).toHaveText(["live", "live"]);
  }
  const took = [];
  for (const w of windows) for (const path of ["/ui/tree", "/tasks/live1", "/activity"]) {
    took.push(await w.evaluate(async (p) => { const at = performance.now(); await (await fetch(p, { headers: { "X-Requested-With": "munsu" } })).text(); return performance.now() - at; }, path));
  }
  expect(streams, "one event stream for each window").toEqual([1, 1]);
  expect(Math.max(...took), "a request waited for a connection: " + took.map(Math.round)).toBeLessThan(2000);
  // Closing one window leaves the other's views live.
  await windows[1].close();
  await expect(page.locator("[data-term-status]")).toHaveText(["live", "live"]);
  await checkView(page, info, "four-live-panes");
  for (const t of ids) rig.munsu("stop", t, "--discard");
});
