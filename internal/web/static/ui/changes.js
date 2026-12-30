// The Changes panel and a file's diff. Everything shown is of one run and one sha: the panel keeps
// the sha it first showed until the person picks or opens another, so a new hand-in never changes what an
// Approve button or a file row is about.
import { html, api, useState, useEffect, useLayoutEffect, useRef, handinURL } from "./lib.js";
import { Btn, IconBtn, Icon, Chip, Empty, Outcome, ask, openDialog, RUN_TONE } from "./kit.js";

const REFRESH = 10000;
const short = (sha) => (sha || "").slice(0, 7);
const enc = encodeURIComponent;

// stepKey is 1 for j, -1 for k and 0 for any other key, a chord, or one typed into a field.
function stepKey(e) {
  if (e.ctrlKey || e.metaKey || e.altKey || e.target.closest("input, textarea, select")) return 0;
  return e.key === "j" ? 1 : e.key === "k" ? -1 : 0;
}

// after is the file by places on from path among those that open, none with fewer than two.
function after(files, path, by) {
  const open = files.filter((f) => !f.unopened), at = open.findIndex((f) => f.path === path);
  return at < 0 || open.length < 2 ? null : open[(at + by + open.length) % open.length];
}
const taskPath = (id) => "/tasks/" + enc(id);
const TONE = { PASS: "ok", FAIL: "bad", STALLED: "warn", open: "run" };
const tone = (v) => TONE[v] || "quiet";
const CHECKS = { none: "none required", passed: "passed", failed: "failed", missing: "not run", stale: "out of date", unreadable: "unreadable", unknown: "unknown" };

// useRead is path's answer while visible: it reads again when path or when changes, and every
// period while the document shows. A read the path no longer asks for is dropped.
function useRead(path, visible, when = "", period = 0) {
  const [got, set] = useState(null);
  const [turn, setTurn] = useState(0);
  useEffect(() => {
    if (!visible || !path) return;
    const stop = new AbortController();
    let busy = false;
    const read = async () => {
      if (busy) return;
      busy = true;
      const res = await api(path, { signal: stop.signal });
      busy = false;
      if (stop.signal.aborted) return;
      // A failed refresh keeps what a good read of the same path showed.
      set((was) => !res.ok && res.status !== 404 && res.status !== 409 && was?.path === path && was.body
        ? { path, body: was.body, error: res.data } : { path, body: res.ok ? res.data : null, error: res.ok ? null : res.data });
    };
    read();
    const timer = period ? setInterval(() => document.hidden || read(), period) : 0;
    return () => {
      stop.abort();
      clearInterval(timer);
    };
  }, [path, visible, when, turn]);
  const mine = got?.path === path ? got : null;
  return { body: mine?.body, error: mine?.error, again: () => setTurn((n) => n + 1) };
}

function changesPath(run, sha) {
  return taskPath(run.id) + "/changes?uuid=" + enc(run.uuid) + (sha ? "&sha=" + enc(sha) : "");
}

// Changes is the content of the right panel, or of its sheet: { run, sha, asked, visible, open, close,
// narrow }. asked counts the hand-in addresses the person opened; each one shows its sha.
export function Changes(props) {
  return html`<${Panel} key=${props.run.uuid} ...${props} />`;
}

function Panel({ run, sha, asked, visible, open, close, narrow }) {
  const [pin, setPin] = useState(sha || "");
  const [tab, setTab] = useState("changes");
  const [answer, setAnswer] = useState(null);
  const [busy, setBusy] = useState(false);
  // Only a new request moves the pin: the sha prop also follows the latest hand-in, and it does
  // not change when the same address is opened again.
  const seen = useRef(asked);
  useEffect(() => {
    if (asked === seen.current) return;
    seen.current = asked;
    setAnswer(null);
    setPin(sha || "");
  }, [asked]);
  const moved = [run.sha, run.lane, run.state, run.seats.map((s) => s.state).join()].join(" ");
  const { body, error, again } = useRead(changesPath(run, pin), visible, moved, REFRESH);
  useEffect(() => {
    if (!pin && body?.sha) setPin(body.sha);
  }, [pin, body?.sha]);
  // Until the pinned read arrives, the unpinned one that named the sha stays on screen.
  const last = useRef(null);
  if (body && (!pin || body.sha === pin)) last.current = body;
  if (error && !body) last.current = null;
  const b = last.current && (!pin || last.current.sha === pin) ? last.current : null;
  const pick = (to) => {
    setAnswer(null);
    setPin(to);
  };

  if (!b) {
    if (error) return html`<${Outcome} data=${error} />${pin && html`<${Btn} kind="sm" onClick=${() => pick("")}>Show the latest hand-in<//>`}`;
    return html`<p class="muted" role="status">Reading the changes…</p>`;
  }

  // act posts one of the task's actions and shows its answer, then reads again.
  const act = async (path, form) => {
    setBusy(true);
    const res = await api(path, { method: "POST", form });
    setBusy(false);
    // A decision's answer is a question, asked in a dialog.
    setAnswer(res.data?.decide ? null : res.data);
    again();
    return res;
  };

  const decide = async (d, approve) => {
    const step = "/workflows/" + enc(d.run) + "/steps/" + enc(d.step);
    const res = await act(step + "/decide", { decision: approve ? "approve" : "reject", task: run.id, sha: d.sha, revision: d.revision });
    const c = res.data?.decide;
    if (!res.ok || !c) return;
    const sure = await ask({ title: c.verb + " " + short(c.sha) + "?", text: c.verb + " the hand-in " + c.sha + " of " + run.id + " as step " + c.step + ". Confirm until " + c.until + "; a new hand-in, attempt or decision since refuses it.", ok: "Confirm: " + c.verb + " " + short(c.sha), danger: !approve });
    if (sure) await act(step + "/confirm", { request: c.request });
  };

  const newer = b.latest && b.sha !== b.latest;
  const add = b.files.reduce((n, f) => n + Math.max(f.add, 0), 0), del = b.files.reduce((n, f) => n + Math.max(f.del, 0), 0);
  // The latest round on the hand-in shown, when it failed: said where the files are read.
  const failed = b.rounds.filter((r) => r.sha === b.sha).slice(-1).find((r) => r.outcome === "FAIL");
  const show = (f) => {
    if (narrow) close();
    open(handinURL(run.id, b.sha, { uuid: run.uuid, file: f.path }), "beside");
  };
  // The address is the tab on screen: the file of this hand-in it shows is the one marked here.
  const at = new URL(location.href), here = at.pathname === new URL(handinURL(run.id, b.sha), at).pathname ? at.searchParams.get("file") : null;

  // Focus stays on the list after a file is opened from it, so j and k step the diff from here too.
  const keys = (e) => {
    const by = stepKey(e), to = by && here && after(b.files, here, by);
    if (!to) return;
    e.preventDefault();
    open(handinURL(run.id, b.sha, { uuid: run.uuid, file: to.path }));
  };

  return html`<div class="changes" onKeyDown=${keys}>
    <div class="seg p-tabs" role="group" aria-label="Panel">
      ${[["changes", "Changes"], ["review", "Review"]].map(([k, label]) => html`<button type="button" aria-pressed=${String(tab === k)} onClick=${() => setTab(k)}>${label}${k === "changes" && b.sha ? html`<span class="count plain">${b.files.length}</span>` : null}${k === "review" && failed ? html`<${Chip} tone="bad">FAIL<//>` : null}</button>`)}
    </div>
    <div class="p-card">
      <div class="p-head"><b title=${run.id}>${run.name || run.id}</b>${!b.live && run.title !== "Stopped" && html`<${Chip}>stopped<//>`}<span class="spacer"></span><${Chip} tone=${RUN_TONE[run.tone] || "quiet"}>${run.title || run.state}<//></div>
      <p class="muted">${run.project}</p>
      ${b.sha && html`<p class="muted">Hand-in <code title=${b.sha}>${short(b.sha)}</code> on <code title=${b.base}>${short(b.base)}</code>${b.sha === b.latest ? " · latest" : ""}</p>`}
      ${b.shas.length > 1 && html`<label class="pick">Showing
        <select value=${b.sha} onChange=${(e) => pick(e.target.value)}>
          ${b.shas.map((s) => html`<option value=${s.sha}>${short(s.sha)}${s.sha === b.latest ? " · latest" : ""}${s.round ? " · round " + s.round + " " + s.outcome : ""}</option>`)}
        </select></label>`}
    </div>
    ${error && html`<${Outcome} data=${error} />`}
    ${b.blocked && html`<p class="need" role="status"><${Icon} name="alert" /><span>Hand-in <code title=${b.blocked.sha}>${short(b.blocked.sha)}</code> is blocked by required checks: ${b.blocked.checks.join(", ")}. It is not taken, so it has no diff here.</span></p>`}
    ${newer && html`<p class="need" role="status"><${Icon} name="alert" /><span>A newer hand-in, <code>${short(b.latest)}</code>, is in.</span><${Btn} kind="sm" onClick=${() => pick(b.latest)}>Show it<//></p>`}
    ${b.uncommitted.map((u) => html`<p class="need" key=${u.seat}><${Icon} name="alert" /><span>${u.error ? (u.seat || "A tree") + ": uncommitted work cannot be read: " + u.error : u.seat + " has " + u.count + " uncommitted " + (u.count === 1 ? "file. It is" : "files. They are") + " not part of this hand-in."}</span></p>`)}
    ${b.decisions.map((d) => html`<section class="card warn-edge" aria-label="Approval" key=${d.run + d.step}>
      <div class="card-head"><b>Approval</b></div>
      <p class="prose">Step <b>${d.step}</b> of <button type="button" class="linkish" onClick=${() => open("/workflows/" + enc(d.run), "beside")}>its workflow run</button> awaits your decision on <code title=${d.sha}>${short(d.sha)}</code>: read its diff and checks, then approve or reject it.</p>
      <div class="two"><${Btn} kind="primary" busy=${busy} onClick=${() => decide(d, true)}>Approve ${short(d.sha)}<//><${Btn} kind="danger" busy=${busy} onClick=${() => decide(d, false)}>Reject ${short(d.sha)}<//></div>
    </section>`)}
    ${b.notes.map((n) => html`<p class="need" key=${n}><${Icon} name="alert" /><span>${n}</span></p>`)}
    <${Outcome} data=${answer} take />
    ${tab === "changes" && failed && html`<p class="need" role="status"><${Icon} name="alert" /><span>Round ${failed.n} failed this hand-in.</span><${Btn} kind="sm" onClick=${() => setTab("review")}>Read the review<//></p>`}
    ${tab === "changes" ? html`
      ${!b.sha ? b.blocked ? null : html`<${Empty} title="No hand-in yet"><p>Changes show here once a seat hands in a commit. Uncommitted work is not handed in.</p><//>` : html`
        <p class="sum">${b.files.length} ${b.files.length === 1 ? "file" : "files"}<span class="add">+${add}</span><span class="del">−${del}</span></p>
        ${b.filesCut && html`<p class="need"><${Icon} name="alert" /><span>${b.filesCut}</span></p>`}
        <ul class="files">${b.files.map((f) => html`<li key=${f.path}><${FileRow} f=${f} on=${f.path === here} onOpen=${() => show(f)} /></li>`)}</ul>`}
    ` : html`<${Review} run=${run} b=${b} busy=${busy} act=${act} pick=${pick} />`}
  </div>`;
}

function Counts({ f }) {
  if (f.binary) return html`<${Chip}>binary<//>`;
  if (f.add < 0) return html`<${Chip}>not counted<//>`;
  return html`<span class="add">+${f.add}</span><span class="del">−${f.del}</span>`;
}

function FileRow({ f, on, onOpen }) {
  const cut = f.path.lastIndexOf("/");
  const sub = [f.status !== "modified" && f.status, cut > 0 && f.path.slice(0, cut), f.old && "from " + f.old, f.unopened].filter(Boolean).join(" · ");
  return html`<button type="button" class=${on ? "file sel" : "file"} aria-current=${on ? "true" : null} disabled=${!!f.unopened} title=${f.path} onClick=${onOpen}>
    <${Icon} name="file" /><span class="fname">${f.path.slice(cut + 1)}<small>${sub}</small></span><${Counts} f=${f} />
  </button>`;
}

function Review({ run, b, busy, act, pick }) {
  const c = b.checks, e = b.evidence;
  const dismiss = (round, v) => openDialog("Dismiss the FAIL of " + v.seat, (close) => html`<form class="form" onSubmit=${(ev) => {
    ev.preventDefault();
    const f = new FormData(ev.target);
    close();
    act(taskPath(run.id) + "/dismiss", { uuid: run.uuid, seat: v.seat, sha: round.sha, finding: f.get("finding"), reason: f.get("reason") });
  }}>
    <p>Round ${round.n} on <code>${short(round.sha)}</code>.</p>
    <label>Why the FAIL does not hold<textarea name="reason" required rows="3" data-autofocus></textarea></label>
    <label>Finding (optional)<input name="finding" autocomplete="off" autocapitalize="off" spellcheck=${false} /></label>
    <div class="actions"><${Btn} kind="ghost" onClick=${close}>Cancel<//><button type="submit" class="btn danger">Dismiss FAIL</button></div>
  </form>`, { cls: "small-dlg" });

  return html`
    ${b.next && html`<p class="p-card">${b.next}</p>`}
    ${c && html`<section class="p-card" aria-label="Required checks">
      <div class="p-head"><b>Required checks</b><${Chip} tone=${c.state === "passed" ? "ok" : c.state === "failed" ? "bad" : "quiet"}>${CHECKS[c.state] || c.state}<//></div>
      ${c.note && html`<p class="warn">${c.note}</p>`}
      ${c.at && html`<p class="muted">Last recorded: ${c.passed ? "passed" : "failed"}, ${c.at}${c.state === "passed" || c.state === "failed" ? "" : "; not counted by the review gate"}</p>`}
      ${!c.results.length && !c.at && !c.note && html`<p class="muted">No checks recorded for this sha.</p>`}
      ${c.results.map((r) => html`<details class="check" key=${r.name}>
        <summary><span class=${r.ok ? "ok" : "bad"}><${Icon} name=${r.ok ? "check" : "close"} /></span><b>${r.name}</b><span class="muted">${r.ok ? "ok" : "failed"}, exit ${r.exit}</span></summary>
        <code class="cmd">${r.command}</code>
        ${r.tailNote && html`<p class="muted">${r.tailNote}</p>`}
        ${r.tail && html`<pre tabindex="0">${r.tail}</pre>`}
      </details>`)}
    </section>`}
    <section class="p-card" aria-label="Review rounds">
      <b>Review</b>
      ${!b.rounds.length && html`<p class="muted">No review round yet.</p>`}
      ${b.rounds.map((r) => html`<div key=${r.n}>
        <p class="round">Round ${r.n} <${Chip} tone=${tone(r.outcome)}>${r.outcome}<//> ${r.sha === b.sha ? html`<span class="muted">this hand-in</span>` : html`<button type="button" class="linkish" onClick=${() => pick(r.sha)}>on ${short(r.sha)}</button>`}</p>
        ${r.verdicts.map((v) => html`<div class="verdict" key=${v.seat}>
          <p><b>${v.seat}</b> ${v.verdict}${v.dismissed ? " · dismissed" : ""}</p>
          ${v.text && html`<p class="muted">${v.text}</p>`}
          ${v.unreadable && html`<p class="warn">${v.unreadable}</p>`}
          ${v.dismissed && html`<p class="muted">Dismissed: ${v.dismissed}</p>`}
          ${v.dismissable && html`<${Btn} kind="sm danger" busy=${busy} onClick=${() => dismiss(r, v)}>Dismiss FAIL…<//>`}
        </div>`)}
      </div>`)}
      ${b.live && html`<div class="card-actions"><${Btn} kind="sm" busy=${busy} onClick=${() => act(taskPath(run.id) + "/review", { uuid: run.uuid })}>Open a review round<//><span class="muted">reviews the task's current commit, which may be newer than the hand-in shown</span></div>`}
    </section>
    ${e && html`<${Evidence} e=${e} />`}
  `;
}

function Evidence({ e }) {
  return html`<section class="p-card" aria-label="Evidence">
    <b>Evidence</b>
    <p class="muted">Run ${e.uuid}. Report only, not approval. Follow-up compares the latest round; labels do not change votes.</p>
    ${(e.deliveries || []).map((d) => html`<p>Delivery ${d.plugin}: ${d.status} · complete=${String(d.complete)} · uncertain=${String(d.uncertain)} · in flight=${String(d.in_flight)}</p>`)}
    ${(e.partial || []).map((p) => html`<p class="warn">Partial: ${p}</p>`)}
    ${(e.reviews || []).map((r) => html`<div class="verdict" key=${r.seat}>
      <p><b>${r.seat}</b> ${r.verdict}${r.dismissed ? " · dismissed" : ""}</p>
      ${(r.findings || []).map((f) => html`<p><code>${f.key}</code> ${f.state} · first seen in round ${f.since}${f.follow_up ? " · follow-up round " + f.follow_up + " (" + f.follow_up_sha + ")" : ""} · ${f.blocking ? "blocking" : "nonblocking"} ${f.path && html`<code>${f.path}:${f.line}</code>`} ${f.text}</p>`)}
    </div>`)}
  </section>`;
}

// The patch's own header lines repeat what the view's head says; a mode change does not.
const headerLine = /^(diff --git |index |--- |\+\+\+ |similarity |rename |copy |new file|deleted file|Binary files )/;

function Line({ l }) {
  if (l.k === "hunk" || l.k === "meta") return html`<div class="hunk">${l.t}</div>`;
  const cls = l.k === "add" ? "ln a" : l.k === "del" ? "ln d" : "ln";
  return html`<div class=${cls}><span class="no" aria-hidden="true">${l.k === "del" ? l.o : l.n}</span><span class="sign">${l.k === "add" ? "+" : l.k === "del" ? "−" : " "}</span>${l.t}</div>`;
}

// Diff is one file of a hand-in: { run, sha, file, visible, open }.
export function Diff(props) {
  // Keyed by the hand-in, not the file, so the list the next and previous files come from stays.
  return html`<${FileDiff} key=${props.run.uuid + " " + props.sha} ...${props} />`;
}

function FileDiff({ run, sha, file, visible, front, open }) {
  const list = useRead(changesPath(run, sha), visible).body;
  const { body: d, error } = useRead(taskPath(run.id) + "/changes/file?uuid=" + enc(run.uuid) + "&sha=" + enc(sha) + "&path=" + enc(file), visible);
  // A hidden view keeps the lines it read.
  const kept = useRef(null);
  if (d) kept.current = { file, d };
  const shown = d || (!error && kept.current?.file === file ? kept.current.d : null);
  const box = useRef(null);
  useLayoutEffect(() => {
    if (visible && front && !document.activeElement?.closest("input, textarea, select")) box.current?.focus({ preventScroll: true });
  }, []);
  useLayoutEffect(() => {
    if (box.current) box.current.scrollTop = 0;
  }, [file]);
  const files = list?.files || [], steps = !!after(files, file, 1);
  const go = (by) => {
    const to = after(files, file, by);
    if (to) open(handinURL(run.id, sha, { uuid: run.uuid, file: to.path }));
  };
  const keys = (e) => {
    const by = stepKey(e);
    if (!by) return;
    e.preventDefault();
    go(by);
  };
  const lines = shown ? shown.lines.filter((l) => l.k !== "meta" || !headerLine.test(l.t)) : [];
  return html`<div class="view" onKeyDown=${keys}>
    <div class="view-head">
      <code class="path whole" title=${file}>${file}</code>
      ${shown && html`<${Counts} f=${shown.file} />`}
      <span class="spacer"></span>
      <span class="meta">${shown ? short(shown.base) + ".." : ""}${short(sha)}</span>
      <${IconBtn} icon="back" label="Previous file (k)" disabled=${!steps} onClick=${() => go(-1)} />
      <${IconBtn} icon="chev" label="Next file (j)" disabled=${!steps} onClick=${() => go(1)} />
    </div>
    <div class="body diff" tabindex="0" aria-label=${"Diff of " + file} ref=${box}>
      ${error && html`<${Outcome} data=${error} />`}
      ${!shown && !error && html`<p class="muted" role="status">Reading the diff…</p>`}
      ${shown && html`
        ${shown.file.old && html`<p class="note">${shown.file.status} from <code>${shown.file.old}</code></p>`}
        ${shown.cut && html`<p class="note warn">Cut: ${shown.cut}</p>`}
        ${shown.file.binary ? html`<p class="note">A binary file (${shown.file.status}): there is no text to show.</p>`
          : !lines.length ? html`<p class="note">No line changed (${shown.file.status}).</p>`
          : html`<div class="code">${lines.map((l, i) => html`<${Line} key=${i} l=${l} />`)}</div>`}`}
    </div>
  </div>`;
}

// HandinCard and VerdictCard are a conversation's cards for card, as task.HandInCards gives it.
// onOpen(sha) shows that hand-in; neither offers a decision.
export function HandinCard({ card, onOpen }) {
  return html`<div class="card">
    <div class="card-head"><${Icon} name="branch" /><b>Handed in <code title=${card.sha}>${short(card.sha)}</code></b></div>
    <div class="card-actions"><${Btn} kind="sm" onClick=${() => onOpen(card.sha)}>View changes<//></div>
  </div>`;
}

export function VerdictCard({ card, onOpen }) {
  const bad = card.verdict === "FAIL" && !card.dismissed;
  return html`<div class=${"card " + (bad ? "bad-edge" : card.verdict === "PASS" ? "ok-edge" : "")}>
    <div class="card-head"><b>Review by ${card.seat}</b><${Chip} tone=${bad ? "bad" : tone(card.verdict)}>${card.verdict || "no verdict"}<//>${card.dismissed && html`<${Chip}>dismissed<//>`}<span class="muted">round ${card.round} on <code title=${card.sha}>${short(card.sha)}</code></span></div>
    ${card.summary && html`<p class="summary">${card.summary}</p>`}
    <div class="card-actions"><${Btn} kind="sm ghost" onClick=${() => onOpen(card.sha)}>View changes<//></div>
  </div>`;
}
