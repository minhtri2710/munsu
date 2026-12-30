// The views outside a task's loop: the first visit of two browsers, the devices page, the
// inbox of every task and a missing page, each checked for sideways scroll and tap targets.
import { test, expect, openHome, checkView } from "../fixtures.js";
import { openPage, tab } from "../workspace.js";

test.describe("first visit", () => {
  test("two browsers of this machine open the address and both see the tasks", async ({ page, rig, browser }, info) => {
    const id = "first." + info.project.name;
    rig.munsu("start", id, "--project", "app", "-m", "Wait.");
    const other = await browser.newContext(info.project.use);
    try {
      for (const visitor of [page, await other.newPage()]) {
        await openHome(visitor, rig);
        await expect(visitor.getByRole("navigation", { name: "Workbench" })).toContainText(id);
        expect(await visitor.context().cookies()).toEqual([]);
      }
    } finally {
      await other.close();
      rig.munsu("stop", id, "--discard");
    }
  });

  test("installs only the versioned static files", async ({ page, rig }, info) => {
    await openHome(page, rig);
    await expect(page.getByRole("navigation", { name: "Workbench" }).getByRole("group", { name: "Show" })).toBeVisible();

    // Install uses only the embedded versioned URLs, never requests from this session.
    await page.waitForFunction(() => !!navigator.serviceWorker.controller);
    const manifest = await page.evaluate(async () => (await fetch(document.querySelector('link[rel="manifest"]').href)).json());
    expect(manifest).toMatchObject({ start_url: "/", display: "standalone" });
    expect(manifest.icons.map(i => i.sizes)).toEqual(["192x192", "512x512"]);
    for (const icon of manifest.icons) {
      const width = await page.evaluate(async src => {
        const image = new Image();
        image.src = src;
        await image.decode();
        return image.naturalWidth;
      }, icon.src);
      expect(icon.sizes).toBe(width + "x" + width);
    }
    const api = await page.evaluate(async token => {
      const res = await fetch("/v1/tasks", { headers: { Authorization: "Bearer " + token } });
      await res.json();
      return res.status;
    }, rig.token);
    expect(api).toBe(200);
    const inspect = () => page.evaluate(async () => {
      const entries = [];
      for (const name of await caches.keys()) {
        const cache = await caches.open(name);
        for (const req of await cache.keys()) {
          const res = await cache.match(req);
          if (req.headers.has("Authorization") || !res.headers.get("Cache-Control")?.includes("immutable")) throw Error("private cache entry");
          entries.push(req.url);
        }
      }
      return entries.sort();
    });
    const assets = await inspect();
    expect(assets).toContain(rig.base + manifest.icons[0].src);
    for (const url of assets) {
      expect(url.startsWith(rig.base + "/static/")).toBe(true);
      expect(url.slice(rig.base.length)).toMatch(/^[/]static[/][a-f0-9]{16}[/][a-z0-9_./-]+$/i);
    }
    await openPage(page, info, "Settings");
    await checkView(page, info, "settings");
    expect(await tab(page).locator("h2, .setting > div, .kv div").evaluateAll((all) => [...new Set(all.map((e) => e.getBoundingClientRect().left))]), "one left edge").toHaveLength(1);
    await expect(page.getByRole("button", { name: "Sign out" })).toHaveCount(0);
    expect(await inspect()).toEqual(assets);
  });
});

test.describe("search", () => {
  test("finds a brief, live and stopped, and opens its task", async ({ page, rig }, info) => {
    const id = "search." + info.project.name;
    const word = "quokka-" + info.project.name;
    rig.munsu("start", id, "--project", "app", "--layout", "webloop", "-m", `Wait. ${word} <b>bold</b>`, "--wait=false");
    try {
      await openHome(page, rig);
      await openPage(page, info, "Search");
      await expect(page).toHaveURL(rig.base + "/search");
      await expect(page.getByText("Conversations with agents are not searched here")).toBeVisible();
      await checkView(page, info, "search-form");

      await tab(page).getByLabel("Text").fill(word);
      await tab(page).getByRole("button", { name: "Search" }).click();
      const hit = page.locator('[data-hit="brief"]');
      await expect(hit).toContainText("live");
      await expect(hit).toContainText(word + " <b>bold</b>");
      await checkView(page, info, "search-hit");
      await hit.getByRole("link", { name: id }).click();
      // The hit names its run; the address drops it once the tree knows that run is the live one.
      await expect(page).toHaveURL(new RegExp(`/tasks/${id}(\\?uuid=[0-9a-f-]+)?$`));
      await expect(page.getByRole("heading", { level: 1 })).toContainText(id);
    } finally {
      rig.munsu("stop", id);
    }

    await page.goto(rig.base + "/search?q=" + word);
    const hit = page.locator('[data-hit="brief"]');
    await expect(hit).toContainText("stopped");
    await hit.getByRole("link", { name: id }).click();
    await expect(page).toHaveURL(new RegExp(`/tasks/${id}\\?uuid=`));
    await expect(page.getByRole("heading", { level: 1 })).toContainText(id);
    // The task page holds the brief, folded.
    const brief = tab(page).locator("details.brief");
    await expect(brief.locator("pre")).toBeHidden();
    await brief.locator("summary").click();
    await expect(brief.locator("pre")).toHaveText("Wait. " + word + " <b>bold</b>");
    await checkView(page, info, "task-brief");
  });
});

test.describe("other views", () => {
  test("devices, inbox and a missing page", async ({ page, rig, allowed }, info) => {
    await openHome(page, rig);
    // The pages that are neither a chat nor a task are one menu, which the keyboard walks and leaves.
    if (info.project.name === "desktop") {
      const other = page.getByRole("button", { name: "Other", exact: true }), items = page.getByRole("menu", { name: "Other" }).getByRole("menuitem");
      await other.focus();
      await page.keyboard.press("Enter");
      await expect(items.first()).toBeFocused();
      // The menu leaves its button free, so a second click picks nothing.
      const [menu, button] = await Promise.all([page.getByRole("menu", { name: "Other" }).boundingBox(), other.boundingBox()]);
      expect(menu.y + menu.height).toBeLessThanOrEqual(button.y);
      for (const name of ["Inbox", "Workflows", "Schedules", "Activity", "Cost", "Overview", "Devices", "Settings"]) await expect(items.filter({ hasText: name })).toHaveCount(1);
      await page.keyboard.press("End");
      await expect(items.last()).toBeFocused();
      await page.keyboard.press("Escape");
      await expect(other).toBeFocused();
    }
    await openPage(page, info, "Devices");
    await expect(page).toHaveURL(rig.base + "/devices");
    await expect(page.getByText("LAN pairing is off")).toBeVisible();
    await checkView(page, info, "devices");

    await openPage(page, info, "Inbox");
    await expect(page).toHaveURL(rig.base + "/inbox");
    await expect(page.getByRole("heading", { name: "Messages to the lead" })).toBeVisible();
    await checkView(page, info, "inbox-every-task");

    // Reviews and agents keep their filter in the URL, and a filter that hides everything says
    // so with its count.
    await openPage(page, info, "Agents");
    await expect(page).toHaveURL(rig.base + "/agents");
    await tab(page).getByLabel("Harness").selectOption({ label: "every harness" });
    await tab(page).getByLabel("Status").selectOption("delivered");
    await tab(page).getByRole("button", { name: "Apply" }).click();
    await expect(page).toHaveURL(/\/agents\?(.*&)?lane=delivered(&|$)/);
    await expect(page.locator("[id$=__agents]")).toHaveAttribute("hx-get", "/agents?lane=delivered");
    await expect(tab(page).locator(".shown-of")).toContainText(/Seats of live runs: 0($| of \d+, filtered)/);
    await checkView(page, info, "agents-filtered");
    await openPage(page, info, "Reviews");
    await expect(page).toHaveURL(rig.base + "/reviews");
    await checkView(page, info, "reviews-page");

    // Keyboard shortcuts, on a desktop: ? lists them, g t and g i go to tasks and the inbox, /
    // focuses the task filter, Ctrl K opens the go-to palette and Esc closes it.
    if (info.project.name === "desktop") {
      await page.keyboard.press("?");
      await expect(page.getByRole("dialog", { name: "Keyboard shortcuts" })).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(page.getByRole("dialog", { name: "Keyboard shortcuts" })).toBeHidden();
      await page.keyboard.press("g");
      await page.keyboard.press("t");
      await expect(page).toHaveURL(rig.base + "/tasks");
      // / focuses the filter while a task is live, else opens the palette; either way the keys
      // typed next go into a field, not to the shortcuts.
      await page.keyboard.press("/");
      await expect(page.locator(":focus")).toHaveAttribute("type", "search");
      await page.keyboard.type("gi");
      await expect(page).toHaveURL(rig.base + "/tasks");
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
      await page.keyboard.press("g");
      await page.keyboard.press("r");
      await expect(page).toHaveURL(rig.base + "/reviews");
      await page.keyboard.press("g");
      await page.keyboard.press("a");
      await expect(page).toHaveURL(rig.base + "/agents");
      await page.keyboard.press("g");
      await page.keyboard.press("w");
      await expect(page).toHaveURL(rig.base + "/workflows");
      await page.keyboard.press("g");
      await page.keyboard.press("e");
      await expect(page).toHaveURL(rig.base + "/activity");
      await page.keyboard.press("g");
      await page.keyboard.press("c");
      await expect(page).toHaveURL(rig.base + "/cost");
    }

    // A filter that matches nothing, and a search as long as the field takes, still fit the view.
    await openPage(page, info, "Activity");
    await expect(page).toHaveURL(rig.base + "/activity");
    await tab(page).getByLabel("Search").fill("x".repeat(200));
    await tab(page).getByRole("button", { name: "Apply" }).click();
    await expect(tab(page).locator("[data-none]")).toHaveText("No event matches.");
    await checkView(page, info, "activity-none");
    await openPage(page, info, "Cost");
    await expect(page).toHaveURL(rig.base + "/cost");
    const filters = tab(page).getByRole("form", { name: "Filters" });
    await filters.getByLabel("Task", { exact: true }).fill("no.such.task");
    await filters.getByLabel("Window").selectOption("24h");
    await filters.getByRole("button", { name: "Apply" }).click();
    await expect(page.locator("[id$=__groups-h] + [data-none]")).toBeVisible();
    await checkView(page, info, "cost-none");

    // The missing page answers 404, the one console error this test expects.
    allowed.push(/status of 404 .*\/nowhere\)$/);
    const res = await page.goto(rig.base + "/nowhere");
    expect(res.status()).toBe(404);
    await expect(page.getByText("Nothing here")).toBeVisible();
    await checkView(page, info, "not-found");
    await page.getByRole("link", { name: "Back to tasks" }).click();
    await expect(page).toHaveURL(rig.base + "/tasks");
  });
});
