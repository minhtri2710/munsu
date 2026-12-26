// The panes as data: a node is a split { dir: "row"|"col", ratio, a, b } or a pane
// { id, tabs: [{ id, path, title }], active }. A layout is { root, focus, next }. Every function
// that changes one changes it in place.
export const MAX_PANES = 4;
const GAP = 8;

export const fresh = () => ({ root: { id: 1, tabs: [{ id: 2, path: "/" }], active: 0 }, focus: 1, next: 3 });

// parse is what a tab's address names.
export function parse(path) {
  const url = new URL(path, "http://munsu");
  const at = url.pathname.split("/").slice(1).map((s) => { try { return decodeURIComponent(s); } catch { return s; } });
  const uuid = url.searchParams.get("uuid") || "";
  if (at[0] === "chats" && at[1] && !at[2]) return { kind: "chat", chat: at[1], page: url.pathname };
  if (at[0] !== "tasks" || !at[1]) return { kind: "page", page: url.pathname };
  const of = { task: at[1], uuid };
  if (at[2] === "seats" && at[3] && (at[4] === "chat" || at[4] === "terminal") && !at[5]) return { ...of, kind: "seat", seat: at[3], view: at[4] };
  if (at[2] === "handin" && at[3] && !at[4]) return { ...of, kind: url.searchParams.get("file") ? "diff" : "handin", sha: at[3], file: url.searchParams.get("file") || "" };
  return { ...of, kind: at[2] ? "page" : "task", page: url.pathname, seat: at[2] === "seats" ? at[3] || "" : "" };
}

// keyOf is the same for two addresses one tab shows: a seat's views, a run's diffs, a page's filters.
export function keyOf(path) {
  const x = parse(path);
  if (x.kind === "seat") return "seat " + x.task + "/" + x.seat + " " + x.uuid;
  if (x.kind === "diff") return "diff " + x.task + " " + x.uuid;
  return x.page + " " + (x.uuid || "");
}

export const leaves = (n) => (n.dir ? [...leaves(n.a), ...leaves(n.b)] : [n]);
// columns is how many panes stand side by side under n.
export const columns = (n) => (n.dir ? (n.dir === "row" ? columns(n.a) + columns(n.b) : Math.max(columns(n.a), columns(n.b))) : 1);
export const focused = (l) => leaves(l.root).find((p) => p.id === l.focus) || leaves(l.root)[0];
export const activeTab = (l) => focused(l).tabs[focused(l).active];
export function find(l, test) {
  for (const pane of leaves(l.root)) {
    const i = pane.tabs.findIndex(test);
    if (i >= 0) return { pane, i, tab: pane.tabs[i] };
  }
  return null;
}

function swap(l, target, by) {
  const at = (n) => (n === target ? by : n.dir ? Object.assign(n, { a: at(n.a), b: at(n.b) }) : n);
  l.root = at(l.root);
}

// Panes in one line share it equally when one is added.
function balance(n) {
  if (!n.dir) return;
  const span = (m) => (m.dir === n.dir ? span(m.a) + span(m.b) : 1);
  n.ratio = span(n.a) / (span(n.a) + span(n.b));
  balance(n.a);
  balance(n.b);
}

// addPane splits pane and returns the new empty one, or null at the most panes.
export function addPane(l, pane, dir) {
  if (leaves(l.root).length >= MAX_PANES) return null;
  const made = { id: l.next++, tabs: [], active: 0 };
  swap(l, pane, { dir, ratio: 0.5, a: pane, b: made });
  balance(l.root);
  return made;
}

export function removePane(l, pane) {
  const parent = (n) => (!n.dir ? null : n.a === pane || n.b === pane ? n : parent(n.a) || parent(n.b));
  const p = parent(l.root);
  if (!p) return;
  const other = p.a === pane ? p.b : p.a;
  swap(l, p, other);
  if (l.focus === pane.id) l.focus = leaves(other)[0].id;
}

export function put(l, pane, tab) {
  pane.active = pane.tabs.push(tab) - 1;
  l.focus = pane.id;
}

// drop takes tab i out of pane; an empty pane goes, and the last one shows the chat.
export function drop(l, pane, i) {
  const [tab] = pane.tabs.splice(i, 1);
  pane.active = Math.max(0, Math.min(pane.active - (i < pane.active ? 1 : 0), pane.tabs.length - 1));
  if (!pane.tabs.length) {
    if (leaves(l.root).length > 1) removePane(l, pane);
    else pane.tabs.push({ id: l.next++, path: "/" });
  }
  return tab;
}

export function move(l, from, i, to) {
  if (from === to) return;
  const tab = from.tabs[i];
  put(l, to, tab);
  drop(l, from, i);
  l.focus = to.id;
}

export const nodeAt = (l, at) => [...at].reduce((n, k) => n[k], l.root);

// A length is [share of the panes' box, pixels], so a rect follows the window without measuring.
const px = ([f, p]) => "calc(" + (f * 100).toFixed(4) + "% + " + p.toFixed(2) + "px)";
const add = (a, b) => [a[0] + b[0], a[1] + b[1]];
const part = (a, r) => [a[0] * r, (a[1] - GAP) * r];

// place is where each pane and separator goes, as style objects.
export function place(l) {
  const panes = new Map(), seps = [];
  const style = (x, y, w, h) => ({ left: px(x), top: px(y), width: px(w), height: px(h) });
  const walk = (n, x, y, w, h, at) => {
    if (!n.dir) return panes.set(n.id, style(x, y, w, h));
    const row = n.dir === "row", all = row ? w : h, a = part(all, n.ratio), b = part(all, 1 - n.ratio), gap = add(row ? x : y, a), rest = add(gap, [0, GAP]);
    walk(n.a, x, y, row ? a : w, row ? h : a, at + "a");
    seps.push({ at, row, ratio: n.ratio, style: row ? style(gap, y, [0, GAP], h) : style(x, gap, w, [0, GAP]), box: style(x, y, w, h) });
    walk(n.b, row ? rest : x, row ? y : rest, row ? b : w, row ? h : b, at + "b");
  };
  walk(l.root, [0, 0], [0, 0], [1, 0], [1, 0], "");
  return { panes, seps };
}

// restore is a kept layout, or a fresh one when kept is not a layout this version wrote.
export function restore(kept) {
  let ids = 0;
  const seen = new Set();
  const node = (n) => {
    if (n.dir) {
      if (n.dir !== "row" && n.dir !== "col" || !(n.ratio >= 0.1 && n.ratio <= 0.9)) throw new Error("split");
      return { dir: n.dir, ratio: n.ratio, a: node(n.a), b: node(n.b) };
    }
    const tabs = n.tabs.filter((t) => typeof t.path === "string" && /^\/(?!\/)/.test(t.path) && !seen.has(keyOf(t.path)) && seen.add(keyOf(t.path)));
    if (!tabs.length || !Number.isInteger(n.id)) throw new Error("pane");
    ids = Math.max(ids, n.id, ...tabs.map((t) => t.id));
    return { id: n.id, tabs: tabs.map((t) => ({ id: t.id, path: t.path, title: typeof t.title === "string" ? t.title : "" })), active: Math.min(Math.max(0, n.active | 0), tabs.length - 1) };
  };
  try {
    const root = node(kept.root), all = leaves(root);
    if (all.length > MAX_PANES || !Number.isInteger(ids) || new Set([...all, ...all.flatMap((p) => p.tabs)].map((x) => x.id)).size !== all.length + all.flatMap((p) => p.tabs).length) throw new Error("ids");
    return { root, focus: all.some((p) => p.id === kept.focus) ? kept.focus : all[0].id, next: ids + 1 };
  } catch {
    return fresh();
  }
}
