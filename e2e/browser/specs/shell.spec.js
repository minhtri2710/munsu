// The workspace: one page whose tree and live views come over one event stream.
import { test, expect, openHome, checkView } from "../fixtures.js";
import { agent } from "../workspace.js";

test("a form field with several values is posted once for each", async ({ page, rig }) => {
  await openHome(page, rig);
  await page.route("**/posted", (route) => route.fulfill({ json: { body: route.request().postData() } }));
  const lib = await page.locator('link[rel="modulepreload"][href$="/ui/lib.js"]').getAttribute("href");
  const res = await page.evaluate(async (src) => (await import(src)).api("/posted", { form: { id: ["a,b", "c"], steer: true, dry: false, to: "x" } }), lib);
  expect(res.data.body).toBe("id=a%2Cb&id=c&steer=1&to=x");
});

// A workflow's task has its formula and step for a name. A long one is cut in the formula, never
// in the step, and its title keeps the id. A long reason it waits for stays inside a phone's screen.
test("a named run shows its name, its step readable", async ({ page, rig }, info) => {
  const id = "named." + info.project.name, name = "a-formula-with-a-very-long-name-that-cannot-fit-a-row · review #2 (abc123)";
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const src = await page.locator('link[rel="modulepreload"][href$="/ui/shell-state.js"]').getAttribute("href");
  await expect(page.getByRole("heading", { level: 1 })).toContainText(id);
  // The message box shows once the tree names the run.
  await expect(page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" })).toBeVisible();
  const reason = "munsu: " + id + "/soldier-1 handed in 6e79f9bab975250c1d3a8f4e2b7c9d0a1e5f6b8c, which waits for your approval";
  await page.evaluate(async ([src, id, name, reason]) => {
    const { ws, change } = await import(src);
    // Each new tree of the stream gets the name too.
    let tree = ws.tree;
    Object.defineProperty(ws, "tree", { get: () => tree, set: (t) => {
      const run = t.runs.find((r) => r.id === id);
      if (run) Object.assign(run, { name, needs: [reason] });
      tree = t;
    } });
    change(() => { ws.tree = tree; });
  }, [src, id, name, reason]);
  const phone = info.project.name === "phone";
  const where = phone ? page.locator(".title-btn") : page.getByRole("treeitem", { name: new RegExp("^a-formula") }).locator(".name");
  await expect(where).toContainText("review #2 (abc123)");
  // In the row or the title, and in the tab.
  for (const at of phone ? [where] : [where, page.getByRole("tab", { name: /review #2/ })]) {
    const step = at.locator(".nm > .step");
    await expect(step).toBeInViewport({ ratio: 1 });
    expect(await step.evaluate((el) => el.scrollWidth <= el.clientWidth), "the step is cut").toBe(true);
    // The formula is cut, not gone: beside the step in a row or a tab, above it in a phone's title.
    const [formula, after] = await Promise.all([at.locator(".nm > span").first().boundingBox(), step.boundingBox()]);
    expect(formula.width, "the formula is gone").toBeGreaterThan(30);
    expect(Math.abs(formula.y - after.y) < 2, "the step's line").toBe(!phone);
    // The separator is read on both, and drawn only where the step shares the line.
    await expect(step).toContainText("· review #2");
    expect((await step.locator(".dot-sep").boundingBox()).width > 2, "a drawn separator").toBe(!phone);
  }
  if (!phone) await expect(where).toHaveAttribute("title", name + " (" + id + ")");
  // The filter's four words stay inside their bar at each width of the tree, with counts of two digits.
  if (!phone) {
    for (const width of [1440, 1100, 1000, 760]) {
      await page.setViewportSize({ width, height: 900 });
      expect(await page.locator("#side > .seg").evaluate((bar) => {
        const counts = [...bar.querySelectorAll(".n")], were = counts.map((n) => n.textContent);
        counts.forEach((n, i) => { n.firstChild.data = ["12", "10", "12", "15+"][i]; });
        const ends = [...bar.children].map((e) => e.getBoundingClientRect()), box = bar.getBoundingClientRect();
        const room = Math.min(ends[0].left - box.left, box.right - ends.at(-1).right);
        counts.forEach((n, i) => { n.firstChild.data = were[i]; });
        return room;
      }), "the filter's inner margin at " + width).toBeGreaterThanOrEqual(3);
    }
    await page.setViewportSize({ width: 1440, height: 900 });
  }
  if (phone) {
    await page.getByRole("button", { name: "Back", exact: true }).click();
    const card = page.locator(".t-card").filter({ hasText: reason });
    await expect(card).toBeVisible();
    for (const width of [320, 390, 430]) {
      await page.setViewportSize({ width, height: 844 });
      // The strip of what waits scrolls sideways by design.
      expect(await page.evaluate(() => [...document.querySelectorAll("body *")]
        .filter((e) => !e.closest(".strip") && e.getBoundingClientRect().right > innerWidth + 0.5)
        .map((e) => e.tagName + "." + e.getAttribute("class"))), "past the screen at " + width).toEqual([]);
      const [end, cut] = await card.locator(".t-main").evaluate((row) => {
        const chip = row.querySelector(".chip");
        return [row.getBoundingClientRect().right - parseFloat(getComputedStyle(row).paddingRight) - chip.getBoundingClientRect().right, chip.scrollWidth > chip.clientWidth && getComputedStyle(chip).textOverflow];
      });
      expect(end, "the chip's end inside the row at " + width).toBeGreaterThanOrEqual(-0.5);
      expect(cut, "a cut reason ends in an ellipsis at " + width).toBe("ellipsis");
    }
  }
  rig.munsu("stop", id, "--discard");
});

test("the workspace lists a live task's agents over one stream", async ({ page, rig }, info) => {
  const id = "shell." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  const streams = [];
  page.on("request", (r) => { if (r.url().includes("/ui/events") && r.method() === "GET") streams.push(r.url()); });
  await page.goto(rig.base + "/tasks");
  await agent(page, info, id, "soldier-1").click();
  await expect(page.getByLabel("Conversation of " + id + "/soldier-1")).toBeVisible();
  await checkView(page, info, "workspace");
  expect(streams.length).toBe(1);
  rig.munsu("stop", id, "--discard");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await expect(agent(page, info, id, "soldier-1")).toHaveCount(0);
});

// Serve can drop a window's stream before the browser sees it end: its next list of views gets a 404.
test("a view opened on a stream serve has dropped comes live on a new one", async ({ page, rig, allowed }, info) => {
  const id = "dropped." + info.project.name, chat = rig.base + "/tasks/" + id + "/seats/soldier-1/chat";
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await page.addInitScript(() => {
    window.conns = [];
    window.EventSource = class extends EventSource {
      constructor(url) {
        super(url);
        this.addEventListener("conn", () => window.conns.push(performance.now()));
      }
    };
  });
  let refuse = 0, held = null, made = 0, seen = 0;
  allowed.push(/status of 404 \(Not Found\) \(http:\S+\/ui\/events\/[A-Z0-9]+\)$/);
  page.on("response", (r) => { if (r.status() === 404) seen++; });
  await page.route("**/ui/events/*", async (route) => {
    if (!refuse || !route.request().postDataJSON().channels.length) return route.continue();
    refuse--;
    made++;
    await held;
    return route.fulfill({ status: 404, json: {} });
  });
  const live = page.locator(".log .redacted"), conns = () => page.evaluate(() => window.conns);
  await openHome(page, rig);
  refuse = 1;
  await page.goto(chat);
  await expect(live).toBeVisible();
  expect((await conns()).length, "streams after one 404").toBe(2);

  // Refused again, it waits twice as long.
  refuse = 2;
  await page.goto(chat);
  await expect(live).toBeVisible();
  const at = await conns();
  expect(at.length, "streams after two 404s").toBe(3);
  expect(at[2] - at[1]).toBeGreaterThanOrEqual(1000);

  // The list taken since ended that back-off: a later 404 waits the first step again, not 2 s.
  refuse = 1;
  await page.evaluate(() => { for (const e of ["offline", "online"]) window.dispatchEvent(new Event(e)); });
  await expect.poll(async () => (await conns()).length).toBe(5);
  await expect(live).toBeVisible();
  const next = await conns();
  expect(next[4] - next[3]).toBeLessThan(2000);

  // The answer for an old stream leaves the newer one alone.
  let release;
  held = new Promise((r) => (release = r));
  refuse = 1;
  await page.goto(chat);
  await expect.poll(() => made).toBe(5);
  await page.evaluate(() => { for (const e of ["offline", "online"]) window.dispatchEvent(new Event(e)); });
  await expect.poll(async () => (await conns()).length).toBe(2);
  release();
  await expect(live).toBeVisible();
  expect((await conns()).length, "streams after a late 404").toBe(2);
  expect(seen, "404s that the test did not make").toBe(made);
  rig.munsu("stop", id, "--discard");
});
