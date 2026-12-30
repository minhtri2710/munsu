// The fixtures every spec uses: the rig, a page of munsu serve that fails its test on a
// page error, a CSP violation or a console error, and view checks (no sideways scroll, 44px tap
// targets on a phone) that also save a screenshot of the view.
import { test as base, expect } from "@playwright/test";
import fs from "node:fs";
import path from "node:path";
import { outDir } from "./playwright.config.js";
import { Rig } from "./rig.js";

export { expect };

// Reports a CSP violation to the page's console, which the fixture fails on; Playwright injects
// it as an init script, so the page's own CSP does not block it.
function watchCSP() {
  document.addEventListener("securitypolicyviolation", (e) => {
    console.error(`CSP violation: ${e.violatedDirective} blocked ${e.blockedURI || "inline"}`);
  });
}

export const test = base.extend({
  rig: async ({}, use) => {
    await use(Rig.load());
  },
  // allowed names console errors a test expects, as a refused request's 409 is; a test may push
  // a pattern just before the step that causes one.
  allowed: async ({}, use) => {
    await use([]);
  },
  page: async ({ page, allowed }, use, info) => {
    const errors = [];
    await page.addInitScript(watchCSP);
    page.on("pageerror", (e) => errors.push(`page error: ${e.message}`));
    page.on("console", (m) => {
      if (m.type() !== "error") return;
      const text = `${m.text()} (${m.location().url || "?"})`;
      if (!allowed.some((re) => re.test(text))) errors.push(`console error: ${text}`);
    });
    await use(page);
    expect(errors, `${info.title}: page errors, CSP violations or console errors`).toEqual([]);
  },
});

// openHome opens the tasks at the address munsu serve prints: nothing else is asked.
export async function openHome(page, rig, base = rig.base) {
  await page.goto(base + "/tasks");
  await expect(page.getByRole("navigation", { name: "Workbench" })).toBeVisible();
  await expect(page).toHaveURL(base + "/tasks");
}

// mark tags the page's window; same() is true while the page has not reloaded since.
export async function mark(page) {
  const id = Math.random().toString(36).slice(2);
  await page.evaluate((v) => {
    window.__munsuMark = v;
  }, id);
  return {
    same: () => page.evaluate((v) => window.__munsuMark === v, id),
  };
}

// The elements a Human taps: links, buttons, form fields and summaries. A checkbox counts as its
// label, which is what a finger hits.
function tapTargets() {
  const out = [];
  for (const el of document.querySelectorAll("a[href], button, input, select, textarea, summary")) {
    if (el.type === "hidden") continue;
    let box = el;
    if (el.type === "checkbox" && el.closest("label")) box = el.closest("label");
    const r = box.getBoundingClientRect();
    const st = getComputedStyle(box);
    if (r.width === 0 || r.height === 0 || st.visibility === "hidden") continue;
    const name = (el.getAttribute("aria-label") || el.textContent || el.name || el.id || "").trim().replace(/\s+/g, " ").slice(0, 40);
    out.push({ what: `<${el.tagName.toLowerCase()}> "${name}"`, w: Math.round(r.width), h: Math.round(r.height) });
  }
  return out;
}

// checkView asserts the page does not scroll sideways and, on a phone, that every tap target is
// at least 44x44 CSS px, then saves a full-page screenshot as <out>/screens/<project>/<name>.png.
export async function checkView(page, info, name) {
  const width = await page.evaluate(() => ({ scroll: document.scrollingElement.scrollWidth, inner: window.innerWidth }));
  expect(width.scroll, `${name}: the page scrolls sideways (scrollWidth ${width.scroll} > innerWidth ${width.inner})`).toBeLessThanOrEqual(width.inner);
  if (info.project.name === "phone") {
    const small = (await page.evaluate(tapTargets)).filter((t) => t.w < 44 || t.h < 44);
    expect(small, `${name}: tap targets under 44x44px`).toEqual([]);
  }
  const dir = path.join(outDir, "screens", info.project.name);
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + ".png"), fullPage: true });
}

// room is what a select has left beside the option it shows, in CSS px: below zero its words are cut.
export const room = (select) => select.evaluate((e) => {
  const s = getComputedStyle(e), c = document.createElement("canvas").getContext("2d");
  c.font = s.font;
  return e.clientWidth - parseFloat(s.paddingLeft) - parseFloat(s.paddingRight) - c.measureText(e.selectedOptions[0].text).width;
});
