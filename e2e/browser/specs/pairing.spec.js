// LAN pairing on munsu serve --lan: the Devices page on this machine mints a one-time code, a
// second browser (the "phone") pairs with it and gets its own sign-in, the code does not work
// twice, and revoking the device from the Devices page ends that sign-in. The phone is on this
// machine, which needs no sign-in, so its cookie is tried as a proxy would send it.
import { test, expect, openHome, checkView } from "../fixtures.js";
import { openPage } from "../workspace.js";

test.use({ ignoreHTTPSErrors: true });

test("pair a device, then revoke it", async ({ page, rig, browser, allowed }, info) => {
  await openHome(page, rig, rig.lanBase);
  await openPage(page, info, "Devices");
  await expect(page.getByRole("heading", { name: "Paired devices" })).toBeVisible();
  await checkView(page, info, "devices-lan");
  await page.getByRole("button", { name: "Pair a device" }).click();
  await expect(page.locator(".qr svg")).toBeVisible();
  const link = (await page.locator(".pair-url code").textContent()).trim();
  expect(link).toMatch(new RegExp(`^${rig.lanBase.replace(/[.]/g, "\\.")}/pair\\?code=`));
  await checkView(page, info, "devices-pair-code");

  // The device opens the link in its own browser, names itself and pairs.
  const name = "phone-" + info.project.name;
  const device = await browser.newContext({ ...info.project.use, ignoreHTTPSErrors: true });
  const phone = await device.newPage();
  const phoneErrors = [];
  phone.on("pageerror", (e) => phoneErrors.push(e.message));
  phone.on("console", (m) => m.type() === "error" && phoneErrors.push(m.text()));
  try {
    await phone.goto(link);
    await expect(phone.getByRole("heading", { name: "Pair this device" })).toBeVisible();
    await checkView(phone, info, "pair-confirm");
    await phone.getByLabel("Device name").fill(name);
    await phone.getByRole("button", { name: "Pair" }).click();
    // A chat is an agent with all the rights of this machine's user, so a device gets none by itself.
    await expect(phone).toHaveURL(rig.lanBase + "/");
    await expect(phone.getByText("chats are shown only on the machine that runs munsu")).toBeVisible();
    await checkView(phone, info, "chat-paired");
    await phone.getByRole("button", { name: "Open the tasks" }).click();
    await expect(phone.getByRole("navigation", { name: "Workbench" })).toBeVisible();
    await expect(phone.getByRole("group", { name: "Show" })).toBeVisible();
    await openPage(phone, info, "Settings");
    await expect(phone.getByRole("button", { name: "Sign out" })).toBeVisible();
    await expect(phone.getByText("Change this on the machine that runs munsu.")).toBeVisible();
    const proxied = { headers: { "HX-Request": "true", "X-Forwarded-For": "192.0.2.1" }, maxRedirects: 0 };
    expect((await device.request.get(rig.lanBase + "/", proxied)).status()).toBe(200);
    expect(phoneErrors, "the paired device's page errors").toEqual([]);
    expect(await phone.evaluate(async () => (await navigator.serviceWorker.getRegistrations()).length)).toBe(0);

    // The code works once: a second pairing with it is refused.
    const again = await device.request.post(rig.lanBase + "/pair", {
      form: { code: new URL(link).searchParams.get("code"), name: "again" },
      headers: { Origin: rig.lanBase },
      maxRedirects: 0,
    });
    expect(again.status()).toBe(401);

    // The Devices page lists the device; Revoke ends its sign-in.
    await openPage(page, info, "Devices");
    const row = page.locator("[data-device]").filter({ hasText: name });
    await expect(row).toBeVisible();
    await checkView(page, info, "devices-paired");
    await row.getByRole("button", { name: "Revoke" }).click();
    await expect(page.locator("[data-device]").filter({ hasText: name })).toHaveCount(0);
    expect((await device.request.get(rig.lanBase + "/", proxied)).status()).toBe(403);
  } finally {
    await device.close();
  }
});
