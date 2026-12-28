// The chat with the Human's own lead agent, which munsu serve runs with no terminal: the
// conversation from its session, what it does right now, the questions it asks, and the box he
// writes in. Every text arrives redacted and is drawn as text.
import { html, api, principal, store, useChannel, useEffect, useLayoutEffect, useMedia, useRef, useState } from "./lib.js";
import { Btn, Chip, Empty, Icon, IconBtn, Mark, Outcome, openDialog, openMenu, toast } from "./kit.js";
import { Talk } from "./conversation.js";
import { readDraft, writeDraft } from "./drafts.js";
import { Markdown } from "./markdown.js";
import { NoProject } from "./shell-dialogs.js";
import { Board } from "./board.js";
import { Canvas, diagramURL, useKept } from "./canvas.js";
import { Answer, Ask, PlanCard, ResultCard, cardsOf } from "./work.js";
import { NEW_CHAT, change, chatURL, is, open, toHub, ws } from "./shell-state.js";

const urlOf = (id, verb) => "/ui/chats/" + encodeURIComponent(id) + "/" + verb;
const chatName = (c) => c.title || "New chat";
export { chatName };

// markOf is a chat's badge: what waits on the Human first.
export const markOf = (c) => c.closed ? "stopped" : c.asks || c.needs ? "waiting" : c.turn === "running" ? "running" : c.failed || c.turn === "failed" || c.turn === "cut" ? "bad" : "idle";
export const saysOf = (c) => c.closed ? "closed" : c.asks ? "asks you" : c.needs ? "needs you" : { running: "working", failed: "failed", cut: "was cut off" }[c.turn] || (c.failed ? "failed" : c.turn === "stopped" ? "stopped" : "idle");

// lost is what a send with no answer says: it may have gone.
const lost = (res) => res.status === 0 ? { ...res.data, why: "The message may have gone.", step: "check that munsu serve runs, and look at the chat before sending it again" } : { kind: "refused", failed: res.status === 502, ...res.data };
// firsts is what came of the first message of a chat, by its id, until its page tells it.
const firsts = new Map();
// refused is an agent that runs and took no message.
const refused = (st) => st.on && st.err, NOT_TAKEN = "The agent did not take the message";

// Box is where he writes: Enter sends, and on a touch keyboard breaks the line.
function Box({ label, placeholder, text, set, send, busy, focus, children }) {
  const coarse = useMedia("(pointer: coarse)"), ref = useRef(null);
  useEffect(() => { if (focus && !coarse) ref.current.focus(); }, []);
  const keys = (e) => {
    // Safari gives the Enter that ends a composition as key code 229, not as composing.
    if (e.isComposing || e.keyCode === 229) return;
    if (e.key === "Enter" && !e.shiftKey && (!coarse || e.metaKey || e.ctrlKey)) { e.preventDefault(); send(); }
  };
  return html`<form class="composer column" onSubmit=${(e) => { e.preventDefault(); send(); }}><div class="box">
    <textarea ref=${ref} rows="1" value=${text} aria-label=${label} placeholder=${placeholder} onInput=${(e) => set(e.target.value)} onKeyDown=${keys}></textarea>
    <div class="composer-row">${children}<button type="submit" class="send" aria-label="Send" title="Send" disabled=${busy || !text.trim()}><${Icon} name="send" /></button></div>
  </div></form>`;
}

// doing is what the agent does now, in words.
const doing = (st) => st.dialogs.length ? "Waiting for your answer" : st.doing ? st.doing : st.tools.length ? "Running " + st.tools.at(-1) : st.text ? "Writing a reply" : st.thinking ? "Thinking" : st.busy ? "Working"
  : st.closed ? "Closed" : refused(st) ? NOT_TAKEN : st.err || st.turn === "failed" || st.turn === "cut" ? "Stopped by a failure" : st.turn ? "Done, waiting for you" : "Ready for your first message";

// Status is that line, which opens to the details behind it. needs is how much waits on the Human, the
// agent's questions among it, and going whether work it started goes on.
function Status({ st, needs, going }) {
  const waits = st.steer.length + st.queued.length, mine = needs > 0 && (!st.busy || st.dialogs.length > 0), tone = mine ? "warn" : st.busy ? "run" : st.err || st.turn === "failed" || st.turn === "cut" ? "bad" : "quiet";
  const rows = [["Project", st.project], ["Works in", st.dir], ["Harness", st.harness], ["Model", st.model || "chosen by " + st.harness], ["Process", st.on ? "runs" : "starts with your next message"], ["Runs now", st.tools.join("\n")], ["Waiting messages", waits ? String(waits) : ""]];
  return html`<details class="doing"><summary><${Icon} name="chev" /><span class=${"led " + tone + (st.busy ? " live" : "")}></span><span role="status">${mine && !(needs === 1 && st.dialogs.length) ? (needs === 1 ? "1 thing waits on you" : needs + " things wait on you") : going && !st.busy && st.turn === "done" && !st.err ? "Done for now, its work goes on" : doing(st)}</span></summary>
    <dl class="kv">${rows.filter(([, v]) => v).map(([k, v]) => html`<div><dt>${k}</dt><dd>${v}</dd></div>`)}</dl></details>`;
}

const Waits = ({ title, list, yours, children }) => list.length > 0 && html`<div class="waits" role="group" aria-label=${title}><p class="muted">${title}</p>${list.map((t) => yours({ type: "user", text: t }, true) || html`<div class="msg you waiting"><${Markdown} text=${t} /></div>`)}${children}</div>`;

function Now({ st, back, yours, give, busy }) {
  const failed = !st.busy && !refused(st) && (st.turn === "failed" || st.turn === "cut");
  return html`
    ${st.untrusted && html`<div class="refusal"><p><b>This project's own agent settings are left out</b></p><p>${st.harness} does not trust ${st.project} yet.</p><p><b>Next step: </b>start ${st.harness} once in the project in a terminal and trust it there.</p></div>`}
    ${st.taken && (st.taken.type === "munsu" ? html`<p class="muted mark-line">${st.taken.text}</p>` : yours(st.taken) || html`<div class="msg you"><${Markdown} text=${st.taken.text} /></div>`)}
    ${st.text && html`<div class="msg writing"><${Markdown} text=${st.text} /></div>`}
    ${st.dialogs.map((d) => html`<div key=${d.id} data-at=${"ask " + d.id}><${Ask} d=${d} give=${give} busy=${busy} /></div>`)}
    ${failed && html`<div class="refusal" role="alert"><p><b>${st.turn === "cut" ? "The turn was cut off" : "The turn failed"}</b></p><p>${st.err?.why || st.why}</p><p><b>Next step: </b>${st.turn === "cut" ? "send a message, and the agent goes on in the same conversation" : "send your message again, or check the agent's login and model in a terminal"}</p></div>`}
    ${!st.busy && st.turn === "stopped" && html`<p class="muted mark-line">You stopped this turn.</p>`}
    ${st.err && !failed && html`<div class="refusal" role="alert"><p><b>${refused(st) ? NOT_TAKEN : "The agent does not run"}</b></p><p>${st.err.why}</p><p><b>Next step: </b>${st.err.step}</p></div>`}
    ${st.notes.map((n) => html`<p class=${"mark-line " + (n.warn ? "warn" : "muted")}>${n.text}</p>`)}
    <${Waits} title="Goes in at the agent's next step" list=${st.steer} yours=${yours} />
    <${Waits} title="Waits for this turn to end" list=${st.queued} yours=${yours} />
    <${Waits} title="Never reached the agent" list=${st.left} yours=${yours}><div class="card-actions"><${Btn} kind="sm" onClick=${() => back(st.left)}>Put back in the box<//></div><//>`;
}

// Chat is one chat: { id, visible, onDirty }, onDirty told whether its canvas has unsaved changes.
export function Chat({ id, visible, onDirty }) {
  const [now, setNow] = useState(null), [over, setOver] = useState([]), [text, setText] = useState(() => readDraft(principal, id, "chat"));
  const [work, setWork] = useState(null), [canvas, keep] = useKept(id), drawn = useRef(false), project = useRef(""), pick = useRef(null);
  // Once drawn the canvas stays, as an edit on it lives only there.
  drawn.current ||= !!canvas.shown;
  if (now) project.current = now.project;
  // A question that is over goes at once, before the agent's state comes without it.
  const st = now && { ...now, dialogs: now.dialogs.filter((d) => !over.includes(d.id)) };
  useChannel(visible ? { kind: "work", task: id } : null, { work: setWork, refused: () => setWork(null), end: () => setWork(null) });
  const [steer, setSteer] = useState(false), [busy, setBusy] = useState(false), [said, say] = useState(() => firsts.get(id) || null), alive = useRef(true);
  useEffect(() => { firsts.delete(id); return () => { alive.current = false; }; }, []);
  // The conversation tells why the agent took nothing, so the box does not tell it again.
  const told = said && st?.err && (said.failed || said.why === st.err.why);
  useLayoutEffect(() => { if (told) say(null); }, [told]);
  const type = (v) => { setText(v); writeDraft(principal, id, "chat", v); };
  // The list comes later than the chat itself, which has its name from its first message on.
  const live = (v) => {
    setNow(v);
    setOver((was) => was.filter((d) => v.dialogs.some((x) => x.id === d)));
    const list = ws.chats?.chats, c = list?.find((x) => x.id === id);
    if (list && c?.title !== v.title) change(() => { ws.chats = { ...ws.chats, chats: c ? list.map((x) => x === c ? { ...x, title: v.title } : x) : [v, ...list] }; });
  };
  const back = (list) => type([...list, readDraft(principal, id, "chat")].filter((t) => t.trim()).join("\n\n"));
  const post = async (verb, json = {}) => {
    setBusy(true);
    say(null);
    const res = await api(urlOf(id, verb), { json });
    if (!alive.current) return res;
    setBusy(false);
    if (!res.ok) say(verb === "send" ? lost(res) : { kind: "refused", ...res.data });
    return res;
  };
  const send = async () => {
    if (busy || !text.trim()) return;
    moves.current.sent();
    const sent = text, res = await post("send", { text: sent, steer: !!st?.busy && steer });
    if (!res.ok) return alive.current && moves.current.end();
    // Steering is for one message.
    setSteer(false);
    if (readDraft(principal, id, "chat") === sent) writeDraft(principal, id, "chat", "");
    if (alive.current) setText((was) => was === sent ? "" : was);
  };
  const giving = useRef(false), give = async (dialog, answer) => {
    if (giving.current) return;
    giving.current = true;
    const res = await post("answer", { dialog, ...answer });
    giving.current = false;
    if (res.ok || res.status === 409) setOver((was) => [...was, dialog]);
  };
  const stop = async () => {
    const res = await post("stop");
    if (res.ok && res.data.queued?.length) {
      back(res.data.queued);
      toast("Stopped. What waited is back in the box.");
    }
  };
  const away = async () => {
    const res = await post("close");
    if (res.ok) toTerminal(res.data.resume);
  };
  const toTerminal = (line) => openDialog("Go on in a terminal", () => html`<p>The chat is closed here, and its agent has ended. Run this to go on with the same conversation:</p><pre class="wrap copy" tabindex="0">${line}</pre>
    <div class="actions"><${Btn} kind="primary" data-autofocus onClick=${() => navigator.clipboard.writeText(line).then(() => toast("Copied."), () => toast("The browser did not allow the copy; select the line instead."))}>Copy<//></div>`);
  const view = useRef(null), moves = useRef(null), needs = !st || st.closed ? 0 : (work?.needs || 0) + st.dialogs.length;
  const waits = st?.dialogs.length > 0 || work?.plans?.some((p) => p.state === "waiting") || work?.results?.some((r) => !r.approved);
  // mention puts text under what he wrote, once, for him to go on with. It sends nothing.
  const mention = (says) => {
    if (!text.includes(says)) type(text.trim() ? text.trimEnd() + "\n\n" + says : says);
    if (!view.current.querySelector(".chat-main").offsetParent) keep({ large: false });
    requestAnimationFrame(() => {
      const el = view.current.querySelector(".composer textarea");
      el.focus();
      el.setSelectionRange(el.value.length, el.value.length);
    });
  };
  // see shows what is at path on the canvas, which is there from the next frame on.
  const see = (path) => {
    keep({ shown: true });
    requestAnimationFrame(() => pick.current(path));
  };
  // toWaiting shows the first that waits, from under a canvas too that took the place of the chat.
  const toWaiting = () => {
    if (view.current.querySelector(".chat-main").offsetParent) return moves.current.show();
    keep({ large: false });
    requestAnimationFrame(() => moves.current.show());
  };
  // yours draws a message that is, word for word, what munsu sent for an answer it recorded. One that
  // came before the answer is his own, and what waits has no time yet.
  const yours = (item, waiting) => {
    const plan = item.type === "user" && work?.plans.find((p) => p.said === item.text && !(Date.parse(item.at) < Date.parse(p.decided)));
    return plan && html`<${Answer} plan=${plan} waiting=${waiting} />`;
  };
  const going = work?.runs?.some((r) => r.state === "running") || ws.tree?.runs?.some((r) => r.chat === id && r.live);
  const menu = (e) => openMenu(e.currentTarget, "Chat actions", [
    { label: "New chat", run: () => open(NEW_CHAT) },
    st.closed ? { label: "Open it here again", run: () => post("reopen") } : { label: "Close and go on in a terminal", run: away }]);
  return html`<div class="view chat-view" ref=${view}>
    <div class="chat-head">${st && html`<${Status} st=${st} needs=${needs} going=${going} /><div class="head-side">${waits && !st.closed && html`<${Btn} kind="sm" onClick=${toWaiting}>Show it<//>`}<${Btn} kind="sm canvas-btn" aria-label="Canvas" title="Canvas" aria-expanded=${String(!!canvas.shown)} onClick=${() => keep({ shown: !canvas.shown })}><${Icon} name="flow" /><span>Canvas</span><//><${Chip}>${st.project}<//>
      <${IconBtn} icon="more" label="Chat actions" aria-haspopup="menu" onClick=${menu} /></div>`}</div>
    <div class="chat-mid">${drawn.current && html`<${Canvas} key="canvas" chat=${id} work=${work} project=${project.current} visible=${visible && !!canvas.shown} kept=${canvas} keep=${keep} onDirty=${onDirty} pick=${pick} mention=${st && !st.closed ? mention : null} />`}${st && html`<${Board} chat=${id} work=${work} asks=${st.dialogs} needs=${needs} give=${give} busy=${busy} show=${(card) => moves.current.show(card)} hidden=${!!canvas.shown} />`}<div class="chat-main" key="chat">
    <${Talk} id=${"chat " + id} visible=${visible} label="Chat with your lead agent" name="Agent" turns live=${!!st?.busy} own=${(i) => i.type === "user"} yours=${yours}
      moves=${moves} params=${{ kind: "chat", task: id }} on=${{ live }} over=${() => { setNow(null); setWork(null); }} earlier=${(at) => urlOf(id, "conversation") + "?" + new URLSearchParams({ before: at })}
      cards=${cardsOf(st && work)} draw=${(c) => c.plan ? html`<${PlanCard} chat=${id} plan=${c.plan} closed=${st?.closed} />` : c.result ? html`<${ResultCard} chat=${id} result=${c.result} />` : c.diagram ? html`<button type="button" class="item" onClick=${() => see(diagramURL(id, c.diagram.name))}><${Icon} name="flow" /><span class="grow"><b>${c.diagram.name}</b></span><span class="muted">Show the diagram</span></button>` : html`<p class="muted mark-line">${c.text}</p>`} empty=${st && !st.taken && !st.busy && !st.err && html`<${Empty} title="Nothing said yet"><p>Say what you want done. The agent starts with your first message.</p><//>`}>
      ${st && html`<${Now} st=${st} back=${back} yours=${yours} give=${give} busy=${busy} />`}<//>
    <div class="composer-wrap">
      ${st?.closed ? html`<div class="column"><div class="blocked"><p>This chat is closed. Its conversation goes on in a terminal with:</p><pre class="wrap" tabindex="0">${st.resume}</pre>
          <div class="card-actions"><${Btn} kind="sm" busy=${busy} onClick=${() => post("reopen")}>Open it here again<//></div></div></div>`
        : html`<${Box} label="Message to your lead agent" text=${text} set=${type} send=${send} busy=${busy} placeholder=${st?.busy ? (steer ? "Steer the running turn…" : "Add something, for after this turn…") : "Reply, or say what is next…"}>
          ${st?.busy && html`<div class="seg" role="group" aria-label="When it lands"><button type="button" aria-pressed=${String(!steer)} onClick=${() => setSteer(false)}>Queue</button>
            <button type="button" aria-pressed=${String(steer)} onClick=${() => setSteer(true)}>Steer</button></div>`}
          <span class="spacer"></span>
          ${st?.busy && html`<button type="button" class="stop" aria-label="Stop the turn" title="Stop the turn" disabled=${busy} onClick=${stop}><${Icon} name="stop" /></button>`}<//>`}
      ${said && !told && html`<div class="column"><${Outcome} data=${said} /></div>`}
    </div></div></div></div>`;
}

// Openers offers first messages for what is unfinished in project. One is put in the box, never sent.
function Openers({ project, put }) {
  const [list, setList] = useState([]);
  useEffect(() => {
    const stop = new AbortController();
    api("/ui/chats/openers?" + new URLSearchParams({ project }), { signal: stop.signal }).then((res) => { if (!stop.signal.aborted && res.ok) setList(res.data); });
    return () => stop.abort();
  }, []);
  return list.length > 0 && html`<div class="openers" role="group" aria-labelledby="openers"><h2 id="openers">Unfinished here</h2>${list.map((o) => html`<button type="button" class="item" key=${o.title} onClick=${() => put(o.text)}>
    <span class="grow"><b>${o.title}</b>${o.about && html`<span class="muted">${o.about}</span>`}</span><span class="muted">Put in the box</span></button>`)}</div>`;
}

// NewChat is the first screen: where to work, and the first message.
export function NewChat({ go }) {
  const list = ws.chats, projects = ws.tree?.projects || [], harnesses = list?.harnesses || [], had = store.get("chat", {});
  const [text, set] = useState(() => readDraft(principal, "new", "chat")), [project, setProject] = useState(had.project), [harness, setHarness] = useState(had.harness);
  const [busy, setBusy] = useState(false), [said, say] = useState(null), page = useRef(null);
  if (!ws.tree || !list) return html`<div class="body"><div class="column"><p class="muted" role="status">Loading…</p></div></div>`;
  if (list.refused) return html`<${Empty} title=${list.refused.why}><p>${list.refused.step}</p><div class="actions"><${Btn} kind="sm" onClick=${() => is("phone") ? toHub() : open("/tasks")}>Open the tasks<//></div><//>`;
  if (ws.tree.error) return html`<${Empty} title=${ws.tree.error}><p>munsu doctor names what is wrong.</p><//>`;
  if (!projects.length) return html`<${NoProject} />`;
  if (!harnesses.length) return html`<${Empty} title="No harness here can hold a chat"><p>See the harnesses munsu knows with <code>munsu check</code>.</p><//>`;
  const at = projects.includes(project) ? project : projects[0], by = harnesses.includes(harness) ? harness : harnesses[0];
  const type = (v) => { set(v); writeDraft(principal, "new", "chat", v); };
  // What he wrote stays above it, and the same one is not put twice.
  const put = (o) => {
    if (!text.includes(o)) type(text.trim() ? text.trimEnd() + "\n\n" + o : o);
    if (!is("touch")) page.current.querySelector("textarea").focus();
  };
  const send = async () => {
    if (busy || !text.trim()) return;
    setBusy(true);
    say(null);
    const made = await api("/ui/chats", { json: { project: at, harness: by } });
    if (!made.ok) {
      setBusy(false);
      return say({ kind: "refused", ...made.data });
    }
    store.set("chat", { project: at, harness: by });
    const { id } = made.data;
    writeDraft(principal, "new", "chat", "");
    // The chat keeps the message when the agent does not take it, and says why.
    writeDraft(principal, id, "chat", text);
    const res = await api(urlOf(id, "send"), { json: { text } });
    if (res.ok) writeDraft(principal, id, "chat", "");
    else firsts.set(id, lost(res));
    go(chatURL(id));
  };
  const recent = list.chats.slice(0, 20);
  return html`<div class="body new-chat" ref=${page}><div class="column">
    <h2 class="big">What should your lead agent do?</h2>
    <p class="muted">It is your own agent, as you run it in a terminal, with all your rights on this machine. It starts tasks and plans for you, and they show here and in the terminal alike.</p>
    <${Box} label="First message to your lead agent" placeholder="Describe the work, or ask what is going on…" text=${text} set=${type} send=${send} busy=${busy} focus>
      <label class="pick"><span class="sr">Project</span><select value=${at} onChange=${(e) => setProject(e.target.value)}>${projects.map((p) => html`<option value=${p}>${p}</option>`)}</select></label>
      ${harnesses.length > 1 && html`<label class="pick"><span class="sr">Harness</span><select value=${by} onChange=${(e) => setHarness(e.target.value)}>${harnesses.map((h) => html`<option value=${h}>${h}</option>`)}</select></label>`}
      <span class="spacer"></span>${busy && html`<span class="muted" role="status">Starting the agent…</span>`}<//>
    <${Outcome} data=${said} />
    <${Openers} key=${at} project=${at} put=${put} />
    ${recent.length > 0 && html`<h2>Earlier chats</h2><div class="list">${recent.map((c) => html`<button type="button" class="item" key=${c.id} onClick=${() => open(chatURL(c.id))}><${Mark} kind=${c.harness} state=${markOf(c)} />
      <span class="grow"><b>${chatName(c)}</b></span><${Chip}>${c.project}<//><span class="muted">${saysOf(c)}</span></button>`)}</div>`}
  </div></div>`;
}
