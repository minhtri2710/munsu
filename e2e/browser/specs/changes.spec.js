// The Changes panel and a file's diff at each viewport: a workflow's build step hands in a commit
// and leaves a file uncommitted; the panel lists the change, opens a file's diff with its line
// numbers, approves the awaiting step through its confirmation and opens a review round.
import fs from "node:fs";
import path from "node:path";
import { test, expect, openHome, checkView, room } from "../fixtures.js";
import { tab } from "../workspace.js";

const formulaYAML = `name: wfchanges
steps:
  - id: build
    layout: webloop
    brief: "soldier: printf 'one\\\\n<i>two</i>\\\\n' > notes.txt && printf 'a\\\\0b' > blob.bin && echo more >> README && git add -A && git commit -qm wf && munsu done -m wf && echo draft > draft.txt"
  - {id: go, kind: approval, of: build}
`;

test("the changes panel shows a hand-in and decides it", async ({ page, rig }, info) => {
  const phone = info.project.name === "phone";
  fs.mkdirSync(path.join(rig.munsuHome, "formulas"), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(rig.munsuHome, "formulas", "wfchanges.yaml"), formulaYAML, { mode: 0o600 });
  const run = /[0-9a-f]{8}-[0-9a-f-]{27}|[0-9a-f]{32}/.exec(rig.munsu("formula", "run", "wfchanges", "--project", "app"))[0];
  const status = () => rig.json("formula", "status", run);
  await rig.waitFor("the build hand-in", 90_000, () => status().steps[1].sha);
  const [{ task: id }, { sha }] = status().steps;

  await openHome(page, rig);
  // A hand-in's URL, as the task page links it, opens the task with the panel at it: at the
  // side, or in a sheet.
  const handin = rig.base + "/tasks/" + id + "/handin/" + sha;
  const panel = page.locator(phone ? "#sheet" : "#panel");
  await page.goto(rig.base + "/tasks/" + id);
  await page.getByRole("link", { name: /^Latest hand-in/ }).click();
  await expect(panel.getByRole("button", { name: /notes\.txt/ })).toBeVisible();
  await page.goto(handin);
  await expect(panel.getByRole("button", { name: /notes\.txt/ })).toContainText("+2");
  await expect(panel.getByRole("button", { name: /blob\.bin/ })).toContainText("binary");
  // What is not handed in is counted in words that fit one file and several.
  const second = path.join(rig.munsuHome, "trees", id, "soldier-1", "second.txt");
  fs.writeFileSync(second, "second\n");
  await expect(panel).toContainText("2 uncommitted files. They are not part of this hand-in.");
  fs.rmSync(second);
  await expect(panel).toContainText("1 uncommitted file. It is not part of this hand-in.");
  await expect(panel).not.toContainText("draft.txt");
  // A file at the top has no directory line.
  await expect(panel.getByRole("button", { name: /README/ }).locator("small")).toHaveText("");
  await expect(panel.locator(".p-head .chip")).toBeInViewport({ ratio: 1 });
  await checkView(page, info, "changes-panel");
  await page.emulateMedia({ colorScheme: "light" });
  await checkView(page, info, "changes-panel-light");
  await page.emulateMedia({ colorScheme: "dark" });

  await panel.getByRole("button", { name: "Review", exact: true }).click();
  await panel.locator("summary").filter({ hasText: "readme" }).click();
  await expect(panel.locator("pre")).toContainText("readme ok");
  await expect(panel.getByRole("region", { name: "Required checks" }).locator(".chip")).toHaveText("passed");
  // What the decision waits on is said once, by its card, with what to read before it.
  await expect(panel.getByText("awaits your decision on")).toHaveCount(1);
  await expect(panel.getByRole("region", { name: "Approval" })).toContainText("read its diff and checks");
  await checkView(page, info, "changes-review");
  // Beside a long name a state is whole: the name gives way.
  expect(await panel.locator(".p-head").first().evaluate((head) => {
    const name = head.querySelector("b").firstChild, kept = name.data, chip = head.querySelector(".chip");
    name.data = "the quarterly report · read it once more";
    const cut = chip.scrollWidth > chip.clientWidth;
    name.data = kept;
    return cut;
  })).toBe(false);
  // A required command changed since the record: the chip says what the gate says, not the record.
  const config = path.join(rig.munsuHome, "config.yaml");
  const kept0 = fs.readFileSync(config, "utf8");
  fs.writeFileSync(config, kept0.replace("readme ok", "readme still ok"));
  const gate = panel.getByRole("region", { name: "Required checks" });
  await expect(gate.locator(".chip")).toHaveText("out of date");
  await expect(gate.locator(".chip")).not.toHaveClass(/\bok\b/);
  await expect(gate).toContainText(/Last recorded: passed, .*; not counted by the review gate/);
  fs.writeFileSync(config, kept0);
  await expect(gate.locator(".chip")).toHaveText("passed");
  await expect(gate.locator(".chip")).toHaveClass(/\bok\b/);

  // The focus comes back to a decision not made, and goes to the answer of one that was.
  const reject = panel.getByRole("button", { name: "Reject " + sha.slice(0, 7) });
  await reject.press("Enter");
  await expect(page.getByRole("button", { name: "Confirm: Reject " + sha.slice(0, 7) })).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(reject).toBeFocused();
  await panel.getByRole("button", { name: "Approve " + sha.slice(0, 7) }).click();
  await page.getByRole("button", { name: "Confirm: Approve " + sha.slice(0, 7) }).click();
  await expect(panel).toContainText("Approved go");
  await expect(panel.locator(".result")).toBeFocused();
  await expect(panel.getByRole("button", { name: /^Approve/ })).toHaveCount(0);
  expect(status().steps[1].outcome).toBe("approved");

  await panel.getByRole("button", { name: /^Open a review round/ }).click();
  await expect(panel).toContainText("Round 1 opened on " + sha.slice(0, 7));

  await panel.getByRole("button", { name: /^Changes/ }).click();
  // Why no decision is offered shows where Approve would be, not only under Review.
  const record = path.join(rig.munsuHome, "formula-runs", run, "run.yaml");
  // The watcher holds the build for its uncommitted file, then tells the lead: its last write of the run.
  await rig.waitFor("the held build told", 30_000, () => fs.readFileSync(record, "utf8").includes("step build held"));
  const kept = fs.readFileSync(record);
  fs.writeFileSync(record, "not: [a run");
  await expect(panel).toContainText("so no decision is offered here");
  fs.writeFileSync(record, kept);
  await expect(panel).not.toContainText("so no decision is offered here");
  await panel.getByRole("button", { name: /notes\.txt/ }).click();
  if (!phone) {
    // The open file is marked, and with focus still on the list j and k step the diff.
    const row = panel.getByRole("button", { name: /notes\.txt/ });
    await expect(row).toHaveAttribute("aria-current", "true");
    await row.focus();
    await page.keyboard.press("j");
    await expect(page.locator(".view-head code.path")).not.toHaveText("notes.txt");
    await expect(row).not.toHaveAttribute("aria-current", "true");
    await page.keyboard.press("k");
    await expect(row).toHaveAttribute("aria-current", "true");
  }

  const diff = page.getByLabel("Diff of notes.txt");
  await expect(diff.locator(".ln.a")).toHaveText(["1+one", "2+<i>two</i>"]);
  await checkView(page, info, "changes-diff");
  await page.getByRole("button", { name: "Next file (j)" }).click();
  await expect(page.locator(".view-head code.path")).not.toHaveText("notes.txt");
  await page.keyboard.press("k");
  await expect(page.locator(".view-head code.path")).toHaveText("notes.txt");

  // The file's own URL opens its diff; a stopped run's opens by its uuid.
  // A phone's Back from a diff returns to where the file was opened, not to the task list.
  if (info.project.name === "phone") {
    await page.goto(rig.base + "/tasks/" + id);
    const opener = page.getByRole("button", { name: "Changes and review" });
    await opener.click();
    await page.getByRole("button", { name: "Close changes" }).press("Enter");
    await expect(opener).toBeFocused();
    await opener.click();
    await page.getByRole("dialog", { name: "Changes and review" }).getByRole("button", { name: /notes\.txt/ }).first().click();
    await page.getByRole("button", { name: "Back", exact: true }).click();
    await expect(page.getByRole("link", { name: /^Latest hand-in/ })).toBeVisible();
  }
  await page.goto(handin + "?file=notes.txt");
  await expect(diff.locator(".ln.a")).toHaveText(["1+one", "2+<i>two</i>"]);
  if (!phone) {
    // A diff in another pane leaves the focused one as it was over a reload.
    const panes = page.locator("[data-pane]");
    await expect(panes.last()).toHaveClass(/focused/);
    await panes.first().getByRole("tab", { selected: true }).click();
    await expect(panes.first()).toHaveClass(/focused/);
    await page.reload();
    await expect(diff.locator(".ln.a")).toHaveText(["1+one", "2+<i>two</i>"]);
    await expect(panes.first()).toHaveClass(/focused/);
  }
  const { uuid } = await (await page.request.get(rig.base + "/tasks/" + id + "/changes")).json();
  rig.munsu("stop", id, "--discard");
  // A stream's first tree can be a second old, and one with the run still live takes the uuid off the tab.
  const { runs } = await (await page.request.get(rig.base + "/ui/tree")).json();
  expect(runs.filter((r) => r.uuid === uuid && r.live)).toEqual([]);
  await page.goto(handin + "?uuid=" + uuid);
  await expect(panel.getByRole("button", { name: /notes\.txt/ })).toContainText("+2");
  await expect(panel).toContainText("stopped");
  await expect(panel).not.toContainText("uncommitted");
  await expect(panel.locator(".p-head .chip")).toHaveText("Stopped");
  await checkView(page, info, "changes-stopped");
  // The tab without the run stays open beside it, with the same lines.
  const pinned = handin + "?uuid=" + uuid + "&file=notes.txt";
  await page.goto(pinned);
  const opened = phone ? tab(page) : page.locator("#" + (await page.locator(".pane.focused [role=tab][aria-selected=true]").getAttribute("aria-controls")));
  await expect(opened.getByLabel("Diff of notes.txt").locator(".ln.a")).toHaveText(["1+one", "2+<i>two</i>"]);
  await expect(page).toHaveURL(pinned);
});

// The panel shows the sha a person last asked for: a hand-in's link opened again brings its sha
// back after another was chosen, and a newer hand-in moves nothing.
test("the changes panel moves only when a person asks", async ({ page, rig }, info) => {
  const id = "asked." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m",
    "soldier: echo one > one.txt && git add one.txt && git commit -qm one && munsu done -m one\n" +
    "reviewer: munsu done FAIL -m 'one is not enough'\n" +
    "soldier-bell: grep -qE 'again|once more' \"$FAKE_DIR/inbox\" && n=$(git rev-list --count HEAD) && echo $n > more$n.txt && git add -A && git commit -qm more$n && munsu done -m more");
  await openHome(page, rig);
  const latest = async () => (await (await page.request.get(rig.base + "/tasks/" + id + "/changes")).json()).latest;
  // handIn waits for a hand-in other than last and returns it.
  const handIn = async (last) => {
    let sha = "";
    await rig.waitFor("a hand-in", 90_000, async () => (sha = await latest()) && sha !== last);
    return sha;
  };
  const first = await handIn("");
  // The round's FAIL rings the soldier too, which hands in for this test's own messages alone.
  rig.munsu("review", id);
  rig.munsu("send", id + "/soldier-1", "again");
  const second = await handIn(first);

  await page.goto(rig.base + "/tasks/" + id);
  const panel = page.locator(info.project.name === "phone" ? "#sheet" : "#panel");
  const shown = panel.getByLabel("Showing");
  const openLink = async () => {
    if (await page.locator("#sheet").count()) await panel.getByRole("button", { name: "Close changes" }).click();
    await page.getByRole("link", { name: "Latest hand-in " + second.slice(0, 7) }).click();
  };
  await openLink();
  await expect(shown).toHaveValue(second);
  await shown.selectOption(first);
  await expect(panel.getByRole("button", { name: /one\.txt/ })).toBeVisible();
  // Its failed round shows where the files are, and on the Review tab; the chip is the run's
  // title, as the top bar says it: a newer hand-in no round opened on.
  await expect(panel).toContainText("Round 1 failed this hand-in.", { timeout: 60_000 });
  await expect(panel.getByRole("button", { name: /^Review/ }).first()).toContainText("FAIL");
  await expect(panel.locator(".p-head .chip")).toHaveText("Unreviewed");
  expect(await room(shown), "the hand-in shown is cut").toBeGreaterThanOrEqual(0);
  await checkView(page, info, "changes-failed");
  await panel.getByRole("button", { name: "Read the review" }).click();
  await expect(panel).toContainText("one is not enough");
  await panel.getByRole("button", { name: /^Changes/ }).click();
  await openLink();
  await expect(panel).not.toContainText("failed this hand-in");
  await expect(shown).toHaveValue(second);
  await checkView(page, info, "changes-asked");

  await shown.selectOption(first);
  rig.munsu("send", id + "/soldier-1", "once more");
  const third = await handIn(second);
  await expect(panel).toContainText("A newer hand-in, " + third.slice(0, 7));
  await expect(shown).toHaveValue(first);

  rig.munsu("stop", id, "--discard");
});

// A hand-in the required checks hold back says so where the person looks, until one is taken.
test("a blocked hand-in shows why until a good one is taken", async ({ page, rig }, info) => {
  const id = "blocked." + info.project.name;
  rig.munsu("start", id, "--project", "app", "-m",
    "soldier: git rm -q README && git commit -qm drop && munsu done -m drop\n" +
    "soldier-bell: grep -q 'restore the readme' \"$FAKE_DIR/inbox\" && test ! -e README && { d=internal/a/very/deeply/nested/package/path/that/goes/on; mkdir -p $d && touch $d/handler_with_a_very_long_descriptive_name_1.go $d/handler_with_a_very_long_descriptive_name_2.go && echo back > README && git add -A && git commit -qm back && munsu done -m back; }");
  await openHome(page, rig);
  await page.goto(rig.base + "/tasks/" + id);
  const next = page.locator(".tab-body:not([hidden]) .next");
  await expect(next).toContainText("is blocked by required checks: readme (exit 1)", { timeout: 90_000 });
  await expect(page.locator(".tab-body:not([hidden])").getByRole("button", { name: "Open a review round" })).not.toHaveClass(/primary/);
  await page.getByRole("button", { name: "Changes and review" }).click();
  const panel = page.locator(info.project.name === "phone" ? "#sheet" : "#panel");
  await expect(panel).toContainText("is blocked by required checks: readme (exit 1)");
  await expect(panel).not.toContainText("No hand-in yet");
  await checkView(page, info, "changes-blocked");

  rig.munsu("send", id + "/soldier-1", "restore the readme");
  await expect(panel.getByRole("button", { name: /README/ })).toBeVisible({ timeout: 90_000 });
  await expect(panel).not.toContainText("blocked by required checks");

  // Long paths that differ at the end read differently: nothing of a name or its directory is cut.
  const names = panel.locator(".fname");
  await expect(names.filter({ hasText: /_[12]\.go/ })).toHaveCount(2);
  const cut = (all) => all.filter((e) => [e, ...e.querySelectorAll("*")].some((x) => x.scrollWidth > x.clientWidth + 1 && getComputedStyle(x).display !== "inline")).length;
  expect(await names.evaluateAll(cut)).toBe(0);
  await checkView(page, info, "changes-long-names");
  await names.filter({ hasText: "_2.go" }).click();
  const head = page.locator(".view-head code.path");
  await expect(head).toContainText("_2.go");
  expect(await head.evaluateAll(cut)).toBe(0);
  await checkView(page, info, "changes-long-diff");

  rig.munsu("stop", id, "--discard");
});
