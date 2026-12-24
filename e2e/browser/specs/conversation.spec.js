// A seat's conversation in the workspace, from a session file made up here: it follows the file,
// shows markup as text, redacts, and lets the machine's own browser change who else reads.
import fs from "node:fs";
import path from "node:path";
import { test, expect, signIn, checkView } from "../fixtures.js";

const line = (o) => JSON.stringify(o) + "\n";

function sessionFile(home) {
  const root = path.join(home, ".claude", "projects");
  return fs.readdirSync(root, { recursive: true }).filter((f) => f.endsWith(".jsonl")).map((f) => path.join(root, f));
}

test("a conversation is followed, redacted and drawn as text", async ({ page, rig }, info) => {
  const id = "talk." + info.project.name;
  const before = new Set(fs.existsSync(path.join(rig.home, ".claude", "projects")) ? sessionFile(rig.home) : []);
  rig.munsu("start", id, "--project", "app", "-m",
    "soldier: echo made > made.txt && git add made.txt && git commit -qm made && munsu done -m made");
  let file;
  await expect.poll(() => (file = sessionFile(rig.home).find((f) => !before.has(f))) !== undefined).toBe(true);
  fs.writeFileSync(file,
    line({ type: "user", uuid: "u1", timestamp: "2026-01-01T10:00:00Z", message: { content: "Run the tests, see https://example.com/a." } }) +
    line({ type: "assistant", uuid: "a1", parentUuid: "u1", timestamp: "2026-01-01T10:00:01Z", message: { content: [
      { type: "thinking", thinking: "Look first." },
      { type: "tool_use", id: "t1", name: "Bash", input: { command: "go test ./... --token ghp_0123456789abcdefghij" } },
    ], stop_reason: "tool_use" } }) +
    line({ type: "user", uuid: "r1", parentUuid: "a1", timestamp: "2026-01-01T10:00:02Z", message: { content: [{ type: "tool_result", tool_use_id: "t1", content: "ok" }] } }));

  // Mail with no header, and an answer that is only control sequences, must not break the page.
  const inbox = path.join(rig.munsuHome, "tasks", id, "seats", "soldier-1", "inbox");
  fs.mkdirSync(inbox, { recursive: true });
  fs.writeFileSync(path.join(inbox, "00000000-0000-4000-8000-000000000000"), "no header", { mode: 0o600 });
  fs.appendFileSync(file, line({ type: "assistant", uuid: "a0", parentUuid: "r1", timestamp: "2026-01-01T10:00:02Z",
    message: { content: [{ type: "text", text: "\u001b[0m\u001b[1m" }], stop_reason: "end_turn" } }));

  await signIn(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  const log = page.getByLabel("Conversation of " + id + "/soldier-1");
  await expect(log.getByText("Run the tests")).toBeVisible();
  await expect(log.getByRole("link", { name: "https://example.com/a" })).toBeVisible();
  await log.getByText("2 steps").click();
  await log.getByText("Bash", { exact: true }).click();
  await expect(log.getByLabel("Input")).toContainText("[redacted]");
  await expect(log).not.toContainText("ghp_0123456789");

  fs.appendFileSync(file, line({ type: "assistant", uuid: "a2", parentUuid: "a0", timestamp: "2026-01-01T10:00:03Z",
    message: { content: [{ type: "text", text: "All pass <img src=x onerror=alert(1)> javascript:alert(1)" }], stop_reason: "end_turn" } }));
  await expect(log.getByText("All pass <img")).toBeVisible();
  await expect(log.locator("img")).toHaveCount(0);
  await expect(log.getByRole("link")).toHaveCount(1);
  await checkView(page, info, "conversation");
  // The hand-in is a card of the conversation, which opens its changes.
  await expect(log.getByText("Handed in")).toBeVisible();

  await page.goto(rig.base + "/settings");
  const allow = page.getByRole("switch", { name: "Paired devices read conversations" });
  await expect(allow).toHaveAttribute("aria-checked", "false");
  await allow.press("Space");
  await expect(allow).toHaveAttribute("aria-checked", "true");
  await checkView(page, info, "conversation-access");
  await allow.press("Space");
  await expect(allow).toHaveAttribute("aria-checked", "false");
  rig.munsu("stop", id, "--discard");
});

test("a late page of earlier entries leaves the next conversation alone", async ({ page, rig }, info) => {
  const id = "late." + info.project.name;
  const before = new Set(fs.existsSync(path.join(rig.home, ".claude", "projects")) ? sessionFile(rig.home) : []);
  rig.munsu("start", id, "--project", "app", "-m", "Say hello.");
  let file;
  await expect.poll(() => (file = sessionFile(rig.home).find((f) => !before.has(f))) !== undefined).toBe(true);
  fs.writeFileSync(file, Array.from({ length: 120 }, (_, i) =>
    line({ type: "user", uuid: "m" + i, parentUuid: i ? "m" + (i - 1) : null, message: { content: "entry " + i } })).join(""));

  await signIn(page, rig);
  await page.goto(rig.base + "/tasks/" + id + "/seats/soldier-1/chat");
  let answer;
  const held = new Promise((r) => { answer = r; });
  await page.route("**/conversation?**", async (route) => { await held; await route.continue(); });
  const asked = page.waitForRequest("**/conversation?**");
  await page.getByRole("button", { name: "Show earlier" }).click();
  await asked;
  // A restart is another generation of the seat, so its conversation is drawn anew while the
  // answer for the old one is still on its way.
  await expect(page.getByRole("button", { name: "Reading…" })).toBeVisible();
  rig.munsu("restart", id + "/soldier-1");
  await expect(page.getByRole("button", { name: "Show earlier" })).toBeEnabled();
  const done = page.waitForResponse("**/conversation?**");
  answer();
  await (await done).finished();
  // The answer is acted on after its body is read; give that a frame before looking.
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => setTimeout(r, 100))));
  await expect(page.getByText("entry 0", { exact: true })).toHaveCount(0);
  rig.munsu("stop", id, "--discard");
});
