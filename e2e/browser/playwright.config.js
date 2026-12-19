// Playwright config for munsu's browser workbench suite. Every spec runs in both projects, a
// phone (390x844, touch, mobile) and a desktop (1440x900), headless, against the one rig the
// global setup builds. One worker: the specs share that rig's tmux server and watcher.
import { defineConfig } from "@playwright/test";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
export const outDir = path.resolve(process.env.MUNSU_E2E_OUT || path.join(here, "out"));
// MUNSU_E2E_BROWSER=bundled runs Playwright's own Chromium (npx playwright install chromium);
// the default is the system Google Chrome.
const channel = process.env.MUNSU_E2E_BROWSER === "bundled" ? undefined : "chrome";

export default defineConfig({
  testDir: "./specs",
  globalSetup: "./global-setup.js",
  workers: 1,
  fullyParallel: false,
  forbidOnly: true,
  retries: 0,
  timeout: 240_000,
  expect: { timeout: 30_000 },
  outputDir: path.join(outDir, "test-results"),
  reporter: [["list"], ["html", { outputFolder: path.join(outDir, "report"), open: "never" }]],
  use: {
    channel,
    headless: true,
    actionTimeout: 15_000,
    navigationTimeout: 30_000,
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
  },
  projects: [
    { name: "phone", use: { viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true, deviceScaleFactor: 2 } },
    { name: "desktop", use: { viewport: { width: 1440, height: 900 } } },
  ],
});
