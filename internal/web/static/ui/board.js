// The board beside a chat: its runs, the plans that have none yet and its other tasks, drawn from munsu's
// records. A run reads from top to bottom: what is finished, the Now line, what runs, what is to come.
// Each step waited on keeps a track of its own down to the last step that waits on it.
import { html, seatURL, useMedia, useRef, useState } from "./lib.js";
import { Badge, Chip, Icon, IconBtn, Mark, RUN_TONE, openMenu } from "./kit.js";
import { seatItems, taskItems, taskState } from "./shell-dialogs.js";
import { Ask } from "./work.js";
import { media, nameOf, open, taskURL, ws } from "./shell-state.js";

const plural = (n, what) => n + " " + what + (n === 1 ? "" : "s");

// tracksOf gives each row its track and what is drawn in it: through, the tracks that pass it, from,
// those that join its step, and down, whether its own goes on. A row with no key has no step. A need
// further down, which a step that takes any of its needs can have, is left to the row's words.
function tracksOf(rows) {
  const last = new Map(), seen = new Set(), held = [];
  rows.forEach((r, i) => {
    for (const n of r.needs || []) if (seen.has(n)) last.set(n, i);
    if (r.key) seen.add(r.key);
  });
  let width = 1;
  const drawn = rows.map((r, i) => {
    const passing = () => held.flatMap((k, at) => k === null ? [] : [at]);
    if (!r.key) return { track: -1, through: passing(), from: [], down: false };
    const from = [...new Set(r.needs)].map((n) => held.indexOf(n)).filter((at) => at >= 0).sort((a, b) => a - b);
    const ends = from.filter((at) => last.get(held[at]) === i);
    for (const at of ends) held[at] = null;
    const through = passing(), free = held.indexOf(null), track = ends.length ? ends[0] : free < 0 ? held.length : free;
    const down = last.has(r.key);
    held[track] = down ? r.key : null;
    width = Math.max(width, track + 1);
    return { track, through, from, down };
  });
  return { rows: drawn, width };
}

// PITCH is the room of a track, and MOST that of all of them: a very wide run draws them closer.
const PITCH = 14, MOST = 76;

// Tracks draws one row. Its step stands at the middle of the row's first line, mid from the top, so
// that whatever else the row holds only makes the lines longer.
function Tracks({ row, width, pitch, mid, state }) {
  const x = (at) => pitch * at + PITCH / 2;
  return html`<span class="tracks" aria-hidden="true"><svg width=${width} height="100%">
      ${row.through.map((at) => html`<line x1=${x(at)} x2=${x(at)} y1="0" y2="100%" />`)}
      ${row.from.map((at) => html`<path d=${"M" + x(at) + " 0C" + x(at) + " " + mid * .7 + " " + x(row.track) + " " + mid * .3 + " " + x(row.track) + " " + mid} />`)}
      ${row.down && html`<line x1=${x(row.track)} x2=${x(row.track)} y1=${mid} y2="100%" />`}</svg>
    ${row.track >= 0 && html`<span class="at" style=${{ left: x(row.track) + "px", top: mid + "px" }}><${Badge} state=${state} /></span>`}</span>`;
}

// badgeOf is the shape of a step's state.
const badgeOf = (s) => s.state === "running" ? "running" : s.tone === "bad" || s.state === "fail" || s.state === "rejected" ? "bad" : s.part === "now" && s.tone === "warn" ? "waiting"
  : s.state === "skipped" || s.state === "dropped" ? "stopped" : s.part === "next" ? "queued" : "done";

// folded is a row for each step, and one for a stretch of those that finished well, under which they
// show once it is opened.
function folded(steps, opened) {
  const rows = [], well = (s) => s?.part === "done" && s.tone === "notice";
  for (let i = 0, n; i < steps.length; i += n) {
    n = 1;
    while (well(steps[i]) && well(steps[i + n])) n++;
    const some = steps.slice(i, i + n), each = some.map((s) => ({ key: s.id, needs: s.needs, step: s }));
    if (n === 1) rows.push(each[0]);
    else if (opened.has(some[0].id)) rows.push({ fold: some, open: true }, ...each);
    else rows.push({ key: some[0].id, needs: some.flatMap((s) => s.needs), fold: some });
  }
  return rows;
}

const Lines = ({ list }) => list.map((l) => html`<p class=${"clamp " + (l.warn ? "warn" : "muted")}>${l.text}</p>`);

// Agents are the agents of a task: what each does as munsu sees it, and under it what it last reported.
const Agents = ({ run }) => run.seats.map((s) => html`<div class="work-agent" key=${s.name}><button type="button" class="nav" onClick=${() => open(seatURL(run.id, s.name))} aria-label=${"Talk to " + s.name + " of " + nameOf(run) + ", " + s.label + (s.said && ", last reported: " + s.said)}>
    <${Mark} kind=${s.harness} state=${s.state} /><span class="agent-says"><span>${s.name} <span class="muted">${s.label}</span></span>${s.said && html`<span class="muted said" title=${s.said}>${s.said}</span>`}</span></button>
    <${IconBtn} icon="more" label=${"Actions of " + s.name + " of " + nameOf(run)} aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, s.name, seatItems(run, s))} /></div>`);

const Acts = ({ run }) => html`<${IconBtn} icon="more" label=${"Actions of " + nameOf(run)} aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, nameOf(run), taskItems(run))} />`;

// toldOf is what the steps of run r say themselves, which is not said again of a task.
const toldOf = (r) => new Set(r.steps.flatMap((s) => s.lines.map((l) => l.text)));
const taskOf = (s, live) => s.task && live.find((t) => t.id === s.task && t.live);

// asStands is step with what its live task says of it: a step whose agent ended still reads as running in
// the run, and waits on him. What another step says already waits there alone.
const asStands = (s, task, told) => s.part === "now" && s.tone !== "bad" && task?.needs.some((n) => !told.has(n)) ? { ...s, state: "needs you", tone: "warn" } : s;

// Progress is how far run r is, by the states its steps have on the board: what stands still first.
// Named, it stands apart from the board, and says whose it is and what the Now line would. sole is the
// line of a board's only run, whose name can give its room to what holds the run up.
function Progress({ run: r, live, named, sole }) {
  const told = toldOf(r), steps = r.steps.map((s) => asStands(s, taskOf(s, live), told)), ids = (is) => steps.filter(is).map((s) => s.id);
  const yours = ids((s) => badgeOf(s) === "waiting"), n = (is) => ids(is).length, state = (...all) => (s) => all.includes(s.state);
  const stuck = (list, what, tone) => list.length > 0 && html`<span class=${"stuck " + tone}>${list.length} ${what}: ${list[0]}${list.length > 1 && " and " + (list.length - 1) + " more"}</span>`;
  const says = named && (r.plan || r.state === "awaiting") && still(r);
  const counts = r.plan ? [plural(steps.length, "step")] : [n((s) => s.part === "done" && !state("skipped", "dropped")(s) && !r.failed.includes(s.id)) + " of " + steps.length + " done",
    ...[["running", n(state("running"))], ["blocked", n(state("blocked"))], ["skipped", n(state("skipped"))], ["dropped", n((s) => s.part === "done" && s.state === "dropped")]].filter(([, k]) => k).map(([what, k]) => k + " " + what)];
  const held = r.failed.length > 0 || yours.length > 0 || !!says;
  return html`<span class=${"progress" + (sole ? " sole" : "") + (held ? " held" : "")}>${named && html`<span class="name">${r.name}</span>`}${stuck(r.failed, "failed", "bad")}${stuck(yours, yours.length === 1 ? "needs you" : "need you", "warn")}${says && html`<span class="stuck">${says}</span>`}<span class="counts">${counts.map((c, i) => [i > 0 && " · ", html`<span>${c}</span>`])}</span></span>`;
}

function Step({ step: s, task, told }) {
  const chip = s.part === "now" || s.tone === "bad" || s.tone === "warn";
  return html`<div class="work-step"><b>${s.id}</b><span class="side">${chip ? html`<${Chip} tone=${RUN_TONE[s.tone] || "quiet"}>${s.state}<//>` : html`<span class="muted state">${s.state}</span>`}${task && html`<${Acts} run=${task} />`}</span></div>
    ${s.after && html`<p class=${s.part === "next" ? "muted clamp" : "sr"}>${s.after}</p>`}
    <${Lines} list=${s.lines} />
    ${task && html`<${Lines} list=${task.needs.filter((n) => !told.has(n)).map((text) => ({ text, warn: true }))} /><${Agents} run=${task} />`}`;
}

// still is what the Now line says while no step runs.
const still = (r) => r.plan ? (r.state === "waiting" ? "waits for your approval" : "approved, your agent starts it") : { awaiting: "the result waits for your approval", failed: "stopped by a failure" }[r.state] || "nothing runs yet";

function Run({ run: r, live, show }) {
  const [opened, setOpened] = useState(() => new Set()), coarse = useMedia(media.touch);
  const fold = (id) => setOpened((was) => { const now = new Set(was); if (!now.delete(id)) now.add(id); return now; });
  const told = toldOf(r), part = (p) => folded(r.steps.filter((s) => s.part === p), opened);
  const now = part("now"), next = part("next"), rows = [...part("done"), { line: "Now", says: !now.length && still(r) }, ...now, ...(next.length ? [{ line: "To come" }] : []), ...next];
  // A step in a folded row stands where that row does.
  const at = new Map(rows.flatMap((row) => row.fold && !row.open ? row.fold.map((s) => [s.id, row.key]) : []));
  const { rows: tracks, width } = tracksOf(rows.map((row) => ({ key: row.key, needs: (row.needs || []).map((n) => at.get(n) || n).filter((n) => n !== row.key) })));
  const pitch = Math.min(PITCH, MOST / width), room = pitch * (width - 1) + PITCH;
  return html`<section class="work-run" aria-label=${(r.plan ? "Plan " : "Run ") + r.name}>
    <button type="button" class="nav" onClick=${() => r.plan ? show("plan " + r.plan) : open("/workflows/" + encodeURIComponent(r.id))} title=${r.name}><${Icon} name="flow" /><b class="name">${r.name}</b><${Chip} tone=${RUN_TONE[r.tone] || (r.plan ? "warn" : "quiet")}>${r.plan ? "plan" : r.state === "awaiting" ? "needs you" : r.state}<//></button>
    <${Progress} run=${r} live=${live} />
    <ol role="list" aria-label=${"Steps of " + r.name}>${rows.map((row, i) => {
      const task = row.step && taskOf(row.step, live), s = row.step && asStands(row.step, task, told), mid = coarse && (task || row.fold) ? 22 : 15;
      return html`<li key=${row.line || (row.fold ? "fold " + row.fold[0].id : row.key)} class=${row.line ? "now-line" : ""} data-step=${s?.id} data-part=${s?.part} style=${{ paddingLeft: room + 10 + "px", "--mid": mid + "px" }}>
        <${Tracks} row=${tracks[i]} width=${room} pitch=${pitch} mid=${mid} state=${s ? badgeOf(s) : "done"} />
        ${row.line ? html`<p><b>${row.line}</b>${row.says && html`<span class="muted">${row.says}</span>`}</p>`
          : row.fold ? html`<button type="button" class="nav fold" aria-expanded=${String(!!row.open)} onClick=${() => fold(row.fold[0].id)}><${Icon} name=${row.open ? "down" : "chev"} /><span>${plural(row.fold.length, "step")} finished</span></button>`
          : html`<${Step} step=${s} task=${task} told=${told} />`}</li>`; })}</ol></section>`;
}

// Needs is what waits on the Human first: the questions of the agent, and the plans and results, whose
// cards have what his yes is for. A question is both a card, answered here as in the chat, and a row
// that leads to it there: the stylesheet shows the one that fits the layout. The rest that waits says so
// in its place.
function Needs({ work, asks, give, busy, show }) {
  const go = (id, icon, what, name, kind = "") => html`<button type="button" class=${"nav " + kind} key=${id} onClick=${() => show(id)} title=${name}><${Icon} name=${icon} /><b class="name">${name}</b><span class="muted">${what}</span></button>`;
  const plans = (work?.plans || []).filter((p) => p.state === "waiting"), results = (work?.results || []).filter((r) => !r.approved);
  return (asks.length > 0 || plans.length > 0 || results.length > 0) && html`<section class="work-needs" aria-label="Needs you"><p class="side-label">Needs you</p>
    ${asks.map((d) => [html`<${Ask} key=${d.id} d=${d} give=${give} busy=${busy} />`, go("ask " + d.id, "alert", "answer the question", d.title || "The agent asks you", "ask-row")])}
    ${plans.map((p) => go("plan " + p.digest, "flow", "approve the plan", p.goal))}
    ${results.map((r) => go("result " + r.run, "branch", "approve the result", r.name))}</section>`;
}

// LINES is how many runs the folded board has a line for, those that go on first.
const LINES = 3;

// Board is the runs of a chat that are not over, its plans that have none yet and its live tasks. It
// folds, and is not there while the agent has started nothing. needs is how much waits on him, asks the
// questions of the agent among it, which give answers. show brings a card of the chat into view.
export function Board({ chat, work, asks, needs, give, busy, show, hidden }) {
  const wide = useMedia(media.dock), [chosen, choose] = useState(null), went = useRef(false);
  const live = (ws.tree?.runs || []).filter((r) => r.chat === chat), all = work?.runs || [], runs = all.filter((r) => r.state !== "done");
  const ofRun = new Set(all.flatMap((r) => r.steps.map((s) => s.task))), alone = live.filter((r) => !ofRun.has(r.id)), plans = runs.filter((r) => r.plan).length;
  if (!runs.length && !alone.length && !work?.note) return null;
  const failed = runs.filter((r) => r.state === "failed").length;
  // An old failure opens no board, and one he sees happen closes none.
  went.current ||= failed < runs.length || alone.length > 0;
  const shown = chosen ?? (wide && went.current), lines = [...runs.filter((r) => r.state !== "failed"), ...runs.filter((r) => r.state === "failed")];
  return html`<aside class=${"work-view" + (shown ? " open" : "")} aria-label="Work of this chat" hidden=${hidden}>
    <button type="button" class="nav work-head" aria-expanded=${String(shown)} onClick=${() => choose(!shown)}><${Icon} name=${shown ? "down" : "chev"} /><b>Work</b><span class="muted">${[[plans, "plan"], [runs.length - plans, "run"], [alone.length, "task"]].filter(([n]) => n).map(([n, what]) => plural(n, what)).join(", ")}</span>${needs > 0 && html`<${Chip} tone="warn">${needs + (needs === 1 ? " needs you" : " need you")}<//>`}${!shown && html`${lines.slice(0, LINES).map((r) => html`<${Progress} key=${r.id} run=${r} live=${live} named sole=${lines.length === 1} />`)}${lines.length > LINES && html`<span class="progress">and ${lines.length - LINES} more</span>`}`}</button>
    ${shown && html`<div class="work-list">${needs > 0 && html`<${Needs} work=${work} asks=${asks} give=${give} busy=${busy} show=${show} />`}${work?.note && html`<p class="warn">${work.note}</p>`}
      ${runs.map((r) => html`<${Run} key=${r.id} run=${r} live=${live} show=${show} />`)}
      ${alone.map((r) => html`<section class="work-run" key=${r.id} aria-label=${"Task " + nameOf(r)}><div class="work-step"><button type="button" class="nav" onClick=${() => open(taskURL(r.id))}><${Mark} kind="task" state=${taskState(r)} /><b class="name">${nameOf(r)}</b><span class="muted">${r.queued ? "queued" : r.title}</span></button><${Acts} run=${r} /></div>
        <${Lines} list=${r.needs.map((text) => ({ text, warn: true }))} /><${Agents} run=${r} /></section>`)}</div>`}
  </aside>`;
}
