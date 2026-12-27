// What the agent of a chat proposed and started, drawn from munsu's records alone, never from what the
// agent says: a card for each plan and result where it arose, and the runs and tasks beside the chat.
import { html, api, seatURL, useEffect, useMedia, useState } from "./lib.js";
import { Btn, Chip, Icon, IconBtn, Mark, Outcome, openMenu, toneOf } from "./kit.js";
import { seatItems, taskItems, taskState } from "./shell-dialogs.js";
import { media, nameOf, open, taskURL, ws } from "./shell-state.js";

const enc = encodeURIComponent;
const PLAN = { waiting: ["warn", "waits for your approval"], approved: ["ok", "approved"], declined: ["quiet", "declined"], replaced: ["quiet", "replaced"], removed: ["quiet", "removed"], run: ["run", "has its run"] };
const TONE = { live: "ok", bad: "bad", warn: "warn", notice: "run" };
const plural = (n, what) => n + " " + what + (n === 1 ? "" : "s");

// cardsOf is the plans and results of work as entries of the conversation, by their time.
export const cardsOf = (work) => !work ? [] : [...work.plans.map((plan) => ({ id: "plan " + plan.digest, at: plan.at, plan })), ...work.results.map((result) => ({ id: "result " + result.run, at: result.at, result }))];

// PlanCard is one proposal as it was written. An answer names its digest, so it is never taken for
// another version.
export function PlanCard({ chat, plan, closed }) {
  const [busy, setBusy] = useState(false), [said, say] = useState(null), [no, setNo] = useState(false), [why, setWhy] = useState("");
  const [tone, words] = PLAN[plan.state] || ["quiet", plan.state];
  const answer = async (yes) => {
    if (busy) return;
    setBusy(true);
    say(null);
    const res = await api("/ui/chats/" + enc(chat) + "/plan", { json: { digest: plan.digest, yes, why: yes ? "" : why } });
    setBusy(false);
    say(res.ok ? { kind: "done", why: yes ? "Your yes went to the agent." : "Your no went to the agent." } : { kind: "refused", ...res.data });
  };
  const open_ = plan.state === "waiting" && !closed && said?.kind !== "done";
  return html`<section class=${"card plan-card" + (open_ ? " warn-edge" : "")} aria-label=${"Plan " + plan.name}>
    <div class="card-head"><${Icon} name="flow" /><b>Plan</b><${Chip} tone=${tone}>${words}<//><span class="muted">${plan.project} · ${plural(plan.steps.length, "step")}</span></div>
    <p class="goal">${plan.goal}</p>
    <ol class="plan-steps" role="list">${plan.steps.map((s) => html`<li key=${s.id}><details><summary><${Icon} name="chev" /><b>${s.id}</b><span class="muted">${s.needs.length ? "after " + s.needs.join(", ") : "starts at once"}${s.layout && " · " + s.layout}</span></summary>
      <p class="muted">${[s.kind, s.profile && "profile " + s.profile].filter(Boolean).join(" · ")}</p>${s.brief && html`<pre class="wrap" tabindex="0">${s.brief}</pre>`}</details></li>`)}</ol>
    <p class="muted meta-line">${plan.name} · digest <code title=${plan.digest}>${plan.digest.slice(0, 12)}</code></p>
    ${plan.why && html`<p>You said: ${plan.why}</p>`}
    <${Outcome} data=${said} take />
    ${open_ && (no ? html`<form class="form one" onSubmit=${(e) => { e.preventDefault(); answer(false); }}><label>Why not (optional)<textarea rows="2" maxlength="4000" value=${why} onInput=${(e) => setWhy(e.target.value)}></textarea></label>
        <div class="card-actions"><${Btn} type="submit" kind="danger sm" busy=${busy}>Decline the plan<//><${Btn} kind="ghost sm" onClick=${() => setNo(false)}>Back<//></div></form>`
      : html`<div class="card-actions"><${Btn} kind="primary sm" busy=${busy} onClick=${() => answer(true)}>Approve<//><${Btn} kind="sm" busy=${busy} onClick=${() => setNo(true)}>Decline…<//></div>`)}
    ${plan.run && html`<div class="card-actions"><${Btn} kind="sm" onClick=${() => open("/workflows/" + enc(plan.run))}>Open the run<//></div>`}
  </section>`;
}

// Answer is the message munsu sent the agent for his yes or no to plan. It opens to what was sent.
export const Answer = ({ plan, waiting }) => html`<details class=${"msg you answer" + (waiting ? " waiting" : "")}><summary><${Icon} name="chev" /><span>You ${plan.yes ? "approved" : "declined"} ${plan.name}${plan.why && ": " + plan.why}</span></summary><pre class="wrap" tabindex="0">${plan.said}</pre></details>`;

const SHOWN = 8;

// ResultCard is the result of a run. munsu approves it and never merges it: the card has the command.
export function ResultCard({ chat, result }) {
  const [more, setMore] = useState(null), [busy, setBusy] = useState(false), [said, say] = useState(null);
  useEffect(() => {
    const stop = new AbortController();
    api("/ui/chats/" + enc(chat) + "/results/" + enc(result.run), { signal: stop.signal }).then((res) => { if (!stop.signal.aborted) setMore(res.ok ? res.data : { error: res.data }); });
    return () => stop.abort();
  }, [chat, result.run, result.sha, result.approved]);
  const approve = async () => {
    setBusy(true);
    const res = await api("/workflows/accept/" + enc(result.run), { form: { sha: result.sha } });
    setBusy(false);
    say(res.data);
  };
  // The card itself says that it is approved.
  const told = said?.kind === "done" && !said.warnings?.length ? null : said;
  const files = more?.files || [], waits = !result.approved && said?.kind !== "done";
  const sum = (k) => files.reduce((n, f) => n + Math.max(f[k], 0), 0);
  return html`<section class=${"card result-card " + (waits ? "warn-edge" : "ok-edge")} aria-label=${"Result of " + result.name}>
    <div class="card-head"><${Icon} name="branch" /><b>Result</b><${Chip} tone=${waits ? "warn" : "ok"}>${waits ? "waits for your approval" : "approved"}<//></div>
    <p class="goal">${result.name}</p>
    <p class="muted meta-line"><code>${result.branch}</code> at <code title=${result.sha}>${result.sha.slice(0, 12)}</code>, for <code>${result.base}</code></p>
    ${!more ? html`<p class="muted" role="status">Reading what changed…</p>` : more.error ? html`<${Outcome} data=${{ kind: "refused", ...more.error }} />` : html`
      <p>${plural(files.length, "file")} changed, +${sum("add")} −${sum("del")}</p>
      <ul class="files-changed">${files.slice(0, SHOWN).map((f) => html`<li key=${f.path}><code>${f.path}</code><span class="muted">${f.binary ? "binary" : "+" + Math.max(f.add, 0) + " −" + Math.max(f.del, 0)}</span></li>`)}${files.length > SHOWN && html`<li class="muted">and ${files.length - SHOWN} more</li>`}</ul>
      ${more.cut && html`<p class="warn">${more.cut}</p>`}
      ${more.notes.map((n) => html`<p class="muted">${n}</p>`)}
      ${more.merge && html`<p>munsu does not merge it. In a terminal:</p><pre class="wrap" tabindex="0" aria-label="Merge command">${more.merge}</pre><p class="muted">${more.after}</p>`}`}
    <${Outcome} data=${told} take />
    <div class="card-actions">${waits && html`<${Btn} kind="primary sm" busy=${busy} onClick=${approve}>Approve result<//>`}
      <${Btn} kind="sm" onClick=${() => open("/workflows/changes/" + enc(result.run))}>See the diff<//><${Btn} kind="ghost sm" onClick=${() => open("/workflows/" + enc(result.run))}>Open the run<//></div>
  </section>`;
}

const Agents = ({ run }) => run.seats.map((s) => html`<div class="work-agent" key=${s.name}><button type="button" class="nav" onClick=${() => open(seatURL(run.id, s.name))} aria-label=${"Talk to " + s.name + " of " + nameOf(run) + ", " + s.label}>
    <${Mark} kind=${s.harness} state=${s.state} /><span class="name">${s.name}</span><span class="muted">${s.label}</span></button>
    <${IconBtn} icon="more" label=${"Actions of " + s.name + " of " + nameOf(run)} aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, s.name, seatItems(run, s))} /></div>`);

const Acts = ({ run }) => html`<${IconBtn} icon="more" label=${"Actions of " + nameOf(run)} aria-haspopup="menu" onClick=${(e) => openMenu(e.currentTarget, nameOf(run), taskItems(run))} />`;

// WorkView is the runs that are not over and the live tasks of chat, with their agents. It folds, and
// is not there while the agent has started nothing.
export function WorkView({ chat, work }) {
  const wide = useMedia(media.dock), [chosen, choose] = useState(null);
  const live = (ws.tree?.runs || []).filter((r) => r.chat === chat), runs = (work?.runs || []).filter((r) => r.state !== "done");
  const ofRun = new Set((work?.runs || []).flatMap((r) => r.steps.map((s) => s.task))), alone = live.filter((r) => !ofRun.has(r.id));
  if (!runs.length && !alone.length && !work?.note) return null;
  const going = runs.some((r) => r.state !== "failed") || alone.length > 0, needs = work?.needs || 0;
  const shown = chosen ?? (wide && going);
  return html`<aside class=${"work-view" + (shown ? " open" : "")} aria-label="Work of this chat">
    <button type="button" class="nav work-head" aria-expanded=${String(shown)} onClick=${() => choose(!shown)}><${Icon} name=${shown ? "down" : "chev"} /><b>Work</b><span class="muted">${[runs.length && plural(runs.length, "run"), alone.length && plural(alone.length, "task")].filter(Boolean).join(", ")}</span>${needs > 0 && html`<${Chip} tone="warn">${needs + (needs === 1 ? " needs you" : " need you")}<//>`}</button>
    ${shown && html`<div class="work-list">${work?.note && html`<p class="warn">${work.note}</p>`}
      ${runs.map((r) => html`<section class="work-run" key=${r.id} aria-label=${"Run " + r.name}><button type="button" class="nav" onClick=${() => open("/workflows/" + enc(r.id))} title=${r.name}><b class="name">${r.name}</b><${Chip} tone=${TONE[r.tone] || "quiet"}>${r.state}<//></button>
        ${r.needs.map((n) => html`<p class="warn">${n}</p>`)}
        <ul>${r.steps.map((s) => { const t = s.task && live.find((x) => x.id === s.task && x.live); return html`<li key=${s.id}><div class="work-step"><span class="name">${s.id}</span><${Chip} tone=${TONE[s.tone] || "quiet"}>${s.state}<//>${t && html`<${Acts} run=${t} />`}</div>${t && html`${t.needs.filter((n) => !r.needs.includes(n)).map((n) => html`<p class="warn">${n}</p>`)}<${Agents} run=${t} />`}</li>`; })}</ul></section>`)}
      ${alone.map((r) => html`<section class="work-run" key=${r.id} aria-label=${"Task " + nameOf(r)}><div class="work-step"><button type="button" class="nav" onClick=${() => open(taskURL(r.id))}><${Mark} kind="task" state=${taskState(r)} /><b class="name">${nameOf(r)}</b><span class="muted">${r.queued ? "queued" : r.title}</span></button><${Acts} run=${r} /></div>
        ${r.needs.map((n) => html`<p class="warn">${n}</p>`)}<${Agents} run=${r} /></section>`)}</div>`}
  </aside>`;
}
