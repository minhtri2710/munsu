// What the agent of a chat proposed and started, drawn from munsu's records alone, never from what the
// agent says: a card for each plan and result, where it arose, and for a question of the agent. board.js draws the work itself.
import { html, api, useEffect, useState } from "./lib.js";
import { Btn, Chip, Icon, Outcome } from "./kit.js";
import { open } from "./shell-state.js";

const enc = encodeURIComponent;
const PLAN = { waiting: ["warn", "waits for your approval"], approved: ["ok", "approved"], declined: ["quiet", "declined"], replaced: ["quiet", "replaced"], removed: ["quiet", "removed"], run: ["run", "has its run"] };
const plural = (n, what) => n + " " + what + (n === 1 ? "" : "s");

// cardsOf is the plans, results and diagrams of work as entries of the conversation, by their time.
export const cardsOf = (work) => !work ? [] : [...work.plans.map((plan) => ({ id: "plan " + plan.digest, at: plan.at, plan })), ...work.results.map((result) => ({ id: "result " + result.run, at: result.at, result })),
  ...work.diagrams.map((diagram) => ({ id: "diagram " + diagram.name, at: diagram.at, diagram }))];

// Waves is the steps of a plan by what waits on what: each number is what can start once the ones before
// are done. How many then run is up to the machine, so it never says that they do.
function Waves({ waves }) {
  const step = (s) => html`<details><summary><${Icon} name="chev" /><b>${s.id}</b>${s.after && html`<span class="muted">${s.after}</span>`}</summary>
    <p class="muted">${[s.kind, s.layout && "layout " + s.layout, s.profile && "profile " + s.profile].filter(Boolean).join(" · ")}</p>${s.brief && html`<pre class="wrap" tabindex="0">${s.brief}</pre>`}</details>`;
  return html`<ol class="plan-steps" role="list">${waves.map(({ steps, branched }) => html`<li key=${steps[0].id}>${steps.length === 1 ? step(steps[0])
    : html`<p>${branched ? steps.length + " steps; which of them run depends on a result before" : steps.length + " can run at the same time"}</p><ol role="list">${steps.map((s) => html`<li key=${s.id}>${step(s)}</li>`)}</ol>`}</li>`)}</ol>`;
}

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
  const steps = html`<${Waves} waves=${plan.waves} /><p class="muted meta-line">${plan.name} · digest <code title=${plan.digest}>${plan.digest.slice(0, 12)}</code></p>`;
  return html`<section class=${"card plan-card" + (open_ ? " warn-edge" : "")} aria-label=${"Plan " + plan.name}>
    <div class="card-head"><${Icon} name="flow" /><b>Plan</b><${Chip} tone=${tone}>${words}<//><span class="muted">${plan.project} · ${plural(plan.waves.reduce((n, w) => n + w.steps.length, 0), "step")}</span></div>
    ${plan.state === "waiting" ? html`<p class="goal">${plan.goal}</p>${steps}` : html`<details class="plan-over"><summary><${Icon} name="chev" /><span class="goal clamp">${plan.goal}</span></summary>${steps}</details>`}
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

// Ask is a question d of the agent, in the conversation and on a board beside it. give sends an answer to
// it, and busy is while one goes.
export function Ask({ d, give, busy }) {
  const [text, set] = useState(d.kind === "editor" ? d.text : ""), answer = (ans) => give(d.id, ans);
  const field = { value: text, "aria-label": d.title || "Answer", onInput: (e) => set(e.target.value) };
  // pi's question tool sends an option as one string, "name — description"; split only to draw it.
  const option = (o, i) => {
    const [name, ...rest] = o.split(" — ");
    return html`<${Btn} key=${i} kind="sm" aria-label=${o} busy=${busy} onClick=${() => answer({ option: i })}><span>${name}</span>${rest.length > 0 && html`<span class="muted">${rest.join(" — ")}</span>`}<//>`;
  };
  return html`<div class="card warn-edge" role="group" aria-label=${"The agent asks: " + d.title}>
    <div class="card-head asks"><${Icon} name="alert" /><b>${d.title || "The agent asks you"}</b></div>
    ${d.kind === "confirm" && d.text && html`<p>${d.text}</p>`}
    <form class="form" onSubmit=${(e) => { e.preventDefault(); answer({ value: text }); }}>
      ${d.kind === "input" && html`<input type="text" autocomplete="off" placeholder=${d.text} ...${field} />`}
      ${d.kind === "editor" && html`<textarea rows="5" ...${field}></textarea>`}
      <div class="card-actions">
        ${d.kind === "select" && html`<div class="options">${d.options.map(option)}</div>`}
        ${d.kind === "confirm" && html`<${Btn} kind="primary sm" busy=${busy} onClick=${() => answer({ yes: true })}>Yes<//><${Btn} kind="sm" busy=${busy} onClick=${() => answer({ yes: false })}>No<//>`}
        ${(d.kind === "input" || d.kind === "editor") && html`<${Btn} type="submit" kind="primary sm" busy=${busy}>Answer<//>`}
        <${Btn} kind="ghost sm" busy=${busy} onClick=${() => answer({ cancel: true })}>Dismiss<//>
      </div>
    </form></div>`;
}

const SHOWN = 8;

// Proof is what was checked and reviewed of a result. What was not, or failed, shows with it closed.
function Proof({ lines, steps }) {
  const say = (l) => html`<span class=${l.warn ? "warn" : ""}>${l.text}</span>`;
  return html`<ul class="proof" role="list" aria-label="Checks and reviews">${lines.map((l) => html`<li class=${l.warn ? "warn" : "ok"}><${Icon} name=${l.warn ? "alert" : "check"} /><span>${l.text}</span></li>`)}</ul>
    ${steps.length > 0 && html`<details class="fold"><summary><${Icon} name="chev" />By step</summary><dl class="kv">${steps.map((s) => html`<div key=${s.id}><dt>${s.id} <code title=${s.sha}>${s.sha.slice(0, 7)}</code></dt><dd>${say(s.review)}${s.checks.text && html`<br />${say(s.checks)}`}</dd></div>`)}</dl></details>`}`;
}

// ResultCard is the result of a run: he approves it, and then merges it here or by the command.
export function ResultCard({ chat, result }) {
  const [more, setMore] = useState(null), [busy, setBusy] = useState(false), [said, say] = useState(null), [yes, setYes] = useState(false), [acts, setActs] = useState(0);
  useEffect(() => {
    const stop = new AbortController();
    api("/ui/chats/" + enc(chat) + "/results/" + enc(result.run), { signal: stop.signal }).then((res) => { if (!stop.signal.aborted) setMore(res.ok ? res.data : { error: res.data }); });
    return () => stop.abort();
  }, [chat, result.run, result.sha, result.approved, acts]);
  // What he did, or was refused, can have changed what the card offers next.
  const act = async (what, form) => {
    setBusy(true);
    const res = await api("/workflows/" + what + "/" + enc(result.run), { form: { sha: result.sha, ...form } });
    setBusy(false);
    if (what === "accept") setYes(res.data?.kind === "done");
    say(res.data);
    setActs((n) => n + 1);
  };
  // The card itself says that it is approved, or merged.
  const told = said?.kind === "done" && !said.warnings?.length ? null : said;
  // A note that opens with the reason of the refusal below it says no more than that does.
  const notes = more?.notes?.filter((n) => !told?.why || !n.startsWith(told.why));
  const files = more?.files || [], waits = !result.approved && !yes, merged = more?.merged;
  const sum = (k) => files.reduce((n, f) => n + Math.max(f[k], 0), 0);
  return html`<section class=${"card result-card " + (waits ? "warn-edge" : "ok-edge")} aria-label=${"Result of " + result.name}>
    <div class="card-head"><${Icon} name="branch" /><b>Result</b><${Chip} tone=${waits ? "warn" : "ok"}>${waits ? "waits for your approval" : merged ? "merged" : "approved"}<//></div>
    <p class="goal">${result.name}</p>
    <p class="muted meta-line"><code>${result.branch}</code> at <code title=${result.sha}>${result.sha.slice(0, 12)}</code>, for <code>${result.base}</code></p>
    ${!more ? html`<p class="muted" role="status">Reading what changed…</p>` : more.error ? html`<${Outcome} data=${{ kind: "refused", ...more.error }} />` : html`
      <${Proof} ...${more.proof} />
      <p>${plural(files.length, "file")} changed, +${sum("add")} −${sum("del")}</p>
      <ul class="files-changed">${files.slice(0, SHOWN).map((f) => html`<li key=${f.path}><code>${f.path}</code><span class="muted">${f.binary ? "binary" : "+" + Math.max(f.add, 0) + " −" + Math.max(f.del, 0)}</span></li>`)}${files.length > SHOWN && html`<li class="muted">and ${files.length - SHOWN} more</li>`}</ul>
      ${more.cut && html`<p class="warn">${more.cut}</p>`}
      ${merged && html`<p>It is merged into <code>${result.base}</code>.</p>`}
      ${notes.map((n) => html`<p class="muted">${n}</p>`)}
      ${more.spare && html`<details class="fold"><summary><${Icon} name="chev" />Delete the run's branch in a terminal</summary><pre class="wrap" tabindex="0" aria-label="Cleanup command">${more.spare}</pre></details>`}
      ${more.merge && html`<details class="fold"><summary><${Icon} name="chev" />Merge it in a terminal instead</summary><pre class="wrap" tabindex="0" aria-label="Merge command">${more.merge}</pre><p class="muted">${more.after}</p></details>`}`}
    <${Outcome} data=${told} take />
    <div class="card-actions">${waits && html`<${Btn} kind="primary sm" busy=${busy} onClick=${() => act("accept")}>Approve result<//>`}${!waits && more?.merge && html`<${Btn} kind="primary sm" busy=${busy} onClick=${() => act("merge", { base: more.base })}>Merge into ${result.base}<//>`}
      <${Btn} kind="sm" onClick=${() => open("/workflows/changes/" + enc(result.run))}>See the diff<//><${Btn} kind="ghost sm" onClick=${() => open("/workflows/" + enc(result.run))}>Open the run<//></div>
  </section>`;
}
