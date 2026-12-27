// What the workspace shows, and the ways it changes: which tabs are open in which pane, what the
// tree filters on and whether the changes panel is open. A tab is a page's address, so opening one
// is going to its address, and the browser's back and forward go through them.
import { store, handinURL } from "./lib.js";
import { ask, onLostFocus } from "./kit.js";
import * as L from "./layout.js";

export const media = { phone: "(max-width: 759px)", split: "(min-width: 900px)", dock: "(min-width: 1100px)", touch: "(max-width: 759px), (pointer: coarse)" };
export const is = (name) => matchMedia(media[name]).matches;

// roomFor is whether n columns of panes, none under 280px, fit beside the tree and the docked
// changes panel.
export const columnsQuery = (n) => "(min-width: " + (n * 280 + (ws.side ? 296 : 0) + (ws.panel.open && is("dock") ? 324 : 0)) + "px)";
export const roomFor = (n) => matchMedia(columnsQuery(n)).matches;
// canAddColumn is the one condition for every way to make a pane beside the others.
export const canAddColumn = () => is("split") && roomFor(L.columns(ws.layout.root) + 1);

export const ws = {
  layout: L.restore(store.get("layout", null)),
  tree: null,
  // chats is { harnesses, chats } as serve sends them, or { refused } with why it does not.
  chats: null,
  // hub is whether a phone shows the task list rather than a tab.
  hub: false,
  side: store.get("side", true),
  // asked counts the hand-in addresses a person opened: the same one again is a new request.
  panel: { open: false, task: "", uuid: "", sha: "", asked: 0 },
  filter: "all",
  query: "",
  project: "",
  closed: new Set(store.get("closed", [])),
  attention: 0,
  // drawn are the tabs shown since the page loaded; the others are not built until they are.
  drawn: new Set(),
  dirty: new Set(),
  shut: [],
  draw: () => {},
};

export const PAGES = {
  "/": ["Chat", "chat"], "/tasks": ["Overview", "tasks"], "/inbox": ["Inbox", "inbox"], "/workflows": ["Workflows", "flow"], "/reviews": ["Reviews", "check"], "/agents": ["Agents", "chat"],
  "/schedules": ["Schedules", "clock"], "/activity": ["Activity", "pulse"], "/cost": ["Cost", "cost"], "/search": ["Search", "search"], "/devices": ["Devices", "device"], "/settings": ["Settings", "gear"],
};

const enc = encodeURIComponent;
export const taskURL = (id, uuid = "") => "/tasks/" + enc(id) + (uuid ? "?uuid=" + enc(uuid) : "");
export const active = () => L.activeTab(ws.layout);
export const liveRun = (task, uuid = "") => ws.tree?.runs?.find((r) => r.id === task && r.live && (!uuid || r.uuid === uuid));

// nameOf is what a person reads for run r, and idOf what its title adds: its id, when the name is
// not that.
export const nameOf = (r) => r.name || r.id;
export const idOf = (r) => (r.name ? r.name + " (" + r.id + ")" : r.id);
const known = (x) => liveRun(x.task, x.uuid) || ws.tree?.stopped?.find((r) => r.id === x.task && r.uuid === x.uuid);
const taskName = (x) => known(x)?.name || x.task;

export function titleOf(tab) {
  const x = L.parse(tab.path);
  if (x.kind === "seat") return taskName(x) + " / " + x.seat;
  if (x.kind === "diff") return x.file.split("/").pop();
  if (x.kind === "task") return taskName(x);
  if (x.kind === "chat") return x.page === NEW_CHAT ? "New chat" : ws.chats?.chats?.find((c) => c.id === x.chat)?.title || "Chat";
  return PAGES[x.page]?.[0] || tab.title || x.seat || (x.task && taskName(x)) || "Page";
}
export function iconOf(tab) {
  const x = L.parse(tab.path);
  return x.kind === "diff" ? "file" : x.kind === "task" ? "tasks" : x.kind === "chat" ? "chat" : PAGES[x.page]?.[1] || (x.page?.startsWith("/workflows") ? "flow" : "file");
}

// save keeps the layout in this browser, without what was searched for.
function save() {
  const kept = JSON.parse(JSON.stringify(ws.layout));
  for (const p of L.leaves(kept.root)) for (const t of p.tabs) if (L.parse(t.path).page === "/search") t.path = "/search";
  store.set("layout", kept);
  store.set("side", ws.side);
  store.set("closed", [...ws.closed].slice(-500));
}

export function change(f) {
  f?.();
  save();
  ws.draw();
}

const here = () => location.pathname + location.search + location.hash;
// visit makes the address the active tab's, as a new step of the history or in place of this one.
export function visit(step = true) {
  const to = ws.hub ? "/tasks" : active().path, state = { hub: ws.hub };
  if (to === here() && !!history.state?.hub === ws.hub) return;
  history[step ? "pushState" : "replaceState"](state, "", to);
}

// unpinned is path without the run it names when that run is the live one, so that a link with a
// run and one without open the same tab.
function unpinned(path) {
  const x = L.parse(path);
  if (!x.uuid || !liveRun(x.task, x.uuid)) return path;
  const url = new URL(path, location.origin);
  url.searchParams.delete("uuid");
  return url.pathname + url.search + url.hash;
}

// "/" is the chat used last, and a new one when none is open. chatHome is its address, "/" while the
// chats are not known or are not for this window.
export const NEW_CHAT = "/chats/new";
export const chatURL = (id) => "/chats/" + enc(id);
export function chatHome() {
  if (!ws.chats?.chats) return "/";
  const last = ws.chats.chats.find((c) => !c.closed);
  return last ? chatURL(last.id) : NEW_CHAT;
}

// homeTabs gives each tab at "/" the address of the chat it shows. One that is open already goes, unless
// that empties its pane.
export function homeTabs() {
  const to = chatHome();
  if (to === "/") return;
  const at = L.find(ws.layout, (t) => t.path === "/");
  if (!at) return;
  const other = L.find(ws.layout, (t) => t.path === to);
  if (other && at.pane.tabs.length > 1) {
    const front = at.tab === active();
    L.drop(ws.layout, at.pane, at.i);
    if (front) {
      other.pane.active = other.pane.tabs.indexOf(other.tab);
      ws.layout.focus = other.pane.id;
    }
  } else at.tab.path = to;
  visit(false);
  change();
}

// unpinTabs drops the uuid from each tab whose run the tree now lists as live, as one opened before
// the tree knew the run keeps it. `was` tells its page that the address alone changed.
export function unpinTabs() {
  let changed = false;
  for (const tab of L.leaves(ws.layout.root).flatMap((p) => p.tabs)) {
    const path = unpinned(tab.path);
    if (path !== tab.path) [tab.was, tab.path, changed] = [tab.path, path, true];
  }
  if (!changed) return;
  visit(false);
  change();
}

// open shows path: in the tab that has it, else in a new one of the focused pane, or with
// "beside" in a pane next to it. A hand-in's address opens its task with the changes panel at it.
export function open(path, where, step = true) {
  path = path === "/" ? chatHome() : unpinned(path);
  const x = L.parse(path), l = ws.layout;
  if (x.kind === "handin") {
    const y = L.parse(active().path);
    ws.panel = { open: true, task: x.task, uuid: x.uuid, sha: x.sha, asked: ws.panel.asked + 1 };
    if (ws.hub || y.task !== x.task || y.uuid !== x.uuid) return open(taskURL(x.task, x.uuid), where, step);
    return change();
  }
  const from = L.focused(l), key = L.keyOf(path);
  const at = L.find(l, (t) => L.keyOf(t.path) === key), hidden = at && at.pane === from && from.tabs[from.active] !== at.tab;
  if (at) at.tab.path = path;
  const tab = at?.tab || { id: l.next++, path, title: "" };
  // A phone's Back from a file's diff goes to the tab it was opened from.
  if (x.kind === "diff" && L.parse(active().path).kind !== "diff") tab.from = active().id;
  // With no room for it, what would open beside opens as a tab, never in a pane nobody sees.
  if (where === "beside" && is("split") && (!at || hidden) && (L.leaves(l.root).length > 1 ? roomFor(L.columns(l.root)) : canAddColumn())) {
    const all = L.leaves(l.root), to = all[(all.indexOf(from) + 1) % all.length];
    const pane = to === from ? L.addPane(l, from, "row") : to;
    if (hidden) L.move(l, from, at.i, pane);
    else L.put(l, pane, tab);
  } else if (at) {
    at.pane.active = at.i;
    l.focus = at.pane.id;
  } else L.put(l, from, tab);
  ws.hub = false;
  visit(step);
  change();
}

export function select(pane, i) {
  pane.active = i;
  ws.layout.focus = pane.id;
  visit();
  change();
}
export function focus(id) {
  if (ws.layout.focus === id) return;
  ws.layout.focus = id;
  visit(false);
  change();
}
// toTab gives the focus to what the focused pane's tab is for: its message box, its terminal, else
// the tab itself. On a phone the box would bring up the keyboard over the conversation.
export function toTab() {
  const body = document.getElementById("body-" + active().id);
  if (!body) return;
  body.tabIndex = -1;
  (!is("phone") && body.querySelector(".composer textarea") || body.querySelector("[data-term-screen]") || body).focus();
}
// arrive is toTab once what was chosen is drawn, unless that was a dialog.
export const arrive = () => requestAnimationFrame(() => { if (!document.querySelector("dialog[open]")) toTab(); });
onLostFocus(() => requestAnimationFrame(() => { if (document.activeElement === document.body) arrive(); }));
export function toHub() {
  ws.hub = true;
  visit();
  change();
}

export const leaving = () => ask({ title: "Leave unsaved changes?", text: "The workflow you are editing has changes that are not saved. They are lost when you leave it.", ok: "Leave them", danger: true });

// go changes the address of one tab; moved says that its content changed it already.
export async function go(tab, path) {
  if (ws.dirty.has(tab.id) && !(await leaving())) return;
  [tab.path, tab.was] = [path];
  if (tab === active()) visit();
  change();
}
export function moved(tab, path) {
  tab.path = path;
  if (tab === active()) visit(false);
  change();
}

export async function closeTabs(tabs) {
  if (tabs.some((t) => ws.dirty.has(t.id)) && !(await leaving())) return;
  for (const tab of tabs) {
    const at = L.find(ws.layout, (t) => t === tab);
    if (!at) continue;
    ws.shut.push([tab.path, at.pane.id]);
    L.drop(ws.layout, at.pane, at.i);
    ws.drawn.delete(tab.id);
  }
  visit(false);
  change();
}
export function reopen() {
  const last = ws.shut.pop();
  if (!last) return;
  if (L.leaves(ws.layout.root).some((p) => p.id === last[1])) ws.layout.focus = last[1];
  open(last[0]);
}

// split puts a new pane by pane with the tab that reads well beside its active one.
export function split(pane, dir) {
  if (dir === "row" && !canAddColumn()) return;
  const x = L.parse(pane.tabs[pane.active].path), run = x.task && liveRun(x.task, x.uuid);
  const want = [...(run?.seats || []).map((s) => "/tasks/" + enc(run.id) + "/seats/" + enc(s.name) + "/chat"), run && taskURL(run.id), chatHome(), "/tasks", "/inbox", "/activity", "/workflows", "/cost"];
  const path = want.find((p) => p && !L.find(ws.layout, (t) => L.keyOf(t.path) === L.keyOf(p))) || "/search";
  const made = L.addPane(ws.layout, pane, dir);
  if (!made) return;
  L.put(ws.layout, made, { id: ws.layout.next++, path, title: "" });
  visit();
  change();
}
export function moveTab(from, i, to) {
  L.move(ws.layout, from, i, to);
  visit(false);
  change();
}
export function toNewPane(from, i, dir) {
  if (dir === "row" && !canAddColumn()) return;
  const made = L.addPane(ws.layout, from, dir);
  if (made) moveTab(from, i, made);
}

export function showChanges(run) {
  open(handinURL(run.id, run.sha || "none", { uuid: run.uuid }));
  if (!run.sha) change(() => { ws.panel.sha = ""; });
}

// firstOf is the tab to open for a run that waits: the exited or waiting seat its first need names, its
// inbox when only mail waits, else its task.
export function firstOf(run) {
  if (run.lead) return "/tasks/" + enc(run.id) + "/seats/" + enc(run.lead) + "/chat";
  return taskURL(run.id) + (run.mail && run.needs.length === 1 ? "/inbox" : "");
}

// start opens the address the page was loaded at: "/" the chat, and on a phone "/tasks" the task
// list.
export function start() {
  const path = here();
  ws.hub = path === "/tasks" && is("phone");
  if (!ws.hub) open(path, undefined, false);
  visit(false);
  window.addEventListener("popstate", (e) => {
    if (e.state?.hub && is("phone")) change(() => { ws.hub = true; });
    else open(here(), undefined, false);
  });
  window.addEventListener("beforeunload", (e) => { if (ws.dirty.size) e.preventDefault(); });
}
