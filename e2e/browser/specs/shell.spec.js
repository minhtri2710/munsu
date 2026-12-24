// The workspace: one page whose tree and live views come over one event stream.
import { test, expect, signIn, checkView } from "../fixtures.js";

test("the workspace lists a live task's agents over one stream", async ({ page, rig }, info) => {
  const id = "shell." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  await signIn(page, rig);
  const streams = [];
  page.on("request", (r) => { if (r.url().includes("/ui/events") && r.method() === "GET") streams.push(r.url()); });
  await page.goto(rig.base + "/ui/shell");
  await page.getByRole("button", { name: id + " / soldier-1" }).click();
  await expect(page.getByText("The conversation of " + id + "/soldier-1")).toBeVisible();
  await checkView(page, info, "workspace");
  expect(streams.length).toBe(1);
  rig.munsu("stop", id, "--discard");
  await expect(page.getByRole("button", { name: id + " / soldier-1" })).toHaveCount(0);
});
