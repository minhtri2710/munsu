// The workspace: the tree, up to four panes of tabs, the changes panel, and on a phone one screen at
// a time. A tab's body is placed over its pane rather than inside it, so moving a tab or splitting
// a pane never builds it again and nothing typed in it is lost.
import { html, render, api, startStream, useChannel, useFeed, useMedia, useState, useEffect, useLayoutEffect, useReducer, useRef, useErrorBoundary, seatURL, paired, onSignedOut } from "./lib.js";
import { Overlays, Icon, IconBtn, Btn, Chip, Mark, Name, Empty, Outcome, giving, modal, openMenu, toneOf, RUN_TONE } from "./kit.js";
import { Chat, NewChat } from "./chat.js";
import { Conversation, AccessSetting } from "./conversation.js";
import { Composer, clearDrafts } from "./composer.js";
import { Terminal } from "./terminal.js";
import { Changes, Diff } from "./changes.js";
import { Page } from "./page.js";
import { Side, Hub, waiting, needing } from "./shell-tree.js";
import { OTHER, help, others, palette, paneItems, seatItems, switcher, taskItems, KEYS } from "./shell-dialogs.js";
import { NEW_CHAT, homeTabs, ws, media, is, unpinTabs, roomFor, columnsQuery, canAddColumn, idOf, nameOf, active, change, closeTabs, firstOf, focus, go, iconOf, liveRun, moved, moveTab, open, select, split, start, taskURL, titleOf, toHub, toTab } from "./shell-state.js";
import * as L from "./layout.js";

// Guard keeps a fault of one part from the rest of the workspace.
function Guard({ children }) {
  const [fault, reset] = useErrorBoundary((e) => console.warn(e));
  if (!fault) return children;
  return html`<div class="body"><div class="column"><${Outcome} data=${{ kind: "error", title: "This part of the page failed", why: String(fault.message || fault), step: "load it again; the other tabs are not affected" }} />
    <div><${Btn} onClick=${reset}>Load it again<//></div></div></div>`;
}

// useRun is the run a tab is of: the live one from the tree, else its record, read once.
function useRun(task, uuid) {
  const [got, set] = useState(null), last = useRef(null);
  const live = task ? liveRun(task, uuid) : null, ready = !!ws.tree;
  if (live) last.current = live;
  const queued = ws.tree?.runs?.find((r) => r.id === task && r.queued);
  useEffect(() => {
    if (!task || live || queued || !ready) return;
    const stop = new AbortController();
    let timer;
    // No content: a start has the id. It ends in a run, or takes its directory back.
    const ask = () => api("/ui/runs/" + encodeURIComponent(task) + (uuid ? "?uuid=" + encodeURIComponent(uuid) : ""), { signal: stop.signal })
      .then((res) => { if (res.aborted || stop.signal.aborted) return; if (res.status === 204) timer = setTimeout(ask, 1000); else set({ key: task + " " + uuid, run: res.ok ? res.data : null, error: res.ok ? null : res.data }); });
    ask();
    return () => { clearTimeout(timer); stop.abort(); };
  }, [task, uuid, !!live, !!queued, ready]);
  if (live || queued) return { run: live || queued };
  if (got?.key === task + " " + uuid) return got;
  return { run: last.current?.id === task ? last.current : null };
}

// Banner is a task that waits on the Human and is not on screen.
function Banner({ on }) {
  const list = waiting().filter((r) => !on.has(r.id));
  if (!list.length) return null;
  const i = ws.attention % list.length, run = list[i], step = (d) => () => change(() => { ws.attention = (i + d + list.length) % list.length; });
  return html`<div class="attention" role="region" aria-label="Waiting on you"><p title=${run.needs[0]}><span class="dot"></span><b title=${idOf(run)}>${nameOf(run)}</b> · ${run.needs[0]}</p>
    ${list.length > 1 && html`<${IconBtn} icon="back" label="Previous waiting task" onClick=${step(-1)} /><span class="muted">${i + 1}/${list.length}</span><${IconBtn} icon="chev" label="Next waiting task" onClick=${step(1)} />`}
    ${is("split") ? html`<${Btn} kind="sm" onClick=${() => open(firstOf(run), "beside")}><span>Open beside</span><${Icon} name="beside" /><//>` : html`<${Btn} kind="sm" onClick=${() => open(firstOf(run))}>Open<//>`}</div>`;
}

function Seat({ run, seat, view, visible, banner, phone }) {
  const show = (v) => open(seatURL(run.id, seat.name, v, run.live ? "" : run.uuid));
  const props = { run, seat, visible, open, show };
  const pick = (v, icon, label) => html`<button type="button" aria-pressed=${String(view === v)} title=${label} aria-label=${label} onClick=${() => show(v)}><${Icon} name=${icon} /><span>${label}</span></button>`;
  // Another generation mounts what it shows anew; the message box stays, with what was typed in it.
  return html`<div class="view">
    ${(!phone || view === "terminal") && html`<div class="view-head"><div class="seg" role="group" aria-label="View">${pick("chat", "chat", "Conversation")}${pick("terminal", "term", "Terminal")}</div><span class="spacer"></span>
      ${seat.hold && html`<${Chip} tone="warn">on hold<//>`}<span class="meta">${seat.label}</span>
      ${!phone && html`<${IconBtn} icon="more" label="Agent actions" aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, "Agent actions", seatItems(run, seat, view))} />`}</div>`}
    ${banner}
    ${view === "terminal" ? html`<${Terminal} key=${seat.gen} ...${props} />` : html`<${Conversation} key=${seat.gen} ...${props} /><${Composer} ...${props} />`}
  </div>`;
}

function Settings() {
  return html`<div class="body"><div class="column">
    <h2>Privacy</h2><div class="card setting-card"><${AccessSetting} />
      <div class="setting next"><div><b>Paired devices</b><p class="muted">Phones and computers that open this workspace over the LAN.</p></div><${Btn} kind="sm" aria-label="Manage paired devices" onClick=${() => open("/devices")}>Manage<//></div></div>
    <h2>Keyboard</h2><dl class="kv keys-list">${KEYS.map(([k, what]) => html`<div><dt><kbd>${k}</kbd></dt><dd>${what}</dd></div>`)}</dl>
    ${paired && html`<h2>This device</h2><div class="card setting-card"><div class="setting"><div><b>Sign out</b><p class="muted">Unpairs this device. Unsent drafts go.</p></div>
      <form method="post" action="/logout" onSubmit=${clearDrafts}><button type="submit" class="btn danger sm">Sign out</button></form></div></div>`}
  </div></div>`;
}

function Queued({ run }) {
  return html`<div class="body"><div class="column"><h2 class="big" title=${idOf(run)}>${nameOf(run)}<${Chip} tone=${toneOf(run.needs.length ? "bad" : "queued")}>queued ${run.queued}<//></h2><p class="muted">${run.project}</p>
    <${Empty} title=${run.state}><p>It has no agents until it starts.</p><//>${run.notes.map((n) => html`<p class="muted">${n}</p>`)}</div></div>`;
}

// Tab is one tab's body. It stays as long as the tab does, hidden while another is active.
function Tab({ tab, style, visible, focused, on, phone }) {
  const x = L.parse(tab.path), { run, error } = useRun(x.task || "", x.uuid || "");
  const onDirty = (d) => { if (d) ws.dirty.add(tab.id); else ws.dirty.delete(tab.id); };
  const page = () => html`<${Page} path=${tab.path} was=${tab.was} visible=${visible} beat=${ws.tree} run=${x.task && !x.uuid && liveRun(x.task)?.uuid || ""} open=${open} go=${(p) => go(tab, p)} moved=${(p) => moved(tab, p)}
    onTitle=${(t) => { if (tab.title !== t) change(() => { tab.title = t; }); }} onDirty=${onDirty} />`;
  const body = () => {
    if (x.kind === "chat" && x.page !== NEW_CHAT) return html`<${Chat} key=${x.chat} id=${x.chat} visible=${visible} onDirty=${onDirty} />`;
    if (x.kind === "chat" || x.page === "/") return html`<${NewChat} go=${(p) => go(tab, p)} />`;
    if (x.kind === "page") return x.page === "/settings" ? html`<${Settings} />` : page();
    if (x.kind === "task") return run?.queued ? html`<${Queued} run=${run} />` : page();
    if (!run) return html`<div class="body"><div class="column">${error ? html`<${Outcome} data=${error} />` : html`<p class="muted" role="status">Loading…</p>`}</div></div>`;
    if (x.kind === "diff") return html`<${Diff} key=${run.uuid} run=${run} sha=${x.sha} file=${x.file} visible=${visible} front=${focused} open=${open} />`;
    const seat = run.seats.find((s) => s.name === x.seat);
    if (!seat) return html`<${Empty} title=${"No agent " + x.seat + " in " + run.id}><p><${Btn} kind="sm" onClick=${() => open(taskURL(x.task, x.uuid))}>Open ${run.id}<//></p><//>`;
    return html`<${Seat} key=${[run.uuid, seat.name].join(" ")} run=${run} seat=${seat} view=${x.view} visible=${visible} phone=${phone} banner=${focused && visible && html`<${Banner} on=${on} />`} />`;
  };
  // What had the focus here can go, as a message box does once its run stops; the tab keeps the focus.
  const left = ({ target }) => requestAnimationFrame(() => { if (!target.isConnected && document.activeElement === document.body) toTab(); });
  return html`<div class="tab-body" role="tabpanel" onfocusout=${left} id=${"body-" + tab.id} aria-label=${titleOf(tab)} hidden=${!visible} style=${style} data-tab=${tab.id}><${Guard}>${body()}<//></div>`;
}

const paneAt = (e) => L.leaves(ws.layout.root).find((p) => {
  const r = document.querySelector('[data-pane="' + p.id + '"]')?.getBoundingClientRect();
  return r && e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom;
});

function Strip({ pane, n, single }) {
  const all = L.leaves(ws.layout.root), full = all.length >= L.MAX_PANES, narrow = !canAddColumn();
  const list = single ? all.flatMap((p) => p.tabs.map((t, i) => [p, t, i])) : pane.tabs.map((t, i) => [pane, t, i]);
  const box = useRef(null), now = pane.tabs[pane.active].id;
  // The active tab stays in view, also when its pane is made narrower or its title longer.
  useLayoutEffect(() => {
    const show = () => box.current?.querySelector(".tab.on")?.scrollIntoView({ block: "nearest", inline: "nearest" }), size = new ResizeObserver(show);
    show();
    size.observe(box.current);
    size.observe(box.current.querySelector(".tab.on"));
    return () => size.disconnect();
  }, [now, list.length]);
  const keys = (e) => {
    const at = list.findIndex(([, t]) => t.id === now), d = { ArrowRight: 1, ArrowLeft: -1 }[e.key];
    if (e.key === "Delete") closeTabs([list[at][1]]);
    else if (d) {
      const [p, , i] = list[(at + d + list.length) % list.length];
      select(p, i);
      requestAnimationFrame(() => box.current?.querySelector("[aria-selected=true]")?.focus());
    } else return;
    e.preventDefault();
  };
  return html`<div class="tabs"><div class="tablist" role="tablist" aria-label=${"Tabs of pane " + n} ref=${box} onKeyDown=${(e) => { if (e.target.role === "tab") keys(e); }}>${list.map(([p, t, i]) => {
      const x = L.parse(t.path), on = t.id === now, seat = x.kind === "seat" && liveRun(x.task, x.uuid)?.seats.find((s) => s.name === x.seat), title = titleOf(t);
      return html`<span key=${t.id} class=${"tab" + (on ? " on" : "")} role="presentation" draggable="true" onDragStart=${(e) => { ws.drag = [p, i]; e.dataTransfer.setData("text/plain", title); e.dataTransfer.effectAllowed = "move"; }} onDragEnd=${() => { ws.drag = null; change(() => { ws.over = 0; }); }}
          onContextMenu=${(e) => { e.preventDefault(); select(p, i); openMenu(e.currentTarget.firstElementChild, "Pane actions", paneItems(p), e); }} onAuxClick=${(e) => { if (e.button === 1) closeTabs([t]); }}>
        <button type="button" role="tab" aria-selected=${String(on)} aria-controls=${"body-" + t.id} tabindex=${on ? 0 : -1} title=${x.task ? title + " (" + x.task + ")" : title} onClick=${() => select(p, i)}>${x.kind === "seat" ? html`<${Mark} kind=${seat?.harness} state=${seat ? seat.state : "stopped"} />` : html`<${Icon} name=${iconOf(t)} />`}<span><${Name} text=${title} /></span></button>
        <${IconBtn} icon="close" label=${"Close " + title} tabindex=${on ? 0 : -1} onClick=${() => closeTabs([t])} /></span>`;
    })}</div>
    <${IconBtn} icon="plus" label=${"Open in pane " + n} onClick=${() => palette(pane)} />
    ${is("split") && html`<${IconBtn} icon="splitR" class="split-btn" label=${full ? "Split right: four panes at most" : narrow ? "Split right: the window is too narrow" : "Split right"} disabled=${full || narrow} onClick=${() => split(pane, "row")} />
      <${IconBtn} icon="splitD" class="split-btn" label=${full ? "Split down: four panes at most" : "Split down"} disabled=${full} onClick=${() => split(pane, "col")} />`}
    <${IconBtn} icon="more" label="Pane actions" aria-haspopup="menu" onClick=${(e) => { focus(pane.id); openMenu(e.currentTarget, "Pane actions", paneItems(pane)); }} />
    ${all.length > 1 && !single && html`<${IconBtn} icon="close" label=${"Close pane " + n} onClick=${() => closeTabs([...pane.tabs])} />`}</div>`;
}

function Sep({ sep }) {
  const node = L.nodeAt(ws.layout, sep.at), size = (r) => change(() => { node.ratio = Math.min(0.8, Math.max(0.2, r)); });
  const keys = (e) => {
    const d = { [sep.row ? "ArrowLeft" : "ArrowUp"]: -0.05, [sep.row ? "ArrowRight" : "ArrowDown"]: 0.05 }[e.key];
    if (d) { e.preventDefault(); size(node.ratio + d); }
  };
  const down = (e) => {
    e.preventDefault();
    const el = e.currentTarget, rects = L.leaves(node).map((p) => document.querySelector('[data-pane="' + p.id + '"]').getBoundingClientRect());
    const from = Math.min(...rects.map((r) => (sep.row ? r.left : r.top))), to = Math.max(...rects.map((r) => (sep.row ? r.right : r.bottom)));
    el.setPointerCapture(e.pointerId);
    const move = (m) => size(((sep.row ? m.clientX : m.clientY) - from) / (to - from));
    el.addEventListener("pointermove", move);
    el.addEventListener("lostpointercapture", () => el.removeEventListener("pointermove", move), { once: true });
  };
  return html`<div class=${"sep" + (sep.row ? "" : " flat")} role="separator" tabindex="0" aria-orientation=${sep.row ? "vertical" : "horizontal"} aria-label=${sep.row ? "Resize panes left and right" : "Resize panes up and down"}
    aria-valuemin="20" aria-valuemax="80" aria-valuenow=${Math.round(sep.ratio * 100)} style=${sep.style} onKeyDown=${keys} onPointerDown=${down}></div>`;
}

function Panes({ phone, wide }) {
  const l = ws.layout, all = L.leaves(l.root), front = L.focused(l);
  // Where the columns would not fit, the focused pane shows alone, with every tab in its strip.
  useMedia(columnsQuery(L.columns(l.root)));
  useMedia(columnsQuery(L.columns(l.root) + 1));
  const single = !wide || all.length === 1 || !roomFor(L.columns(l.root));
  const { panes, seps } = single ? { panes: new Map([[front.id, { left: "0px", top: "0px", width: "100%", height: "100%" }]]), seps: [] } : L.place(l);
  const shown = ws.hub && phone ? [] : all.filter((p) => panes.has(p.id));
  const seen = new Map(shown.map((p) => [p.tabs[p.active].id, p]));
  for (const id of seen.keys()) ws.drawn.add(id);
  const on = new Set(shown.map((p) => L.parse(p.tabs[p.active].path).task)), head = phone ? "0px" : "41px";
  const under = (s) => ({ left: s.left, top: "calc(" + s.top + " + " + head + ")", width: s.width, height: "calc(" + s.height + " - " + head + ")" });
  const over = (e) => {
    if (!ws.drag) return;
    const p = paneAt(e);
    if (p && p !== ws.drag[0]) e.preventDefault();
    const id = p && p !== ws.drag[0] ? p.id : 0;
    if (id !== ws.over) change(() => { ws.over = id; });
  };
  const drop = (e) => {
    const p = ws.drag && paneAt(e), [from, i] = ws.drag || [];
    if (!p || p === from) return;
    e.preventDefault();
    ws.drag = null;
    ws.over = 0;
    moveTab(from, i, p);
  };
  const touch = (e) => {
    const id = e.target.closest?.("[data-pane]")?.dataset.pane || seen.get(+e.target.closest?.("[data-tab]")?.dataset.tab)?.id;
    if (id && !single) focus(+id);
  };
  const tabs = all.flatMap((p) => p.tabs).filter((t) => ws.drawn.has(t.id)).sort((a, b) => a.id - b.id);
  return html`<main id="panes" onDragOver=${over} onDrop=${drop} onPointerDown=${touch} onfocusin=${(e) => { if (!giving) touch(e); }}><div class="panes">
    ${!phone && shown.map((p) => html`<section key=${"pane" + p.id} class=${"pane" + (p === front && !single ? " focused" : "") + (ws.over === p.id ? " drop" : "")} aria-label=${"Pane " + (all.indexOf(p) + 1)} data-pane=${p.id} style=${panes.get(p.id)}><${Strip} pane=${p} n=${all.indexOf(p) + 1} single=${single && all.length > 1} /></section>`)}
    ${seps.map((s) => html`<${Sep} key=${"sep" + s.at} sep=${s} />`)}
    ${tabs.map((t) => {
      const p = seen.get(t.id);
      return html`<${Tab} key=${"tab" + t.id} tab=${t} visible=${!!p} focused=${p === front} on=${on} phone=${phone} style=${p ? under(panes.get(p.id)) : {}} />`;
    })}</div></main>`;
}

// useShown is the run the top bar and the changes panel are of: the active tab's.
function useShown() {
  const tab = active(), x = L.parse(tab.path), { run } = useRun(x.task || "", x.uuid || "");
  return { tab, x, run: run && !run.queued ? run : null, title: titleOf(tab) };
}

const toggleChanges = (run) => change(() => {
  const mine = ws.panel.task === run.id && (!ws.panel.uuid || ws.panel.uuid === run.uuid);
  ws.panel = { ...ws.panel, open: !ws.panel.open, task: run.id, uuid: run.uuid, sha: mine ? ws.panel.sha : "" };
});

function Top({ phone, at }) {
  const { tab, x, run, title } = at, seat = x.kind === "seat" && run?.seats.find((s) => s.name === x.seat);
  const changes = run && html`<button type="button" class=${phone ? "ib changes-btn" : "btn ghost changes-btn"} aria-label="Changes and review" title="Changes and review" aria-expanded=${String(ws.panel.open)} onClick=${() => toggleChanges(run)}><${Icon} name="panel" />${!phone && html`<span>Changes</span>`}</button>`;
  if (phone) {
    const back = () => {
      if (x.kind !== "diff") return toHub();
      const from = L.find(ws.layout, (t) => t.id === tab.from);
      if (from) select(from.pane, from.i); else open(taskURL(x.task, x.uuid));
    };
    return html`<header id="top"><div class="pill-bar"><${IconBtn} icon="back" label="Back" onClick=${back} /></div>
      <h1 class="pill-bar title"><button type="button" class="title-btn" aria-label=${title + ", switch"} onClick=${() => switcher(titleOf, run)}>${seat && html`<${Mark} kind=${seat.harness} state=${seat.state} />`}
        <span class="title-text"><span><${Name} text=${seat ? nameOf(run) : title} /></span>${run && html`<small>${seat ? seat.name + " · " + seat.label + (seat.hold ? ", on hold" : "") : run.project + " · " + run.title}</small>`}</span><${Icon} name="down" /></button></h1>
      ${run && html`<div class="pill-bar">${changes}<${IconBtn} icon="more" label=${seat ? "Agent actions" : "Task actions"} aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, "Actions", seat ? seatItems(run, seat, x.view) : taskItems(run))} /></div>`}</header>`;
  }
  const last = x.kind === "seat" || x.kind === "diff" ? title.split(" / ").pop() : x.seat;
  return html`<header id="top">${!ws.side && html`<${IconBtn} icon="side" label="Show the tree" onClick=${() => change(() => { ws.side = true; })} />`}
    <h1 class="crumbs">${run ? html`<span>${run.project}</span><${Icon} name="chev" />${last ? html`<button type="button" class="crumb" title=${idOf(run)} onClick=${() => open(taskURL(run.id, run.live ? "" : run.uuid))}><${Name} text=${nameOf(run)} /></button><${Icon} name="chev" /><b>${last}</b>` : html`<b title=${idOf(run)}><${Name} text=${nameOf(run)} /></b>`}<${Chip} tone=${RUN_TONE[run.tone] || "quiet"}>${run.title}<//>` : html`<b>${title}</b>`}</h1>
    ${changes}</header>`;
}

// Panel is the changes of the run on screen: at the side of a wide window, else in a sheet.
function Panel({ run, dock, phone }) {
  const ref = useRef(null), close = () => change(() => { ws.panel = { ...ws.panel, open: false }; });
  useLayoutEffect(() => {
    if (dock) return;
    return modal(ref.current);
  }, [dock]);
  const mine = ws.panel.task === run.id && (!ws.panel.uuid || ws.panel.uuid === run.uuid);
  const body = html`<${Guard}><${Changes} run=${run} sha=${mine && ws.panel.sha || run.sha} asked=${mine ? ws.panel.asked : 0} visible open=${open} close=${close} narrow=${!dock} /><//>`;
  if (dock) return html`<aside id="panel" aria-label="Changes and review">${body}</aside>`;
  return html`<dialog id="sheet" ref=${ref} aria-label="Changes and review" onCancel=${(e) => { e.preventDefault(); close(); }} onClick=${(e) => { if (e.target === ref.current) close(); }}><div class="sheet-body">
    <div class="sheet-head">${phone && html`<span class="grab" aria-hidden="true"></span>`}<${IconBtn} icon="close" label="Close changes" onClick=${close} /></div>${body}</div></dialog>`;
}

function Bar() {
  const at = ws.hub ? "hub" : active().path.split(/[?#]/)[0];
  const item = (label, icon, run, on, n, popup) => html`<button type="button" aria-haspopup=${popup} aria-current=${on ? "page" : null} onClick=${run}><${Icon} name=${icon} /><span>${label}</span>${n ? html`<span class="count">${n}</span>` : null}</button>`;
  return html`<nav id="bar" aria-label="Sections">${item("Chat", "chat", () => open("/"), at.startsWith("/chats/") && at !== NEW_CHAT, (ws.chats?.chats || []).filter((c) => !c.closed && (c.asks || c.needs)).length)}${item("Tasks", "tasks", toHub, at === "hub", waiting().length)}
    ${item("New", "plus", () => open(NEW_CHAT), at === NEW_CHAT)}${item("Other", "more", (e) => others(e.currentTarget), OTHER.includes(at), 0, "menu")}</nav>`;
}

const typing = (el) => !!el?.closest?.("input, textarea, select, [contenteditable], .term, [data-term-screen]");
const JUMPS = { h: "/", t: "/tasks", r: "/reviews", a: "/agents", w: "/workflows", e: "/activity", c: "/cost", i: "/inbox", d: "/devices" };
let prefix = 0;
function keys(e) {
  if (e.defaultPrevented || e.isComposing) return;
  const busy = document.querySelector("dialog[open], #menu");
  if ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === "k") {
    // Ctrl K in a seat's terminal is the seat's key.
    if (e.target.closest?.(".term, [data-term-screen]")) return;
    e.preventDefault();
    if (!busy) palette();
    return;
  }
  if (e.ctrlKey || e.metaKey || e.altKey || busy || typing(e.target)) return;
  const jump = Date.now() - prefix < 1200 && JUMPS[e.key];
  prefix = 0;
  if (jump) open(jump);
  else if (e.key === "g") { prefix = Date.now(); return; }
  else if (e.key === "?") help();
  else if (e.key === "/") {
    if (is("phone")) palette();
    else {
      if (!ws.side) change(() => { ws.side = true; });
      requestAnimationFrame(() => document.getElementById("tree-filter")?.select());
    }
  } else return;
  e.preventDefault();
}

function Shell() {
  const [, draw] = useReducer((n) => n + 1, 0);
  ws.draw = draw;
  ws.tree = useFeed().tree || ws.tree;
  useEffect(unpinTabs, [ws.tree]);
  useChannel({ kind: "chats" }, { chats: (l) => change(() => { ws.chats = l; }), refused: (why) => change(() => { ws.chats = { refused: why }; }), end: (why) => change(() => { ws.chats = { refused: why }; }) });
  useEffect(homeTabs);
  const phone = useMedia(media.phone), wide = useMedia(media.split), dock = useMedia(media.dock), at = useShown();
  const panel = ws.panel.open && at.run && !(phone && ws.hub);
  // How much waits on the Human, said when it rises and not at load.
  const all = needing(), need = ws.tree && !ws.tree.error ? all.n : null, before = useRef(null), [said, say] = useState("");
  useEffect(() => {
    if (need === null) return;
    say(before.current !== null && need > before.current ? need + " " + all.what + (need === 1 ? " needs you" : "s need you") : "");
    before.current = need;
  }, [need]);
  useEffect(() => { document.title = (need ? "(" + need + ") " : "") + (phone && ws.hub ? "Tasks" : at.title) + " · munsu"; });
  // A window that stops being a phone has no hub to show.
  useEffect(() => { if (!phone && ws.hub) change(() => { ws.hub = false; }); }, [phone]);
  const top = !["/", NEW_CHAT, "/tasks", "/inbox"].includes(at.x.page);
  // The status leads the frame: after it, it would make the page a pixel too tall and so scroll.
  return html`<p class="sr" role="status">${said}</p><div class=${"frame" + (panel && dock ? " panel" : "") + (ws.side ? "" : " no-side")} data-screen=${phone && ws.hub ? "hub" : "tab"}>
    <div class="lead">${!phone && html`<button type="button" class="skip" onClick=${toTab}>Skip to the open tab</button>`}
    ${phone ? ws.hub && html`<${Hub} />` : ws.side && html`<${Side} />`}
    ${!(phone && ws.hub) && html`<${Top} phone=${phone} at=${at} />`}</div>
    <${Panes} phone=${phone} wide=${wide} />
    ${panel && html`<${Panel} key=${String(dock)} run=${at.run} dock=${dock} phone=${phone} />`}
    ${phone && (ws.hub || !top) && html`<${Bar} />`}
  </div><${Overlays} />`;
}

// fit keeps the page above an on-screen keyboard where the browser lays it over the page, as Safari
// does; elsewhere the viewport tag has shrunk the page already.
const seen = window.visualViewport;
function fit() {
  const over = seen.scale === 1 && innerHeight - seen.height > 100;
  document.getElementById("app").style.height = over ? seen.height + "px" : "";
  if (over) scrollTo(0, 0);
}
seen?.addEventListener("resize", fit);

onSignedOut(clearDrafts);
document.addEventListener("keydown", keys);
// Safari on a phone shows :active only where something listens for a touch.
document.addEventListener("touchstart", () => {}, { passive: true });
start();
render(html`<${Shell} />`, document.getElementById("app"));
startStream();
// A paired browser may have accepted a self-signed certificate for this tab only, so over HTTPS
// only the installed app asks for the worker.
if ("serviceWorker" in navigator && (location.protocol === "http:" || matchMedia("(display-mode: standalone)").matches)) navigator.serviceWorker.register("/sw.js").catch(() => {});
