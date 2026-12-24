// A seat's conversation, read from its harness's session file by serve, with munsu's mail,
// hand-ins and verdicts. Every text arrives redacted and is drawn as text, never as markup.
import { html, useState, useEffect, useLayoutEffect, useRef, api, useChannel, handinURL } from "./lib.js";
import { Icon, Btn, Chip, Empty, toast } from "./kit.js";
import * as changes from "./changes.js";

// Bare http and https addresses become links; nothing else in a text does.
const INLINE = /(https?:\/\/[^\s<>"'`]*[^\s<>"'`.,;:!?)\]}]|`[^`\n]+`)/;
const inline = (text) => text.split(INLINE).map((part, i) => {
  if (!(i % 2)) return part;
  if (part[0] === "`") return html`<code>${part.slice(1, -1)}</code>`;
  return html`<a href=${part} target="_blank" rel="noopener noreferrer">${part}</a>`;
});
// Fenced blocks are shown as they are.
const Prose = ({ text = "" }) => text.split(/^```[^\n]*$/m).map((part, i) => i % 2
  ? html`<pre tabindex="0">${part.replace(/^\n|\n$/g, "")}</pre>`
  : part.trim() && html`<div class="prose">${inline(part.replace(/^\n+|\n+$/g, ""))}</div>`);

const Cut = ({ on }) => on && html`<p class="muted">Cut here; the terminal or the session file has the rest.</p>`;

function Step({ item }) {
  if (item.type === "thinking") return html`<details><summary><${Icon} name="chev" /><span class="verb">Thinking</span></summary><pre tabindex="0">${item.text}</pre><${Cut} on=${item.cut} /></details>`;
  const t = item.tool;
  const target = (t.input || "").split("\n")[0].replace(/^[\w.[\]-]+: /, "");
  return html`<details><summary><${Icon} name="chev" /><span class="verb">${t.name}</span><code>${target}</code>
    ${t.failed ? html`<${Chip} tone="bad">failed<//>` : !t.done && html`<${Chip} tone="run">no result yet<//>`}</summary>
    ${t.input && html`<pre tabindex="0" aria-label="Input">${t.input}</pre>`}
    ${t.output && html`<pre tabindex="0" aria-label="Result">${t.output}</pre>`}
    <${Cut} on=${item.cut} /></details>`;
}

function Steps({ items }) {
  const verbs = [...new Set(items.map((i) => i.tool ? i.tool.name : "thinking"))].join(", ");
  return html`<details class="work"><summary><${Icon} name="chev" /><span>${items.length === 1 ? "1 step" : items.length + " steps"} · ${verbs}</span>
    ${items.some((i) => i.tool?.failed) && html`<${Chip} tone="bad">failed<//>`}</summary>
    <div>${items.map((i) => html`<${Step} key=${i.id} item=${i} />`)}</div></details>`;
}

function Said({ item, name }) {
  if (item.type === "user") return html`<div class="msg you"><span class="sr">You: </span><${Prose} text=${item.text} /><${Cut} on=${item.cut} /></div>`;
  if (item.type === "assistant") return html`<div class="msg"><span class="sr">${name}: </span><${Prose} text=${item.text} /><${Cut} on=${item.cut} /></div>`;
  if (item.type === "interrupted") return html`<p class="muted mark-line">The turn was interrupted.</p>`;
  if (item.type === "error") return html`<div class="refusal"><p><b>The harness reported an error</b></p><p>${item.text}</p></div>`;
  return html`<div class="compaction"><p class="muted mark-line">${item.id === "cut" ? item.text : "The harness compacted the conversation here."}</p>
    ${item.id !== "cut" && item.text && html`<details><summary><${Icon} name="chev" />Summary</summary><pre tabindex="0">${item.text}</pre></details>`}</div>`;
}

const short = (tag = "", run) => tag.startsWith(run.id + "/") ? tag.slice(run.id.length + 1) : tag;

function reply(e) {
  const box = e.currentTarget.closest(".view")?.querySelector("textarea");
  if (box) box.focus();
  else toast("This seat takes no message here.");
}

function Card({ card, run, seat, open }) {
  if (card.type === "unreadable") return html`<p class="muted mark-line">${card.text}</p>`;
  if (card.type === "mail") {
    const from = short(card.from, run) || "unknown", to = short(card.to, run) || "unknown";
    if (from === "lead" && to === seat.name) return html`<div class="msg you"><${Prose} text=${card.text || ""} /><${Cut} on=${card.cut} /><small>Sent as mail</small></div>`;
    const sent = from === seat.name;
    return html`<div class="card"><div class="card-head"><${Icon} name="inbox" /><b>${sent ? "Mail to " + (to === "lead" ? "you" : to) : "Mail from " + from}</b></div>
      <${Prose} text=${card.text || ""} /><${Cut} on=${card.cut} />
      ${sent && to === "lead" && run.live && html`<div class="card-actions"><${Btn} kind="ghost sm" onClick=${reply}>Reply<//></div>`}</div>`;
  }
  const Shown = card.type === "handin" ? changes.HandinCard : changes.VerdictCard;
  return Shown ? html`<${Shown} card=${card} onOpen=${(sha) => open(handinURL(run.id, sha, { uuid: run.uuid }))} />` : null;
}

// rows merges the entries and munsu's cards by time, and folds each run of steps into one.
function rows(items, cards) {
  const all = [];
  let next = 0;
  for (const item of items) {
    while (next < cards.length && item.at && Date.parse(cards[next].at) < Date.parse(item.at)) all.push({ card: cards[next++] });
    all.push({ item });
  }
  while (next < cards.length) all.push({ card: cards[next++] });
  const out = [];
  for (const row of all) {
    const step = row.item && (row.item.type === "tool" || row.item.type === "thinking");
    if (step && out.at(-1)?.steps) out.at(-1).steps.push(row.item);
    else out.push(step ? { steps: [row.item] } : row);
  }
  return out;
}

// merge puts each of more over the one of its id in list, or at the end.
function merge(list, more) {
  const at = new Map(list.map((x, i) => [x.id, i]));
  const out = list.slice();
  for (const x of more) {
    if (at.has(x.id)) out[at.get(x.id)] = x;
    else out.push(x);
  }
  return out;
}
const byTime = (cards) => cards.sort((a, b) => Date.parse(a.at) - Date.parse(b.at));

// Conversation is a seat's conversation: { run, seat, visible, open, show }.
export function Conversation({ run, seat, visible, open, show }) {
  const [page, setPage] = useState(null);
  const [over, setOver] = useState(null);
  const [again, setAgain] = useState(0);
  const [loading, setLoading] = useState(false);
  // drawn counts the pages that replaced what was shown, so a late answer of an older one is dropped.
  const drawn = useRef(0);
  const box = useRef(null), stick = useRef(true), grown = useRef(0);
  const drop = (why) => {
    drawn.current++;
    setPage(null);
    setOver(why);
  };
  // Nothing is kept of a tab that is not on screen: who may read it can change meanwhile.
  useEffect(() => { if (!visible) drop(null); }, [visible]);
  // A late answer to a tab that has gone is dropped too.
  useEffect(() => () => { drawn.current++; }, []);
  const state = useChannel(visible ? { kind: "conversation", task: run.id, seat: seat.name, uuid: run.uuid, gen: seat.gen, try: again } : null, {
    page: (p) => {
      drawn.current++;
      stick.current = true;
      setOver(null);
      setPage(p);
    },
    items: (more) => setPage((p) => p && { ...p, items: merge(p.items, more.items), cards: byTime(merge(p.cards, more.cards)) }),
    refused: drop,
    end: drop,
  });

  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    if (grown.current) el.scrollTop += el.scrollHeight - grown.current;
    else if (stick.current) el.scrollTop = el.scrollHeight;
    grown.current = 0;
  }, [page]);

  const earlier = async () => {
    const of = drawn.current;
    setLoading(true);
    const q = new URLSearchParams({ uuid: run.uuid, before: page.older });
    const res = await api(`/tasks/${encodeURIComponent(run.id)}/seats/${encodeURIComponent(seat.name)}/conversation?${q}`);
    setLoading(false);
    if (of !== drawn.current) return;
    if (!res.ok) return res.status === 403 ? drop(res.data) : toast(res.data.why);
    grown.current = box.current.scrollHeight;
    stick.current = false;
    setPage((p) => p && { ...p, older: res.data.older, items: merge(res.data.items, p.items), cards: byTime(merge(res.data.cards, p.cards)) });
  };

  const terminal = !seat.headless && html`<${Btn} kind="sm" onClick=${() => show("terminal")}>Open terminal<//>`;
  let body;
  if (over) {
    body = html`<${Empty} title=${over.why}><p>${over.step}</p><div class="actions"><${Btn} kind="ghost sm" onClick=${() => { setOver(null); setAgain((n) => n + 1); }}>Try again<//>${terminal}</div><//>`;
  } else if (!page) {
    body = html`<p class="muted" role="status">${state === "waiting" ? "Waiting for munsu serve…" : "Reading the conversation…"}</p>`;
  } else {
    body = html`
      ${page.older && html`<${Btn} kind="ghost sm" disabled=${loading} onClick=${earlier}>${loading ? "Reading…" : "Show earlier"}<//>`}
      ${page.unavailable
        ? html`<${Empty} title=${page.unavailable.why}><p>${page.unavailable.step}</p>${page.unavailable.terminal && terminal}<//>`
        : html`<p class="muted redacted">munsu redacts likely credentials here and can miss some.</p>`}
      ${rows(page.items, page.cards).map((r) => r.steps ? html`<${Steps} key=${r.steps[0].id} items=${r.steps} />`
        : r.card ? html`<${Card} key=${r.card.id} card=${r.card} run=${run} seat=${seat} open=${open} />`
        : html`<${Said} key=${r.item.id} item=${r.item} name=${seat.name} />`)}
      ${state === "waiting" && html`<p class="muted" role="status">The connection is lost; this may be out of date.</p>`}`;
  }
  return html`<div class="body log" ref=${box} tabindex="0" aria-label=${"Conversation of " + run.id + "/" + seat.name}
    onScroll=${(e) => { const el = e.currentTarget; stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 48; }}>
    <div class="column">${body}
      ${run.live && seat.attention && html`<div class="card warn-edge" role="status"><div class="card-head"><${Icon} name="alert" /><b>${seat.name} ${seat.label || "needs you"}</b></div>
        <p class="muted">munsu flags what waits on you and answers no dialog.</p>
        ${!seat.headless && html`<div class="card-actions"><${Btn} kind="primary sm" onClick=${() => show("terminal")}>Answer in the terminal<//></div>`}</div>`}
    </div></div>`;
}

// AccessSetting is the settings row that lets paired devices read conversations.
export function AccessSetting() {
  const [access, set] = useState(null);
  const [failed, fail] = useState(null);
  useEffect(() => {
    api("/ui/conversation/access").then((res) => res.ok ? set(res.data) : fail(res.data));
  }, []);
  const flip = async () => {
    const res = await api("/ui/conversation/access", { form: { paired_devices: access.paired_devices ? "0" : "1" } });
    fail(res.ok ? null : res.data);
    if (res.ok) set(res.data);
  };
  return html`<div class="setting">
    <div><b id="paired-label">Paired devices read conversations</b>
      <p class="muted" id="paired-help">Off: conversations are shown only on the machine that runs munsu. Seat terminals and munsu mail stay visible to paired devices either way, and can show the same words. Redaction can miss things.</p>
      ${access && !access.may_change && html`<p class="muted">Change this on the machine that runs munsu.</p>`}
      ${failed && html`<p class="warn" role="alert">${failed.why}. ${failed.step}</p>`}
    </div>
    <button type="button" class="switch" role="switch" aria-checked=${String(!!access?.paired_devices)} aria-labelledby="paired-label" aria-describedby="paired-help" disabled=${!access?.may_change} onClick=${flip}></button>
  </div>`;
}
