// A seat's conversation, read from its harness's session file by serve, with munsu's mail,
// hand-ins and verdicts. Every text arrives redacted and is drawn as text, never as markup.
import { html, useState, useEffect, useLayoutEffect, useRef, api, useChannel, handinURL, onSignedOut } from "./lib.js";
import { Icon, Btn, Chip, Empty, JumpLatest, toast } from "./kit.js";
import * as changes from "./changes.js";
import { Markdown } from "./markdown.js";
import { act, restart } from "./shell-dialogs.js";
import { arrive } from "./shell-state.js";

// places is where each conversation was being read: the entry at the top, how far it sat from
// there, and which folds were open. It holds ids only, never a word of the conversation, and
// lives as long as this window's principal.
const places = new Map();
onSignedOut(() => places.clear());
// How many pages of earlier entries are read again to get back to a place.
const BACK = 5;

// Fold is a details that stays as it was left.
const Fold = ({ id, folds, children, ...rest }) => html`<details ...${rest} open=${folds.has(id)} onToggle=${(e) => { e.currentTarget.open ? folds.add(id) : folds.delete(id); }}>${children}</details>`;

const Cut = ({ on }) => on && html`<p class="muted">Cut here; the terminal or the session file has the rest.</p>`;

// Without is the word of a call with no result: one more may come only while it is the last entry.
const Without = ({ waiting }) => html`<${Chip} tone=${waiting ? "run" : "quiet"}>${waiting ? "no result yet" : "no result"}<//>`;

function Step({ item, folds, waiting }) {
  if (item.type === "thinking") return html`<${Fold} id=${item.id} folds=${folds}><summary><${Icon} name="chev" /><span class="verb">Thinking</span></summary><pre class="wrap" tabindex="0">${item.text}</pre><${Cut} on=${item.cut} /><//>`;
  const t = item.tool;
  const target = (t.input || "").split("\n")[0].replace(/^[\w.[\]-]+: /, "");
  return html`<${Fold} id=${item.id} folds=${folds}><summary><${Icon} name="chev" /><span class="verb">${t.name}</span><code>${target}</code>
    ${t.failed ? html`<${Chip} tone="bad">failed<//>` : !t.done && html`<${Without} waiting=${waiting} />`}</summary>
    ${t.input && html`<pre class="wrap" tabindex="0" aria-label="Input">${t.input}</pre>`}
    ${t.output && html`<pre tabindex="0" aria-label="Result">${t.output}</pre>`}
    <${Cut} on=${item.cut} /><//>`;
}

// Steps is a group of steps. Its head counts those that failed, in red only where the work stopped at
// it: the group ends with a failure, or an error of the turn follows, which broke says.
function Steps({ items, folds, waiting, broke }) {
  const failed = items.filter((i) => i.tool?.failed).length;
  const verbs = [...new Set(items.map((i) => i.tool ? i.tool.name : "thinking"))].join(", ");
  return html`<${Fold} class="work" id=${"steps " + items[0].id} folds=${folds}><summary><${Icon} name="chev" /><span>${items.length === 1 ? "1 step" : items.length + " steps"} · ${verbs}</span>
    ${failed > 0 && html`<${Chip} tone=${broke || items.at(-1).tool?.failed ? "bad" : "quiet"}>${failed} failed<//>`}
    ${items.some((i) => i.tool && !i.tool.done) && html`<${Without} waiting=${waiting} />`}</summary>
    <div>${items.map((i) => html`<${Step} key=${i.id} item=${i} folds=${folds} waiting=${waiting} />`)}</div><//>`;
}

function Said({ item, name, folds, yours }) {
  if (item.type === "user") return yours?.(item) || html`<div class="msg you"><span class="sr">You: </span><${Markdown} text=${item.text} /><${Cut} on=${item.cut} /></div>`;
  if (item.type === "assistant") return html`<div class="msg"><span class="sr">${name}: </span><${Markdown} text=${item.text} /><${Cut} on=${item.cut} /></div>`;
  if (item.type === "munsu") return html`<p class="muted mark-line">${item.text}</p>`;
  if (item.type === "interrupted") return html`<p class="muted mark-line">The turn was interrupted.</p>`;
  if (item.type === "error") return html`<div class="refusal"><p><b>The harness reported an error</b></p><p>${item.text}</p></div>`;
  return html`<div class="compaction"><p class="muted mark-line">${item.id === "cut" ? item.text : "The harness compacted the conversation here."}</p>
    ${item.id !== "cut" && item.text && html`<${Fold} id=${item.id} folds=${folds}><summary><${Icon} name="chev" />Summary</summary><pre class="wrap" tabindex="0">${item.text}</pre><//>`}</div>`;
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
    if (from === "lead" && to === seat.name) return html`<div class="msg you"><${Markdown} text=${card.text} /><${Cut} on=${card.cut} /><small>Sent as mail</small></div>`;
    const sent = from === seat.name;
    return html`<div class="card"><div class="card-head"><${Icon} name="inbox" /><b>${sent ? "Mail to " + (to === "lead" ? "you" : to) : "Mail from " + from}</b></div>
      <${Markdown} text=${card.text} /><${Cut} on=${card.cut} />
      ${sent && to === "lead" && run.live && html`<div class="card-actions"><${Btn} kind="ghost sm" onClick=${reply}>Reply<//>${card.ack && html`<${Btn} kind="ghost sm" onClick=${(e) => ack(e, run, card.ack)}>Ack<//>`}</div>`}</div>`;
  }
  const Shown = card.type === "handin" ? changes.HandinCard : changes.VerdictCard;
  return Shown ? html`<${Shown} card=${card} onOpen=${(sha) => open(handinURL(run.id, sha, { uuid: run.uuid }))} />` : null;
}

// ack acks a message to the lead as the inbox does. The button goes with it, so the focus goes to
// the one beside it.
function ack(e, run, id) {
  e.currentTarget.previousElementSibling.focus();
  act("/inbox/ack", { task: run.id, id });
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

// turnsOf puts in rows, before what the agent did in each turn that is over, the line that folds it:
// { turn: { id, did, … } }. A turn goes from one message to the agent to the next, and is over once
// the last it holds is the answer that ended it, so one that runs, failed, was cut off or was steered
// away from an answer gets no line. Messages, cards, errors and marks are never among did, and a lone
// group of steps is a line already.
function turnsOf(rows, live) {
  const asks = (r) => r?.item?.type === "user" || r?.item?.type === "munsu";
  const out = [];
  for (let at = 0, next; at < rows.length; at = next) {
    next = at + 1;
    while (next < rows.length && !asks(rows[next])) next++;
    const turn = rows.slice(at, next), called = turn.findLastIndex((r) => r.steps?.some((i) => i.tool));
    const answer = turn.findLast((r, i) => i > called && r.item?.final)?.item;
    const over = answer && !(live && next === rows.length) && turn.findLast((r) => ["assistant", "error", "interrupted"].includes(r.item?.type)).item === answer;
    const did = over ? turn.filter((r, i) => r.steps || r.item?.type === "assistant" && !(i > called && r.item.final)) : [];
    if (did.length > 1 || did[0]?.item) {
      const steps = did.flatMap((r) => r.steps || []), first = turn.indexOf(did[0]);
      turn.splice(first, 0, { turn: { id: "turn " + answer.id, did, whole: asks(turn[0]), took: Date.parse(answer.at) - Date.parse(turn[0].item.at),
        steps: steps.length, said: did.filter((r) => r.item).length, failed: steps.filter((i) => i.tool?.failed).length } });
    }
    out.push(...turn);
  }
  return out;
}
const idOf = (r) => r.turn ? r.turn.id : r.steps ? r.steps[0].id : r.card ? r.card.id : r.item.id;

const count = (n, one) => n + " " + one + (n === 1 ? "" : "s");
const lasted = (ms) => ms < 1000 ? "under 1 s" : ms < 60e3 ? Math.round(ms / 1000) + " s" : ms < 3600e3 ? Math.round(ms / 60e3) + " min" : Math.floor(ms / 3600e3) + " h " + Math.round(ms % 3600e3 / 60e3) + " min";

// Turn is that line. The start of a turn may be on an earlier page: then its counts are of the rest, and how
// long it took is not known.
const Turn = ({ turn, open, onClick }) => html`<button type="button" class="turn" aria-expanded=${String(open)} onClick=${onClick}><${Icon} name="chev" />
  <span>${[turn.whole && turn.took >= 0 && "Took " + lasted(turn.took), turn.steps > 0 && (turn.whole ? "" : "at least ") + count(turn.steps, "step"), turn.said > 0 && count(turn.said, "message")].filter(Boolean).join(" · ")}</span>
  ${turn.failed > 0 && html`<${Chip} tone="quiet">${turn.failed} failed<//>`}</button>`;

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

// resume joins a page sent again, as after a lost connection, to what is shown. Only the same
// session with its first entry among those held is joined: what came before that entry stays, and
// everything from it on is the new page's, so an entry the branch left goes. Anything else
// replaces, so nothing is ever joined over a gap.
function resume(held, now) {
  if (!held || held.session !== now.session || held.unavailable || now.unavailable) return now;
  const first = now.items.find((i) => i.id !== "cut");
  const k = first ? held.items.findIndex((i) => i.id === first.id) : -1;
  if (k <= 0) return now;
  return { ...now, older: held.older, items: [...held.items.slice(0, k), ...now.items.filter((i) => i.id !== "cut")],
    cards: byTime(merge(held.cards.filter((c) => Date.parse(c.at) < Date.parse(first.at)), now.cards)) };
}

// Talk is a conversation as serve sends it: params is its channel and on what else that sends, id
// names it to come back to, earlier the address of the page before a cursor, own whether an item is
// the Human's own, yours what else to draw for a message of his, draw a munsu card, name who answers, more the buttons beside a refusal and empty
// what shows while nothing was said. turns folds what the agent did in each turn that is over. over is
// told why it stopped, or null once it is dropped. moves is given { show, sent, end }: show brings the
// card of an id, or the first that waits, into view, sent is called as he sends a message, and end goes to the end and stays there. The children come after its last entry. cards are more cards, which another channel sends, by their time.
export function Talk({ id: key, params, on, visible, label, name, live, earlier: before, own, yours, draw, more, empty, turns, over: ended, moves, cards: more_ = [], children }) {
  const [page, setPage] = useState(null);
  const [over, setOver] = useState(null);
  const [again, setAgain] = useState(0);
  const [loading, setLoading] = useState(false);
  // fresh is something new below a reader who is further up.
  const [fresh, setFresh] = useState(false);
  // drawn counts the pages that replaced what was shown, so a late answer of an older one is dropped.
  const drawn = useRef(0);
  const box = useRef(null), stick = useRef(true), last = useRef({}), grown = useRef(0);
  // asked is from when he asks for a card until he goes to the end or sends a message.
  const asked = useRef(false);
  if (!places.has(key)) places.set(key, { session: "", at: null, folds: new Set() });
  const place = places.get(key);
  // back counts the pages read to get to the place again, null once there.
  const back = useRef(0);
  // waits is the turns that ended while he was further up: they fold once he is at the end again, so
  // that nothing moves under him. turned is that he just opened or closed one.
  const waits = useRef(new Set()), turned = useRef(false), [, redraw] = useState(0);
  const held = useRef(null);
  held.current = page;
  const wait = (items) => { if (!stick.current) for (const i of items) if (i.final && !held.current.items.some((h) => h.id === i.id)) waits.current.add("turn " + i.id); };
  const drop = (why) => {
    drawn.current++;
    waits.current.clear();
    back.current = 0;
    setFresh(false);
    // A refusal keeps nothing, not even the place.
    if (why) {
      place.at = null;
      place.folds.clear();
    }
    setPage(null);
    setOver(why);
    ended?.(why);
  };
  // Nothing is kept of a tab that is not on screen: who may read it can change meanwhile.
  useEffect(() => { if (!visible) drop(null); }, [visible]);
  // A late answer to a tab that has gone is dropped too.
  useEffect(() => () => { drawn.current++; }, []);
  const state = useChannel(visible ? { ...params, try: again } : null, {
    ...on,
    page: (p) => {
      drawn.current++;
      // A place belongs to its session.
      if (place.session !== p.session) {
        place.session = p.session;
        place.at = null;
        place.folds.clear();
      }
      // A page that is drawn anew goes to the place; one joined to what shows leaves the view be.
      if (!held.current) stick.current = !place.at;
      else wait(p.items);
      setOver(null);
      setPage((was) => resume(was, p));
    },
    items: (more) => {
      const has = new Set([...held.current?.items || [], ...held.current?.cards || []].map((x) => x.id));
      const added = [...more.items, ...more.cards].filter((x) => !has.has(x.id));
      // One's own message is followed to the end, unless he asked for a card after it.
      if (added.some(own) && !asked.current) stick.current = true;
      if (added.length && !stick.current) setFresh(true);
      wait(more.items);
      setPage((p) => p && { ...p, items: merge(p.items, more.items), cards: byTime(merge(p.cards, more.cards)) });
    },
    refused: drop,
    end: drop,
  });

  // mark is where the view was last put or seen, so that note tells his move from one made here.
  const mark = () => { const el = box.current; last.current = { top: el.scrollTop, end: el.scrollHeight - el.clientHeight }; };

  useLayoutEffect(() => {
    const el = box.current;
    if (!el || !page) return;
    if (turned.current) {
      turned.current = false;
      mark();
      stick.current = last.current.end - last.current.top < 2;
      return settle();
    }
    if (back.current !== null && place.at) {
      // Back to the entry that was at the top, reading earlier pages for it when need be.
      const row = [...el.querySelectorAll("[data-at]")].find((r) => r.dataset.at === place.at.id);
      if (row) el.scrollTop += row.getBoundingClientRect().top - el.getBoundingClientRect().top - place.at.off;
      else if (page.older && back.current < BACK) {
        back.current++;
        earlier();
        return;
      } else {
        stick.current = true;
        el.scrollTop = el.scrollHeight;
      }
    } else if (grown.current) el.scrollTop += el.scrollHeight - grown.current;
    else if (stick.current) el.scrollTop = el.scrollHeight;
    else return;
    back.current = null;
    grown.current = 0;
    mark();
  }, [page]);
  // Whatever grows later, a card that read more, a reply being written or a bar beside the view, keeps
  // a reader who is at the end there.
  useEffect(() => {
    const el = box.current, sizes = new ResizeObserver(() => {
      if (back.current === null && stick.current) el.scrollTop = el.scrollHeight;
      mark();
    });
    sizes.observe(el);
    sizes.observe(el.firstElementChild);
    return () => sizes.disconnect();
  }, []);

  // Where the reader is, by the first entry that reaches into view.
  const settle = () => {
    if (!page || back.current !== null) return;
    const el = box.current, edge = el.getBoundingClientRect().top;
    const row = !stick.current && [...el.querySelectorAll("[data-at]")].find((r) => r.getBoundingClientRect().bottom > edge);
    place.at = row ? { id: row.dataset.at, off: row.getBoundingClientRect().top - edge } : null;
  };
  const atEnd = () => {
    asked.current = false;
    setFresh(false);
    if (waits.current.size) {
      waits.current.clear();
      redraw((n) => n + 1);
    }
  };
  // turn opens or closes a turn, whose line stays where it is: the view leaves the end for it.
  const turn = (id) => {
    if (!place.folds.delete(id)) place.folds.add(id);
    turned.current = true;
    stick.current = false;
    place.at = null;
    setPage((p) => ({ ...p }));
  };
  const note = () => {
    const was = last.current;
    mark();
    const { top, end } = last.current, below = end - top;
    // Only his own scroll up leaves the end. Where the end moved up too, the layout moved him.
    const up = top < was.top && end >= was.end;
    // Only his own scroll down, nearer to the end, comes back to it.
    if (stick.current ? up && below >= 2 : top > was.top && below < Math.min(48, was.end - was.top)) stick.current = !stick.current;
    if (stick.current) atEnd();
    settle();
  };
  // show leaves the end before it moves the view: the scroll event comes only later, and none does when
  // the card is in view already.
  const show = (id) => {
    const card = box.current?.querySelector(id ? '[data-at="' + CSS.escape(id) + '"] .card' : ".card.warn-edge");
    if (!card) return;
    asked.current = true;
    stick.current = false;
    back.current = null;
    // Its answer too, when it is longer than the view.
    const yes = card.querySelector("button");
    card.scrollIntoView({ block: "center" });
    yes?.scrollIntoView({ block: "nearest" });
    yes?.focus({ preventScroll: true });
    mark();
    settle();
  };
  const toEnd = () => { stick.current = true; atEnd(); box.current.scrollTop = box.current.scrollHeight; };
  if (moves) moves.current = { show, sent: () => { asked.current = false; }, end: toEnd };

  const earlier = async () => {
    const of = drawn.current;
    setLoading(true);
    const res = await api(before(page.older));
    setLoading(false);
    if (of !== drawn.current) return;
    if (!res.ok) {
      back.current = null;
      return res.status === 403 ? drop(res.data) : toast(res.data.why);
    }
    grown.current = box.current.scrollHeight;
    stick.current = false;
    setPage((p) => p && { ...p, older: res.data.older, items: merge(res.data.items, p.items), cards: byTime(merge(res.data.cards, p.cards)) });
  };

  // A card older than the first entry shown waits for its page.
  const since = page?.older && Date.parse(page.items.find((i) => i.at)?.at), cards = page ? byTime([...page.cards, ...more_.filter((c) => !(Date.parse(c.at) < since))]) : [];
  let body, shown = page ? rows(page.items, cards) : [];
  const opened = new Set();
  if (turns) {
    const hidden = new Set();
    shown = turnsOf(shown, live).filter(({ turn: t }) => {
      if (!t) return true;
      if (place.folds.has(t.id)) t.did.forEach((r) => opened.add(r));
      // The place he comes back to stays too.
      else if (waits.current.has(t.id) || place.at && t.did.some((r) => idOf(r) === place.at.id)) return waits.current.add(t.id), false;
      else t.did.forEach((r) => hidden.add(r));
      return true;
    }).filter((r) => !hidden.has(r));
  }
  if (over) {
    body = html`<${Empty} title=${over.why}><p>${over.step}</p><div class="actions"><${Btn} kind="ghost sm" onClick=${() => { setOver(null); setAgain((n) => n + 1); }}>Try again<//>${more}</div><//>`;
  } else if (!page) {
    body = html`<p class="muted" role="status">${state === "waiting" ? "Waiting for munsu serve…" : "Reading the conversation…"}</p>`;
  } else {
    body = html`
      ${page.older && html`<${Btn} kind="ghost sm" disabled=${loading} onClick=${earlier}>${loading ? "Reading…" : "Show earlier"}<//>`}
      ${page.unavailable
        ? html`<${Empty} title=${page.unavailable.why}><p>${page.unavailable.step}</p>${page.unavailable.terminal && more}<//>`
        : html`<p class="muted redacted">munsu redacts likely credentials here and can miss some.</p>`}
      ${!page.unavailable && !page.items.length && !cards.length && empty}
      ${shown.map((r, i, all) => {
        const id = idOf(r);
        if (r.turn) return html`<div class="entry" key=${id} data-at=${id}><${Turn} turn=${r.turn} open=${place.folds.has(id)} onClick=${() => turn(id)} /></div>`;
        return html`<div class=${opened.has(r) ? "entry did" : "entry"} key=${id} data-at=${id}>${r.steps ? html`<${Steps} items=${r.steps} folds=${place.folds} waiting=${live && r.steps.at(-1) === page.items.at(-1)} broke=${all[i + 1]?.item?.type === "error"} />`
          : r.card ? draw(r.card) : html`<${Said} item=${r.item} name=${name} folds=${place.folds} yours=${yours} />`}</div>`;
      })}
      ${children}
      ${state === "waiting" && html`<p class="muted" role="status">The connection is lost; this may be out of date.</p>`}
      ${fresh && html`<${JumpLatest} onClick=${toEnd} />`}`;
  }
  return html`<div class="body log" ref=${box} tabindex="0" aria-label=${label} onScroll=${note}><div class="column">${body}</div></div>`;
}

// Conversation is a seat's conversation: { run, seat, visible, open, show }.
export function Conversation({ run, seat, visible, open, show }) {
  const mine = (c) => c.type === "mail" && short(c.from, run) === "lead" && short(c.to, run) === seat.name;
  return html`<${Talk} id=${[run.uuid, seat.name, seat.gen].join(" ")} visible=${visible} label=${"Conversation of " + run.id + "/" + seat.name} name=${seat.name} live=${run.live} own=${mine}
      params=${{ kind: "conversation", task: run.id, seat: seat.name, uuid: run.uuid, gen: seat.gen }}
      earlier=${(at) => `/tasks/${encodeURIComponent(run.id)}/seats/${encodeURIComponent(seat.name)}/conversation?${new URLSearchParams({ uuid: run.uuid, before: at })}`}
      draw=${(card) => html`<${Card} card=${card} run=${run} seat=${seat} open=${open} />`}
      more=${!seat.headless && html`<${Btn} kind="sm" onClick=${() => show("terminal")}>Open terminal<//>`}
      empty=${html`<${Empty} title="Nothing said yet"><p>${run.live ? "It shows here once the agent takes its first turn." : "The task stopped before anything was said."}</p><//>`}>
      ${run.live && seat.attention && html`<div class="card warn-edge" role="status"><div class="card-head"><${Icon} name="alert" /><b>${seat.name} ${seat.label || "needs you"}</b></div>
        <p class="muted">munsu flags what waits on you and answers no dialog.</p>
        ${!seat.headless && html`<div class="card-actions"><${Btn} kind="primary sm" onClick=${() => { show("terminal"); arrive(); }}>Answer in the terminal<//></div>`}</div>`}
      ${run.live && seat.undone && html`<div class="card warn-edge" role="status"><div class="card-head"><${Icon} name="alert" /><b>${seat.name} exited</b></div>
        <p class="muted">It left work undone.</p>
        <div class="card-actions"><${Btn} kind="primary sm" onClick=${() => restart(run, seat, false)}>Restart…<//></div></div>`}
    <//>`;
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
    <div><b id="paired-label">Paired devices read conversations and use chats</b>
      <p class="muted" id="paired-help">Off: conversations and chats are shown only on the machine that runs munsu. On: a paired device can also tell your lead agent what to do, and that agent runs here with all your rights. Seat terminals and munsu mail stay visible to paired devices either way, and can show the same words. Redaction can miss things.</p>
      ${access && !access.may_change && html`<p class="muted">Change this on the machine that runs munsu.</p>`}
      ${failed && html`<p class="warn" role="alert">${failed.why}. ${failed.step}</p>`}
    </div>
    <button type="button" class="switch" role="switch" aria-checked=${String(!!access?.paired_devices)} aria-labelledby="paired-label" aria-describedby="paired-help" disabled=${!access?.may_change} onClick=${flip}></button>
  </div>`;
}
