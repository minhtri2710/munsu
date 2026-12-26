// The chat with the Human's lead agent: the page the workbench opens on. It has a rig of its own,
// whose only serve holds the chats and whose lead is e2e/testdata/fakelead, which does what a
// message says.
import { test, expect, checkView } from "../fixtures.js";
import { setup } from "../rig.js";
import { tab } from "../workspace.js";

let rig, teardown;
test.beforeAll(async () => { ({ rig, teardown } = await setup({ lead: true })); });
test.afterAll(async () => { await teardown?.(); });

const box = (page) => tab(page).getByRole("textbox", { name: /essage to your lead agent$/ });
const doing = (page) => tab(page).locator(".doing > summary");
const log = (page) => tab(page).locator(".log");

async function say(page, text) {
  await box(page).fill(text);
  await tab(page).getByRole("button", { name: "Send", exact: true }).click();
}

async function begin(page, text) {
  await page.goto(rig.base + "/chats/new");
  await tab(page).getByLabel("Harness").selectOption("fakelead");
  await say(page, text);
  await expect(page).toHaveURL(/\/chats\/(?!new)[\w-]+$/);
}

test("the first message starts the chat, and the last chat opens again", async ({ page }, info) => {
  await page.goto(rig.base + "/");
  await expect(page).toHaveURL(rig.base + "/chats/new");
  await checkView(page, info, "chat-new");
  await tab(page).getByLabel("Project").selectOption("docs");
  await tab(page).getByLabel("Harness").selectOption("fakelead");
  // What the agent says is text, whatever it looks like.
  const markup = '<img src=x onerror="document.title=1"><script>1</script> **bold**';
  await say(page, markup);
  await expect(log(page)).toContainText("you said <img src=x");
  await expect(log(page).locator("strong")).toHaveCount(2);
  await expect(log(page).locator("img, script")).toHaveCount(0);
  await expect(box(page)).toHaveValue("");
  await expect(doing(page)).toContainText("Done, waiting for you");
  await doing(page).click();
  await expect(tab(page).locator(".doing dl")).toContainText("docs");
  await checkView(page, info, "chat");
  const at = page.url();

  await begin(page, "second chat");
  await expect(log(page)).toContainText("you said second chat");
  await page.goto(rig.base + "/");
  await expect(log(page)).toContainText("you said second chat");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back", exact: true }).click();
  await page.getByRole("group", { name: "Chats" }).getByRole("button", { name: /<img/ }).click();
  await expect(page).toHaveURL(at);
  await expect(log(page)).toContainText("you said <img");
});

test("a turn streams, takes queued and steered messages, survives a reload and stops", async ({ page }, info) => {
  await begin(page, "slow");
  await expect(tab(page).locator(".msg.writing")).toContainText("word2");
  await expect(log(page).locator(".entry")).toContainText(["slow", "word0 to word9"]);
  await expect(tab(page).locator(".msg.writing")).toHaveCount(0);

  await say(page, "hold");
  await expect(doing(page)).toContainText("Running bash");
  await say(page, "after this");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("after this");
  await page.reload();
  await expect(doing(page)).toContainText("Running bash");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("after this");
  await checkView(page, info, "chat-running");
  await tab(page).getByRole("button", { name: "Steer", exact: true }).click();
  await say(page, "look here");
  await expect(log(page)).toContainText("you said look here");
  await expect(log(page)).toContainText("you said after this");

  await say(page, "hold");
  await expect(doing(page)).toContainText("Running bash");
  await say(page, "keep me");
  await expect(tab(page).getByRole("group", { name: "Waits for this turn to end" })).toContainText("keep me");
  await tab(page).getByRole("button", { name: "Stop the turn" }).click();
  await expect(log(page)).toContainText("You stopped this turn.");
  await expect(box(page)).toHaveValue("keep me");
  await expect(log(page)).not.toContainText("you said keep me");
});

test("the agent's questions are answered in the chat", async ({ page }, info) => {
  await begin(page, "ask select");
  const ask = tab(page).getByRole("group", { name: "The agent asks: Sure?" });
  await expect(doing(page)).toContainText("Waiting for your answer");
  await checkView(page, info, "chat-asks");
  await ask.getByRole("button", { name: "Block" }).click();
  await expect(log(page)).toContainText("answered Block");
  await expect(ask).toHaveCount(0);
  await say(page, "ask confirm");
  await ask.getByRole("button", { name: "Yes" }).click();
  await expect(log(page)).toContainText("answered true");
  await say(page, "ask editor");
  await expect(ask.getByRole("textbox")).toHaveValue("draft");
  await ask.getByRole("textbox").fill("two\nlines");
  await ask.getByRole("button", { name: "Answer" }).click();
  await expect(log(page)).toContainText("answered two");
  await say(page, "ask input");
  await ask.getByRole("button", { name: "Dismiss" }).click();
  await expect(log(page)).toContainText("answered nothing");
});

test("a failure is said with its next step, and the next message goes on", async ({ page, allowed }, info) => {
  await begin(page, "crash");
  const bad = tab(page).getByRole("alert");
  await expect(bad.first()).toContainText("The turn was cut off");
  await expect(bad.first()).toContainText("Next step");
  await checkView(page, info, "chat-crashed");
  await say(page, "fail");
  await expect(bad.first()).toContainText("429 rate limit");
  await say(page, "untrusted");
  await expect(log(page)).toContainText("does not trust app yet");
  await expect(bad).toHaveCount(0);

  await say(page, "hold");
  await expect(doing(page)).toContainText("Running bash");
  allowed.push(/ERR_|Failed to (fetch|load)|status of 50/);
  await rig.restartServe();
  await expect(bad.first()).toContainText("The turn was cut off");
  await say(page, "are you there");
  await expect(log(page)).toContainText("you said are you there");

  // A harness that is not installed says so, and the message is not lost.
  allowed.push(/status of 409/);
  await page.goto(rig.base + "/chats/new");
  await tab(page).getByLabel("Harness").selectOption("pi");
  await say(page, "nobody home");
  await expect(bad.first()).toContainText("Next step");
  await expect(box(page)).toHaveValue("nobody home");
  await checkView(page, info, "chat-no-harness");
});

test("a chat closes to go on in a terminal, and opens here again", async ({ page }, info) => {
  await begin(page, "remember this");
  await expect(log(page)).toContainText("you said remember this");
  await expect(doing(page)).toContainText("Done, waiting for you");
  await tab(page).getByRole("button", { name: "Chat actions" }).click();
  await page.getByRole("menuitem", { name: "Close and go on in a terminal" }).click();
  const said = page.getByRole("dialog", { name: "Go on in a terminal" });
  await expect(said).toContainText("fakelead --session-id");
  await checkView(page, info, "chat-to-terminal");
  await page.keyboard.press("Escape");
  await expect(box(page)).toHaveCount(0);
  await tab(page).getByRole("button", { name: "Open it here again" }).click();
  await say(page, "and now");
  await expect(log(page)).toContainText("you said and now");
  await expect(log(page)).toContainText("you said remember this");
});
