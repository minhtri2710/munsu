// The tree of projects, tasks and agents, which is the workspace's navigation, and the phone's list
// of the same.
import { html, seatURL, useState, useEffect, useRef, useFeed } from "./lib.js";
import { Icon, IconBtn, Btn, Chip, Mark, Name, Empty, Outcome, openMenu, toneOf } from "./kit.js";
import { isPinned, onPins, pins } from "./pins.js";
import { chatName, markOf, saysOf } from "./chat.js";
import { NEW_CHAT, chatURL, idOf, nameOf, ws, is, PAGES, active, change, firstOf, open, taskURL } from "./shell-state.js";
import { keyOf } from "./layout.js";
import { NoProject, OTHER, newTask, others, palette, seatItems, taskItems, taskState } from "./shell-dialogs.js";

const isDone = (r) => r.lane === "ready" || r.lane === "delivered";
const FILTERS = [["all", "All", () => true], ["needs", "Needs you", (r) => r.needs.length > 0], ["run", "In progress", (r) => r.live && !isDone(r)], ["done", "Done", isDone]];
const test = (key) => FILTERS.find((f) => f[0] === key)[2];
const matches = (r) => {
  const text = [r.id, r.name, r.project, r.title, ...(r.seats || []).flatMap((s) => [s.name, s.harness, s.role])].join(" ").toLowerCase();
  return ws.query.toLowerCase().split(/\s+/).filter(Boolean).every((w) => text.includes(w));
};
const runsOf = () => ws.tree?.runs || [];
const stoppedOf = () => (ws.filter === "all" || ws.filter === "done" ? ws.tree?.stopped || [] : []).filter(matches);
const inProject = (r) => !ws.project || r.project === ws.project;
// waiting is the runs that wait on the Human, those with a seat that waits first.
const stuck = (r) => r.seats.some((s) => s.state === "waiting" || s.attention);
export const waiting = () => runsOf().filter((r) => r.needs.length).sort((a, b) => stuck(b) - stuck(a));
// apart is what waits on the Human in no open chat, which says so itself: runs, and results to approve.
const openChats = () => (ws.chats?.chats || []).filter((c) => !c.closed);
function apart() {
  const of = new Set(openChats().map((c) => c.id)), own = (r) => !of.has(r.chat);
  return { runs: waiting().filter(own), results: (ws.tree?.results || []).filter(own) };
}
// needing is how much waits on the Human, an open chat's questions and what it counts itself among it.
export function needing() {
  const { runs, results } = apart(), own = openChats().reduce((n, c) => n + c.needs + c.asks, 0);
  return { n: runs.length + results.length + own, what: own || results.length ? "thing" : "task" };
}

// Waits is apart as a group of buttons, each to what waits: rows on a desktop, a strip on a phone.
function Waits({ phone }) {
  const { runs, results } = apart(), cls = phone ? "btn" : "nav", mine = phone ? runs.filter(inProject) : runs;
  if (!mine.length && !results.length) return null;
  return html`<div class=${phone ? "chips strip" : "waits-on"} role="group" aria-label="Waiting on you">${!phone && html`<p class="side-label">Waiting on you</p>`}
    ${mine.map((r) => html`<button type="button" class=${cls} key=${r.id} title=${idOf(r) + ": " + r.needs[0]} onClick=${() => open(firstOf(r))}><${Mark} kind="task" state=${taskState(r)} /><span class="name"><${Name} text=${nameOf(r)} /></span></button>`)}
    ${results.map((r) => html`<button type="button" class=${cls} key=${r.id} title=${r.text} onClick=${() => open(r.href)}><${Icon} name="branch" /><span class="name">Result of ${r.name}</span></button>`)}</div>`;
}

function Filters() {
  const runs = runsOf().filter(inProject), old = (ws.tree?.stopped || []).filter(inProject).length;
  return html`<div class="seg" role="group" aria-label="Show">${FILTERS.map(([key, label, f]) => {
    const n = runs.filter(f).length + (key === "done" ? old : 0);
    return html`<button type="button" aria-pressed=${String(ws.filter === key)} class=${key === "needs" && n ? "hot" : null} onClick=${() => change(() => { ws.filter = key; })}>${label}<span class="n">${n}${key === "done" && ws.tree?.more ? "+" : ""}</span></button>`;
  })}</div>`;
}

const toggle = (key) => change(() => { if (!ws.closed.delete(key)) ws.closed.add(key); });

function Row({ level, id, path, name, hint, mark, tags, count, strong, last, label, items, fold, seq }) {
  const on = path && keyOf(path) === keyOf(active().path), shut = ws.closed.has(fold);
  const click = (e) => {
    if (e.target.closest(".acts")) return;
    if (fold && (!path || e.target.closest(".chev"))) toggle(fold);
    else open(path, e.altKey ? "beside" : undefined);
  };
  return html`<div role="treeitem" id=${id} class=${"row l" + Math.min(level, 5) + (on ? " sel" : "") + (strong ? " strong" : "") + (last ? " last" : "")} aria-level=${level}
      aria-expanded=${fold ? String(!shut) : null} aria-selected=${String(!!on)} aria-label=${label} tabindex="-1" data-fold=${fold} data-seq=${seq} onClick=${click}>
    <span class=${"chev" + (fold && !shut ? " down" : "")}>${fold && html`<${Icon} name="chev" />`}</span>${mark}<span class="name" title=${hint || name}><${Name} text=${name} /></span>
    ${items && html`<span class="acts">${is("split") && html`<${IconBtn} icon="beside" label=${"Open " + name + " beside"} tabindex="-1" onClick=${() => open(path, "beside")} />`}
      <${IconBtn} icon="more" label=${"Actions of " + name} tabindex="-1" aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, name, items())} /></span>`}
    ${tags}${count ? html`<span class="count" title=${count + " need you"}>${count}</span>` : null}
  </div>`;
}

const unread = (n) => n + " unread message" + (n === 1 ? "" : "s");

const seatRow = (run, s, level, last, at) => html`<${Row} key=${at + run.id + "/" + s.name} level=${level} last=${last} path=${seatURL(run.id, s.name)} name=${at ? nameOf(run) + " / " + s.name : s.name} mark=${html`<${Mark} kind=${s.harness} state=${s.state} />`}
  label=${s.name + " of " + nameOf(run) + ", " + s.harness + ", " + s.label + (s.hold ? ", on hold" : "") + (s.unacked > 0 ? ", " + unread(s.unacked) : "")} items=${() => seatItems(run, s)}
  tags=${html`${s.hold && html`<${Chip} tone="warn">held<//>`}${s.unacked > 0 && html`<span title=${unread(s.unacked)}><${Chip}>${s.unacked}<//></span>`}<span class="tag">${s.harness}</span>`} />`;

// says is what a row and a card tell of a run that needs nobody: a queued one, why it waits.
const says = (run) => run.queued ? run.state : run.title;

function taskRows(run, level, last, kids, at = "") {
  const fold = "task " + run.id, need = run.needs[0], seats = at ? [] : run.seats, n = seats.length + (at ? 0 : run.observed.length);
  const out = [html`<${Row} key=${at + run.id} level=${level} last=${last} fold=${n ? fold : null} path=${taskURL(run.id)} name=${nameOf(run)} hint=${idOf(run)} strong=${!!need} mark=${html`<${Mark} kind="task" state=${taskState(run)} />`}
    label=${nameOf(run) + ", " + (need ? run.title + ", needs you: " + need : says(run))} items=${() => taskItems(run)} tags=${run.queued && html`<span class="tag" title=${run.state}>queued</span>`} />`];
  if (!n || ws.closed.has(fold)) return out;
  seats.forEach((s, i) => {
    out.push(seatRow(run, s, level + 1, i === n - 1, ""));
    const under = kids(run.id + "/" + s.name);
    under.forEach((c, j) => out.push(...taskRows(c, level + 2, j === under.length - 1, kids)));
  });
  run.observed.forEach((o, i) => out.push(html`<${Row} key=${run.id + " " + o.name} level=${level + 1} last=${seats.length + i === n - 1} path=${taskURL(run.id) + "#seats"} name=${o.name}
    mark=${html`<${Mark} kind=${o.harness} state="unknown" />`} label=${o.name + ", " + o.harness + ", observed, read only"} tags=${html`<span class="tag">observed</span>`} />`));
  return out;
}

function rows() {
  const { tree } = ws, shown = runsOf().filter((r) => test(ws.filter)(r) && matches(r)), byID = new Map(shown.map((r) => [r.id, r]));
  const parent = (r) => byID.get((r.parent || "").split("/")[0]);
  // A child hangs under the seat that started it while that one shows.
  const nested = (r) => {
    const seen = new Set([r.id]);
    for (let p = parent(r); p; p = parent(p)) if (seen.has(p.id)) return false; else seen.add(p.id);
    const p = parent(r);
    return !!p && p.seats.some((s) => p.id + "/" + s.name === r.parent);
  };
  const kids = (tag) => shown.filter((r) => r.parent === tag && nested(r));
  const old = stoppedOf(), names = new Set([...tree.projects, ...shown.map((r) => r.project), ...old.map((r) => r.project)]), all = ws.filter === "all" && !ws.query;
  const out = [];
  const kept = pins().map((k) => {
    const [kind, tag] = k.split(" "), run = byID.get(tag.split("/")[0]), seat = kind === "seat" && run?.seats.find((s) => run.id + "/" + s.name === tag);
    return kind === "seat" ? seat && seatRow(run, seat, 2, false, "pin ") : run && taskRows(run, 2, false, kids, "pin ");
  }).filter(Boolean).flat();
  if (kept.length) {
    out.push(html`<${Row} key="pinned" level=${1} fold="pinned" name="Pinned" label="pinned" />`);
    if (!ws.closed.has("pinned")) out.push(...kept);
  }
  for (const p of [...names].sort()) {
    const mine = shown.filter((r) => r.project === p && !nested(r)), gone = old.filter((r) => r.project === p), fold = "project " + p;
    if (!all && !mine.length && !gone.length) continue;
    out.push(html`<${Row} key=${fold} level=${1} fold=${fold} name=${p || "No project"} label=${"project " + (p || "unknown")} count=${runsOf().filter((r) => r.project === p && r.needs.length).length} />`);
    if (ws.closed.has(fold)) continue;
    mine.forEach((r) => out.push(...taskRows(r, 2, false, kids)));
    if (!mine.length && all && tree.projects.includes(p) && !runsOf().some((r) => r.project === p)) out.push(html`<div key=${"none " + p} class="tree-empty"><span>No live task</span><${Btn} kind="sm" onClick=${() => newTask(p)}>New task<//></div>`);
    if (!gone.length) continue;
    // Stopped runs stay folded until opened, but for a filter that asks for them.
    const key = "stopped " + p, unfolded = ws.closed.has(key) !== !all;
    out.push(html`<div key=${key} role="treeitem" class="row l2" aria-level="2" aria-expanded=${String(unfolded)} aria-label=${"stopped tasks of " + p} tabindex="-1" data-fold=${key} data-flip="" onClick=${() => toggle(key)}>
      <span class=${"chev" + (unfolded ? " down" : "")}><${Icon} name="chev" /></span><span class="name">Stopped</span><span class="count plain">${gone.length}</span></div>`);
    if (unfolded) gone.forEach((r, i) => out.push(html`<${Row} key=${"old " + r.uuid + r.at} level=${3} last=${i === gone.length - 1} path=${r.uuid ? taskURL(r.id, r.uuid) : "/tasks"} name=${nameOf(r)} hint=${idOf(r)} mark=${html`<${Mark} kind="task" state="stopped" />`}
      label=${nameOf(r) + ", stopped " + r.at + (r.unreadable ? ", its record cannot be read" : "")} tags=${html`<span class="tag">${r.at.slice(0, 10)}</span>`} />`));
  }
  if (tree.more && (ws.filter === "all" || ws.filter === "done") && !ws.query) out.push(html`<div key="more" class="tree-more"><${Btn} kind="sm ghost" onClick=${() => open("/tasks#archive")}>Older stopped runs<//></div>`);
  return out;
}

function usePins() {
  const [, again] = useState(0);
  useEffect(() => onPins(() => again((n) => n + 1)), []);
}

function Tree() {
  const box = useRef(null);
  usePins();
  // One row is in the tab order: the one last focused, else the open tab's, else the first.
  useEffect(() => {
    const all = [...box.current.querySelectorAll("[role=treeitem]")];
    if (all.includes(document.activeElement)) return;
    const one = all.find((r) => r.classList.contains("sel")) || all[0];
    for (const r of all) r.tabIndex = r === one ? 0 : -1;
  });
  const keys = (e) => {
    const all = [...box.current.querySelectorAll("[role=treeitem]")], i = all.indexOf(e.target);
    if (i < 0 || e.metaKey || e.ctrlKey) return;
    const { fold } = e.target.dataset, wide = e.target.getAttribute("aria-expanded"), level = +e.target.ariaLevel;
    let to = null;
    if (e.key === "ArrowDown") to = all[i + 1];
    else if (e.key === "ArrowUp") to = all[i - 1];
    else if (e.key === "Home") to = all[0];
    else if (e.key === "End") to = all.at(-1);
    else if (e.key === "ArrowRight") { if (fold && wide === "false") toggle(fold); else if (fold) to = all[i + 1]; }
    else if (e.key === "ArrowLeft") { if (fold && wide === "true") toggle(fold); else to = all.slice(0, i).reverse().find((r) => +r.ariaLevel < level); }
    else if (e.key === "Enter" || e.key === " ") e.target.click();
    else if (e.key === "ContextMenu" || e.key === "F10" && e.shiftKey) e.target.querySelector("[aria-haspopup]")?.click();
    else return;
    e.preventDefault();
    to?.focus();
  };
  return html`<div class="tree" role="tree" aria-label="Projects, tasks and agents" ref=${box} onKeyDown=${keys} onfocusin=${(e) => { if (e.target.role === "treeitem") for (const r of box.current.querySelectorAll("[role=treeitem]")) r.tabIndex = r === e.target ? 0 : -1; }}>
    ${rows()}${!runsOf().some((r) => test(ws.filter)(r) && matches(r)) && !stoppedOf().length && (ws.query || ws.filter !== "all") && html`<${Empty} title="Nothing matches"><p>Clear the filter to see every task.</p><//>`}</div>`;
}

function Status() {
  const { state } = useFeed(), w = ws.tree?.watcher;
  const text = state === "waiting" ? "reconnecting" : state === "ended" ? "not live" : w?.state ? "watcher " + w.state : ws.tree ? "watcher unknown" : "connecting";
  const tone = state === "live" && w?.state ? { ready: "ok", starting: "run", stopped: "bad" }[w.state] || "warn" : "quiet";
  return html`<p class="watcher" role="status" title=${[w?.note, w?.step].filter(Boolean).join("; ")}><span class=${"led " + tone}></span>${text}</p>`;
}

function Notes() {
  const { end } = useFeed(), notes = [...(end ? [end.why + "; " + end.step] : []), ...(ws.tree?.watcher?.note ? [ws.tree.watcher.note + "; " + ws.tree.watcher.step] : []), ...(ws.tree?.notes || []), ...(ws.tree?.mail?.length ? [html`Stopped tasks hold unacked mail: ${ws.tree.mail.map((m, i) => html`${i ? ", " : ""}<button type="button" class="linkish" title=${m.title} onClick=${() => open(m.href)}>${m.text}</button>`)}`] : [])].slice(0, 3);
  return notes.length ? html`<ul class="side-notes" tabindex="0" aria-label="Notes">${notes.map((n) => html`<li>${n}</li>`)}</ul>` : null;
}

// Chats is the chats used last, with the one on screen; all of them are under New chat.
const CHATS = 5;
function Chats() {
  const list = ws.chats?.chats;
  if (!list) return null;
  // Over a phone's list no tab is on screen.
  const at = ws.hub ? "" : active().path, open_ = list.filter((c) => !c.closed), top = open_.filter((c, i) => i < CHATS || c.asks || c.needs || chatURL(c.id) === at);
  return html`<div class="chats" role="group" aria-label="Chats">
    <button type="button" class="nav" aria-current=${at === NEW_CHAT ? "page" : null} onClick=${() => open(NEW_CHAT)}><${Icon} name="plus" /><span>New chat</span></button>
    ${top.map((c) => html`<button type="button" class="nav" key=${c.id} aria-current=${at === chatURL(c.id) ? "page" : null} onClick=${() => open(chatURL(c.id))} title=${chatName(c) + " · " + c.project}>
      <${Mark} kind=${c.harness} state=${markOf(c)} /><span class="name">${chatName(c)}</span><span class=${c.asks || c.needs ? "chip warn" : "muted"}>${saysOf(c)}</span></button>`)}</div>`;
}

const Brand = () => html`<button type="button" class="brand" aria-label="munsu chat" onClick=${() => open("/")}>
  <svg viewBox="0 0 32 32" class="brand-mark" aria-hidden="true"><rect width="32" height="32" rx="9" class="bm-bg" /><path d="M8 23V11M8 14.5c1-3.5 8-4.5 8 1V23M16 15.5c1-4.5 8-5.5 8 1V23" class="bm-m" /></svg>munsu</button>`;

const bare = () => !ws.tree.projects.length && !ws.tree.runs.length && !ws.tree.stopped.length;

const Body = ({ children }) => !ws.tree ? html`<p class="muted tree-wait" role="status">Reading the tasks…</p>` : ws.tree.error ? html`<${Outcome} data=${{ kind: "error", title: ws.tree.error, step: "munsu doctor names what is wrong" }} />` : bare() ? html`<${NoProject} />` : children;

export function Side() {
  const at = active().path.split(/[?#]/)[0];
  return html`<nav id="side" aria-label="Workbench">
    <div class="side-head"><${Brand} />
      <${IconBtn} icon="back" label="Back" onClick=${() => history.back()} /><${IconBtn} icon="chev" label="Forward" onClick=${() => history.forward()} />
      <${IconBtn} icon="search" label="Go to (Ctrl K)" onClick=${() => palette()} /><${IconBtn} icon="side" label="Hide the tree" onClick=${() => change(() => { ws.side = false; })} /></div>
    <${Chats} /><${Waits} />
    <input type="search" id="tree-filter" class="filter" placeholder="Filter tasks and agents…  /" aria-label="Filter tasks and agents" autocomplete="off" autocapitalize="off" spellcheck=${false} value=${ws.query} onInput=${(e) => change(() => { ws.query = e.target.value; })} />
    <button type="button" class="nav" onClick=${() => newTask()}><${Icon} name="plus" /><span>New task</span></button>
    <${Filters} />
    <p class="side-label">Projects</p>
    <${Body}><${Tree} /><//>
    <${Notes} />
    <div class="side-foot"><button type="button" class="nav" aria-haspopup="menu" aria-current=${OTHER.includes(at) ? "page" : null} onClick=${(e) => others(e.currentTarget)}><${Icon} name="more" /><span>Other</span></button><${Status} /></div>
  </nav>`;
}

function Card({ run, kids }) {
  const need = run.needs[0], agent = (r, s, child) => html`<button type="button" class=${"t-agent" + (child ? " child" : "")} onClick=${() => open(seatURL(r.id, s.name))} aria-label=${nameOf(r) + "/" + s.name + ", " + s.harness + ", " + s.label}>
    <${Mark} kind=${s.harness} state=${s.state} /><span class="name">${child ? nameOf(r) + " · " + s.name : s.name}</span><${Chip} tone=${s.state === "done" ? "quiet" : toneOf(s.state)}>${s.label}<//><${Icon} name="chev" /></button>`;
  return html`<article class=${"t-card" + (need ? " needs" : "")}>
    <button type="button" class="t-main" onClick=${() => open(taskURL(run.id))} title=${idOf(run)} aria-label=${nameOf(run) + ", " + (need ? run.title + ", needs you: " + need : says(run))}><${Mark} kind="task" state=${taskState(run)} size="lg" />
      <span class="t-text"><b>${nameOf(run)}</b><span class="chips"><${Chip} tone=${need ? (run.tone === "bad" ? "bad" : "warn") : toneOf(taskState(run))}>${need || says(run)}<//></span><span class="muted">${run.project}${run.layout ? " · " + run.layout : ""}</span></span></button>
    ${run.seats.length > 0 && html`<div class="t-agents">${run.seats.map((s) => html`${agent(run, s)}${kids(run.id + "/" + s.name).map((c) => c.seats.map((b) => agent(c, b, true)))}`)}</div>`}
  </article>`;
}

// Hub is a phone's first screen: the projects, what waits, the filters and a card for each task.
export function Hub() {
  const shown = runsOf().filter((r) => inProject(r) && test(ws.filter)(r) && matches(r)), old = stoppedOf().filter(inProject);
  const kids = (tag) => shown.filter((r) => r.parent === tag), has = new Set(shown.flatMap((r) => r.seats.map((s) => r.id + "/" + s.name)));
  const scope = (label, value) => ({ label, checked: ws.project === value, run: () => change(() => { ws.project = value; }) });
  usePins();
  const top = shown.filter((r) => !has.has(r.parent) || r.parent.split("/")[0] === r.id).sort((a, b) => isPinned("task " + b.id) - isPinned("task " + a.id));
  return html`<nav id="side" aria-label="Workbench">
    <div class="hub-head"><div class="pill-bar"><button type="button" class="brand" aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, "Project", [scope("All projects", ""), ...(ws.tree?.projects || []).map((p) => scope(p, p))])}>${ws.project || "All projects"}<${Icon} name="down" /></button></div>
      <div class="pill-bar"><${IconBtn} icon="search" label="Go to" onClick=${() => palette()} /></div></div>
    <${Waits} phone />
    <${Chats} />
    <${Filters} /><${Notes} />
    <p class="p-label">Tasks</p>
    <${Body}><div class="cards">${top.map((r) => html`<${Card} key=${r.id} run=${r} kids=${kids} />`)}
      ${ws.filter === "done" && old.map((r) => html`<article class="t-card" key=${r.uuid + r.at}><button type="button" class="t-main" onClick=${() => open(r.uuid ? taskURL(r.id, r.uuid) : "/tasks")}><${Mark} kind="task" state="stopped" size="lg" /><span class="t-text" title=${idOf(r)}><b>${nameOf(r)}</b><span class="muted">${r.project} · stopped ${r.at.slice(0, 10)}</span></span></button></article>`)}
      ${!top.length && !(ws.filter === "done" && old.length) && html`<${Empty} title=${ws.filter === "all" ? "No live tasks" : "Nothing here"}><p>${ws.filter === "all" ? "Ask for one in a chat, or start one under Other." : "No task matches this filter."}</p><//>`}</div><//>
  </nav>`;
}
