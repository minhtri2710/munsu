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
// in the step, and its title keeps the id.
test("a named run shows its name, its step readable", async ({ page, rig }, info) => {
  const id = "named." + info.project.name, name = "a-formula-with-a-very-long-name-that-cannot-fit-a-row · review #2 (abc123)";
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const src = await page.locator('link[rel="modulepreload"][href$="/ui/shell-state.js"]').getAttribute("href");
  await expect(page.getByRole("heading", { level: 1 })).toContainText(id);
  // The message box shows once the tree names the run.
  await expect(page.getByRole("textbox", { name: "Message to " + id + "/soldier-1" })).toBeVisible();
  await page.evaluate(async ([src, id, name]) => {
    const { ws, change } = await import(src);
    change(() => { ws.tree.runs.find((r) => r.id === id).name = name; });
  }, [src, id, name]);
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
  rig.munsu("stop", id, "--discard");
});

test("the workspace lists a live task's agents over one stream", async ({ page, rig }, info) => {
  const id = "shell." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await openHome(page, rig);
  const streams = [];
  page.on("request", (r) => { if (r.url().includes("/ui/events") && r.method() === "GET") streams.push(r.url()); });
  await page.goto(rig.base + "/");
  await agent(page, info, id, "soldier-1").click();
  await expect(page.getByLabel("Conversation of " + id + "/soldier-1")).toBeVisible();
  await checkView(page, info, "workspace");
  expect(streams.length).toBe(1);
  rig.munsu("stop", id, "--discard");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await expect(agent(page, info, id, "soldier-1")).toHaveCount(0);
});
