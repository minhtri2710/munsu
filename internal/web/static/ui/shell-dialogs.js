// The workspace's actions: menus of a seat, a task and a pane, and the dialogs they open.
import { html, api, seatURL, onSignedOut, useState, useEffect, useMemo, useRef, useLayoutEffect } from "./lib.js";
import { Icon, Btn, Empty, Mark, Outcome, ask, openDialog, openMenu, toast } from "./kit.js";
import { isPinned, togglePin } from "./pins.js";
import { NEW_CHAT, chatURL, ws, is, PAGES, active, arrive, change, closeTabs, focus, go, liveRun, moveTab, nameOf, open, reopen, canAddColumn, showChanges, split, taskURL, toNewPane } from "./shell-state.js";
import { MAX_PANES, focused, leaves, parse } from "./layout.js";

const enc = encodeURIComponent;

// act posts an action and says how it went: a note when done, a dialog with why when not.
export async function act(path, form) {
  const { ok, aborted, data } = await api(path, { method: "POST", form });
  if (aborted) return false;
  if (ok && data?.kind === "done" && !data.warnings?.length) toast(data.title);
  else openDialog(data?.title || "Refused", () => html`<${Outcome} data=${{ ...data, title: "" }} />`);
  return ok;
}

const pin = (key) => ({ label: isPinned(key) ? "Unpin" : "Pin to the top", run: () => togglePin(key) });
const beside = (path) => !is("phone") && { label: "Open beside", run: () => open(path, "beside"), why: is("split") ? "" : "needs a wider window" };

export async function restart(run, seat, fresh) {
  const tag = run.id + "/" + seat.name;
  const sure = await ask({ title: "Restart " + tag + (fresh ? " with a new conversation" : ""), danger: true, ok: "Restart",
    text: "This ends generation " + seat.gen + (fresh ? " and leaves its conversation behind." : "; it goes on in the same conversation where its harness can.") });
  if (sure) act(seatURL(run.id, seat.name, "") + "/restart", { uuid: run.uuid, gen: seat.gen, confirm: true, fresh });
}

export function seatItems(run, seat, view) {
  const tag = run.id + "/" + seat.name, path = seatURL(run.id, seat.name, "", run.live ? "" : run.uuid), chat = seatURL(run.id, seat.name, view || "chat", run.live ? "" : run.uuid);
  const stopped = run.live ? "" : "the task has stopped", at = { uuid: run.uuid, gen: seat.gen };
  return [
    view && is("phone") && { label: view === "terminal" ? "Show conversation" : "Show terminal", run: () => open(seatURL(run.id, seat.name, view === "terminal" ? "chat" : "terminal", run.live ? "" : run.uuid)) },
    beside(chat),
    run.live && pin("seat " + tag),
    { label: seat.hold ? "Take off hold" : "Put on hold", why: stopped, run: () => act(path + "/hold", { ...at, off: seat.hold }) },
    seat.held > 0 && { label: "Release held messages", run: () => act(path + "/release", at) },
    { label: "Restart…", why: stopped, run: () => restart(run, seat, false) },
    { label: "Restart, new conversation…", why: stopped, run: () => restart(run, seat, true) },
    null,
    { label: "Details, rewind and fork", run: () => open(path) },
    { label: "Mail of this agent", why: stopped, run: () => open(path + "/inbox") },
  ].filter((x) => x !== false);
}

export function taskItems(run) {
  const path = taskURL(run.id, run.live ? "" : run.uuid), queued = run.queued ? "not started" : "", stopped = queued || (run.live ? "" : "already stopped");
  return [
    { label: "Open task", run: () => open(path) },
    beside(path),
    !queued && pin("task " + run.id),
    { label: "Changes and review", why: queued, run: () => showChanges(run) },
    { label: "Mail to you", why: stopped, run: () => open("/tasks/" + enc(run.id) + "/inbox") },
    null,
    { label: "Open a review round", why: stopped, run: () => act("/tasks/" + enc(run.id) + "/review", { uuid: run.uuid }) },
    { label: "Preview stop…", why: stopped, run: () => stopTask(run) },
  ].filter((x) => x !== false);
}

export function paneItems(pane) {
  const all = leaves(ws.layout.root), tab = pane.tabs[pane.active];
  const full = !is("split") ? "needs a wider window" : all.length >= MAX_PANES ? "four panes at most" : "";
  const right = full || (canAddColumn() ? "" : "needs a wider window");
  return [
    { label: "Split right", why: right, run: () => split(pane, "row") },
    { label: "Split down", why: full, run: () => split(pane, "col") },
    null,
    ...all.map((p, i) => p !== pane && { label: "Move tab to pane " + (i + 1), run: () => moveTab(pane, pane.tabs.indexOf(tab), p) }),
    { label: "Move tab to a new pane", why: right || (pane.tabs.length < 2 ? "it is the only tab" : ""), run: () => toNewPane(pane, pane.tabs.indexOf(tab), "row") },
    null,
    { label: "Close tab", run: () => closeTabs([tab]) },
    { label: "Close other tabs", why: pane.tabs.length < 2 ? "it is the only tab" : "", run: () => closeTabs(pane.tabs.filter((t) => t !== tab)) },
    { label: "Close pane", why: all.length < 2 ? "the last pane" : "", run: () => closeTabs([...pane.tabs]) },
    { label: "Reopen closed tab", why: ws.shut.length ? "" : "nothing closed", run: reopen },
  ].filter((x) => x !== false);
}

// A stop is previewed first, and confirmed on the run the preview read.
function stopTask(run) {
  // The row or button that asked goes once the run has stopped.
  let done = false;
  openDialog("Stop " + run.id, (close) => html`<${Stop} run=${run} close=${close} stopped=${() => { done = true; }} />`, { onClose: () => done && arrive() });
}
function Stop({ run, close, stopped }) {
  const [drop, setDrop] = useState(false), [said, say] = useState(null), [busy, setBusy] = useState(false);
  const path = "/tasks/" + enc(run.id) + "/stop";
  const post = async (to, form) => {
    setBusy(true);
    const { aborted, data } = await api(to, { method: "POST", form });
    if (aborted) return;
    setBusy(false);
    say(data);
    if (data.kind === "done" && !data.confirm) stopped();
  };
  const c = said?.confirm;
  return html`<form class="form one" onSubmit=${(e) => { e.preventDefault(); if (!busy) post(path + "/preview", { discard: drop }); }}>
      <label class="check-row"><input type="checkbox" checked=${drop} onChange=${(e) => { setDrop(e.target.checked); say(null); }} />drop unmerged work</label>
      <${Outcome} data=${said} take />
      <div class="actions"><${Btn} kind="ghost" onClick=${close}>${said?.kind === "done" && !c ? "Close" : "Cancel"}<//>
        ${c ? html`<${Btn} kind="danger" busy=${busy} onClick=${() => post(path, { uuid: c.uuid, discard: c.discard })}>Stop ${run.id}<//>`
          : html`<${Btn} type="submit" kind="primary" busy=${busy}>Preview<//>`}</div>
    </form>`;
}

// What was typed into New task and not yet started, by the project its button named, so a closed
// dialog loses nothing. It is in memory alone: another principal gets another document.
const unsent = new Map();
onSignedOut(() => unsent.clear());

// NoProject is what a new home shows: a task needs a project, which only a terminal adds.
export const NoProject = () => html`<${Empty} title="No project yet"><p>In a terminal, run <code>munsu init</code> inside a git repository. It shows here at once.</p><//>`;

export function newTask(project = "") {
  openDialog("New task", (close) => html`<${Start} project=${project} close=${close} />`);
}

// shown is the project a person is looking at: the run on screen's, or a phone hub's choice.
function shown() {
  const x = parse(active().path);
  return (!(is("phone") && ws.hub) && x.task && liveRun(x.task, x.uuid || "")?.project) || ws.project || "";
}

function Start({ project, close }) {
  const [said, say] = useState(null), [busy, setBusy] = useState(false), [, again] = useState(0);
  const projects = ws.tree?.projects || [];
  const [draft] = useState(() => unsent.get(project) || unsent.set(project, {}).get(project));
  const [first] = useState(() => project || shown());
  const chosen = draft.project ?? (projects.includes(first) ? first : projects.length === 1 ? projects[0] : "");
  const keep = (e) => { draft[e.target.name] = e.target.value; again((n) => n + 1); };
  const submit = async (e) => {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    const { ok, status, aborted, data } = await api("/tasks", { form: Object.fromEntries(new FormData(e.target)) });
    if (aborted) return;
    setBusy(false);
    if (ok && status === 201) unsent.delete(project);
    if (ok && status === 201 && !data.warnings?.length) {
      close();
      toast(data.title);
      open(data.link);
      arrive();
    } else say(data);
  };
  const plain = { autocomplete: "off", autocapitalize: "off", spellcheck: false };
  const field = (name) => ({ name, value: draft[name] || "", onInput: keep });
  const { state, step } = ws.tree?.watcher || {};
  if (ws.tree && !ws.tree.error && !projects.length) return html`<${NoProject} />`;
  return html`<form class="form" onSubmit=${submit}>
    ${step && html`<p class="need wide" role="status"><${Icon} name="alert" /><span>The home's watcher is ${state}, so munsu opens no seat pane; ${step}</span></p>`}
    <label>Task id<input ...${field("id")} required maxlength="40" placeholder="fix.login" ...${plain} /></label>
    <label>Project${projects.length ? html`<select name="project" required value=${chosen} onChange=${keep}>
      ${projects.length > 1 && html`<option value="">Choose a project</option>`}${projects.map((p) => html`<option value=${p}>${p}</option>`)}</select>` : html`<input ...${field("project")} required ...${plain} />`}</label>
    <label class="wide">Brief<textarea ...${field("brief")} required rows="5"></textarea></label>
    <label>Layout (optional)<input ...${field("layout")} ...${plain} /></label>
    <label>Harness (optional)<input ...${field("harness")} ...${plain} /></label>
    <div class="wide" aria-live="polite"><${Outcome} data=${said} take />
      ${said?.link && said.link !== "/tasks" && html`<${Btn} kind="sm" onClick=${() => { close(); open(said.link); }}>${said.linkText}<//>`}</div>
    <div class="actions wide"><${Btn} type="submit" kind="primary" busy=${busy}>Start<//></div>
  </form>`;
}

export const KEYS = [["Ctrl K or ⌘ K", "go to a task, agent, page or action"], ["/", "filter the tree"], ["g h", "chat"], ["g t", "tasks"], ["g r", "reviews"], ["g a", "agents"], ["g w", "workflows"],
  ["g e", "activity"], ["g c", "cost"], ["g i", "inbox"], ["g d", "devices"], ["j / k", "next or previous file of a hand-in"], ["Enter", "send the message"], ["Shift Enter", "a new line in the message"], ["@", "name a file or an agent in the message"], ["↑ ↓ ← →", "move in the tree, the tabs and the menus, or size a pane"], ["?", "these keys"], ["Esc", "close"]];
export function help() {
  openDialog("Keyboard shortcuts", () => html`<dl class="kv keys-list">${KEYS.map(([k, what]) => html`<div><dt><kbd>${k}</kbd></dt><dd>${what}</dd></div>`)}</dl>`);
}

// others opens the pages that are neither a chat nor a task, the most used first. A phone has its New
// task here; a desktop has it in the tree.
export const OTHER = ["/inbox", "/workflows", "/schedules", "/activity", "/cost", "/tasks", "/reviews", "/agents", "/search", "/devices", "/settings"];
export function others(el) {
  const n = { "/inbox": ws.tree?.inbox, "/workflows": ws.tree?.awaiting };
  openMenu(el, "Other", [...(is("phone") ? [{ label: "New task", run: () => newTask() }, null] : []), ...OTHER.map((p) => ({ label: PAGES[p][0], count: n[p], run: () => { open(p); arrive(); } }))]);
}

// switcher lists the open tabs and the agents of the task on screen, for a phone's title.
export function switcher(titles, run) {
  const tabs = leaves(ws.layout.root).flatMap((p) => p.tabs), at = active();
  const paths = [...tabs.map((t) => [t.path, titles(t)]), ...(run?.seats || []).map((s) => [seatURL(run.id, s.name, "chat", run.live ? "" : run.uuid), nameOf(run) + " / " + s.name])];
  const seen = new Set();
  openDialog("Switch to", (close) => html`<div class="list">${paths.filter(([, t]) => !seen.has(t) && seen.add(t)).map(([p, t]) => html`
    <button type="button" class="nav" aria-current=${p === at.path ? "page" : null} onClick=${() => { close(); open(p); arrive(); }}><span>${t}</span></button>`)}</div>`);
}

// score is how well text matches every word of query, its letters in order; -1 for no match.
function score(text, query) {
  let total = 0;
  for (const w of query.toLowerCase().split(/\s+/).filter(Boolean)) {
    const at = text.toLowerCase().indexOf(w);
    if (at >= 0) { total += at ? 1 : 0; continue; }
    let j = 0, last = -1, gaps = 0;
    for (let k = 0; k < text.length && j < w.length; k++) if (text[k].toLowerCase() === w[j]) { if (last >= 0) gaps += k - last - 1; last = k; j++; }
    if (j < w.length) return -1;
    total += 5 + gaps;
  }
  return total;
}

// palette opens what is chosen in pane, or in the focused one.
export function palette(pane) {
  openDialog("Go to", (close) => html`<${Palette} close=${close} pane=${pane} />`, { cls: "palette" });
}
function Palette({ close, pane }) {
  const [query, setQuery] = useState(""), [at, setAt] = useState(0);
  const list = useRef(null), field = useRef(null);
  const all = useMemo(() => {
    const out = [["Actions", "New chat", "", () => html`<${Icon} name="chat" />`, () => open(NEW_CHAT)], ["Actions", "New task", "", () => html`<${Icon} name="plus" />`, () => newTask()]], add = (...e) => out.push(e);
    const splits = [canAddColumn() && ["Split right", "row", "splitR"], is("split") && ["Split down", "col", "splitD"]];
    if (leaves(ws.layout.root).length < MAX_PANES) for (const [label, dir, icon] of splits.filter(Boolean)) add("Actions", label, "", () => html`<${Icon} name=${icon} />`, () => split(focused(ws.layout), dir));
    const runs = ws.tree?.runs || [];
    for (const c of ws.chats?.chats || []) add("Chats", c.title || "New chat", c.project, () => html`<${Icon} name="chat" />`, () => open(chatURL(c.id)));
    for (const r of runs) add("Tasks", nameOf(r), r.project + " · " + r.title, () => html`<${Mark} kind="task" state=${taskState(r)} />`, () => open(taskURL(r.id)), r.id);
    for (const r of runs) for (const s of r.seats) add("Agents", nameOf(r) + " / " + s.name, s.harness + " · " + s.label, () => html`<${Mark} kind=${s.harness} state=${s.state} />`, () => open(seatURL(r.id, s.name)), r.id);
    for (const [p, [title, icon]] of Object.entries(PAGES)) add("Pages", title, "", () => html`<${Icon} name=${icon} />`, () => open(p));
    for (const r of ws.tree?.stopped || []) if (r.uuid) add("Stopped", nameOf(r), r.project + " · " + r.at.slice(0, 10), () => html`<${Mark} kind="task" state="stopped" />`, () => open(taskURL(r.id, r.uuid)), r.id);
    return out;
  }, []);
  const groups = ["Actions", "Chats", "Tasks", "Agents", "Pages", "Stopped"];
  let shown = all.map((e, i) => ({ e, i, s: query.trim() ? score(e[1] + " " + e[2] + " " + e[0] + " " + (e[5] || ""), query) : 0 })).filter((x) => x.s >= 0);
  if (query.trim()) shown.sort((a, b) => a.s - b.s || a.i - b.i);
  shown = shown.slice(0, 60).sort((a, b) => query.trim() ? 0 : groups.indexOf(a.e[0]) - groups.indexOf(b.e[0]) || a.i - b.i).map((x) => x.e);
  if (query.trim()) shown.push(["Search", "Search all text for “" + query.trim() + "”", "briefs, mail, reviews", () => html`<${Icon} name="search" />`, () => open("/search?q=" + enc(query.trim()))]);
  const pick = (e) => {
    if (!e) return;
    close();
    if (pane) focus(pane.id);
    e[4]();
    arrive();
  };
  const keys = (e) => {
    const to = { ArrowDown: (at + 1) % shown.length, ArrowUp: (at + shown.length - 1) % shown.length }[e.key];
    if (to !== undefined) setAt(to);
    else if (e.key === "Enter" && !e.isComposing && e.keyCode !== 229) pick(shown[at]);
    else return;
    e.preventDefault();
  };
  useLayoutEffect(() => { list.current.querySelector("[aria-selected=true]")?.scrollIntoView({ block: "nearest" }); }, [at, query]);
  let group = "";
  return html`<div class="pal"><div class="pal-field"><${Icon} name="search" />
      <input ref=${field} type="search" role="combobox" aria-expanded="true" aria-controls="pal-list" aria-activedescendant=${"pal-" + at} aria-label="Go to" placeholder="Go to a task, agent, page or action"
        autocomplete="off" autocapitalize="off" spellcheck=${false} value=${query} onInput=${(e) => { setQuery(e.target.value); setAt(0); }} onKeyDown=${keys} /><kbd>Esc</kbd></div>
    <ul id="pal-list" role="listbox" aria-label="Matches" ref=${list}>${shown.map((e, i) => {
      const head = !query.trim() && e[0] !== group && html`<li role="presentation" class="group">${e[0]}</li>`;
      group = e[0];
      return html`${head}<li role="option" id=${"pal-" + i} aria-selected=${String(i === at)} onClick=${() => pick(e)}>${e[3]()}<span>${e[1]}</span><small>${e[2]}</small></li>`;
    })}</ul></div>`;
}

// taskState is a run's badge: what waits on the Human first, then what its seats prove.
export function taskState(run) {
  if (run.queued) return run.needs.length ? "bad" : "queued";
  if (!run.live) return "stopped";
  if (run.needs.length) return run.tone === "bad" ? "bad" : "waiting";
  if (run.lane === "ready" || run.lane === "delivered") return "done";
  for (const s of ["running", "starting", "waiting", "idle"]) if (run.seats.some((x) => x.state === s)) return s;
  return "unknown";
}

export { change, go };
