// The workspace: one page whose tree and live views come over one event stream.
import { test, expect, signIn, checkView } from "../fixtures.js";
import { agent } from "../workspace.js";

test("a form field with several values is posted once for each", async ({ page, rig }) => {
  await signIn(page, rig);
  await page.route("**/posted", (route) => route.fulfill({ json: { body: route.request().postData() } }));
  const lib = await page.locator('link[rel="modulepreload"][href$="/ui/lib.js"]').getAttribute("href");
  const res = await page.evaluate(async (src) => (await import(src)).api("/posted", { form: { id: ["a,b", "c"], steer: true, dry: false, to: "x" } }), lib);
  expect(res.data.body).toBe("id=a%2Cb&id=c&steer=1&to=x");
});

test("the workspace lists a live task's agents over one stream", async ({ page, rig }, info) => {
  const id = "shell." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await signIn(page, rig);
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
