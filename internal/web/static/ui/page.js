// A page's own content, which serve renders, as a tab shows it. htmx sends its forms and refreshes
// and swaps the answers in; this module loads the page, gives the tab its own ids, opens links as
// tabs, follows journals and keeps the workflow editor's draft.
import { html, admitted, request, useChannel, useState, useEffect, useLayoutEffect, useMemo, useRef } from "./lib.js";
import { Outcome, Btn, toast } from "./kit.js";
import { Graph } from "./graph.js";

const { htmx } = window;
const HEAD = { Accept: "text/html", "X-Requested-With": "munsu" };
const bare = (path) => path.split("#")[0];

// htmx acts on an answer's headers before any event of its own reaches a listener here when the
// asking element is gone, so the principal is checked on the request itself, as its headers arrive.
document.addEventListener("htmx:beforeRequest", (e) => {
  const { xhr, elt } = e.detail;
  xhr.addEventListener("readystatechange", () => {
    if (xhr.readyState === 2 && !admitted(xhr.status, xhr.getResponseHeader("X-Munsu-Principal"))) xhr.onload = null;
  });
  // htmx fires an answer's HX-Trigger on the asking element. From one that a refresh replaced
  // meanwhile it reaches no list, which would keep the state from before the action: it goes to
  // the lists at once, since the next click may be on one of them.
  xhr.addEventListener("load", () => {
    if (xhr.onload && !elt.isConnected && xhr.getResponseHeader("HX-Trigger") === "journal") htmx.trigger(document.body, "journal");
  });
});

// journal has the pages on screen refresh what a journal's event may have changed, soon and once.
let soon = 0;
function journal() {
  clearTimeout(soon);
  soon = setTimeout(() => htmx.trigger(document.body, "journal"), 400);
}

const REFS = new Set(["for", "form", "list", "headers", "aria-labelledby", "aria-describedby", "aria-controls", "aria-owns", "aria-details", "aria-errormessage", "aria-activedescendant", "aria-flowto"]);
const SELECTORS = new Set(["hx-target", "hx-select", "hx-select-oob", "hx-disabled-elt", "hx-include", "hx-indicator", "hx-sync"]);

// owned gives every id under root the prefix of one tab, and with it all that names an id: pages
// share ids, and htmx, a label, a field's list and a link look them up in the whole document. All
// of serve's markup passes here before the document or htmx sees it. A posted name or value is
// never touched.
function owned(root, prefix) {
  for (const el of root.querySelectorAll("*")) for (const { name, value } of [...el.attributes]) {
    let to = value;
    if (name === "id") to = prefix + value;
    else if (REFS.has(name)) to = value.split(/\s+/).filter(Boolean).map((id) => prefix + id).join(" ");
    else if (SELECTORS.has(name)) to = value.replace(/#(?=[A-Za-z])/g, "#" + prefix);
    else if (name === "href" && /^#./.test(value)) to = "#" + prefix + value.slice(1);
    else if (value.startsWith("url(#")) to = "url(#" + prefix + value.slice(5);
    if (to !== value) el.setAttribute(name, to);
  }
  return root;
}

const parsed = (text, prefix) => owned(new DOMParser().parseFromString(text, "text/html").body, prefix);

// asked is whether a person sent a request. A poll, a load and a refresh by this module carry no
// event, and a journal's is its own.
const asked = (detail) => ["submit", "click"].includes(detail.requestConfig.triggeringEvent?.type);

let made = 0;

class Content {
  constructor(box) {
    this.box = box;
    this.prefix = "t" + ++made + "__";
    this.on = {};
    this.path = "";
    this.stop = new AbortController();
    this.turn = 0;
    this.sig = null;
    this.visible = false;
    this.closed = false;
    // held is the focus each request on its way gives back, by its xhr: a refresh may be answered
    // before what a person sent.
    this.held = new WeakMap();
    this.graph = new Graph(box);
  }

  own(id) { return id && this.prefix + id; }
  part(id) { return this.box.querySelector("#" + this.own(id)); }

  async load(path) {
    const turn = ++this.turn;
    this.path = path;
    const { res, aborted } = await request(bare(path), { headers: HEAD, signal: this.stop.signal });
    if (turn !== this.turn || aborted) return;
    // An answer cut off on its way is none.
    const text = res && await res.text().catch(() => ""), main = text && parsed(text, this.prefix).querySelector("main");
    if (turn !== this.turn || this.stop.signal.aborted) return;
    if (!main) return this.on.failed();
    this.sig = null;
    this.box.replaceChildren(...main.childNodes);
    this.on.shown(main.dataset.page || "");
    htmx.process(this.box);
    this.graph.drawn(true);
    this.settle();
    this.jump(this.own(this.path.split("#")[1]));
  }

  // renew loads the page for a new run of its task, once for all that tell of it.
  async renew() {
    if (this.renewing) return;
    this.renewing = true;
    try {
      await this.load(this.path);
    } finally {
      this.renewing = false;
    }
  }

  // follows loads the workflow in the editor again when its file changed, as change says, unless
  // that would lose what is typed or an action on its way. Where he was in it stays.
  follows(change) {
    const form = this.part("editor");
    if (!change.querySelector("[data-loads]") || form.hasAttribute("data-dirty") || form.elements.newvar.value || form.querySelector("fieldset").disabled) return false;
    const at = document.activeElement, id = this.box.contains(at) && at.id, old = this.box.querySelector("[data-diagram]"), place = old && [old.scrollLeft, old.scrollTop];
    this.load(this.path).then(() => {
      const now = this.box.querySelector("[data-diagram]");
      if (now && place) [now.scrollLeft, now.scrollTop] = place;
      if (id && document.activeElement === document.body) this.box.querySelector("#" + CSS.escape(id))?.focus({ preventScroll: true });
      if (this.part("editor")) toast("The workflow's file changed, and shows as it is now.");
    });
    return true;
  }

  jump(id) {
    const to = id && this.box.querySelector("#" + CSS.escape(id));
    if (!to) return;
    to.scrollIntoView({ block: "start" });
    if (!to.hasAttribute("tabindex")) to.tabIndex = -1;
    to.focus({ preventScroll: true });
  }

  // show says whether the tab is on screen: one that is not asks for no refresh, and one that comes
  // back asks for all of its own at once.
  show(visible) {
    const back = visible && !this.visible;
    this.visible = visible;
    if (back) for (const el of this.box.querySelectorAll("[hx-get][hx-trigger*='every '], [hx-get][hx-trigger*=journal], [hx-get][hx-trigger=load]")) htmx.ajax("GET", el.getAttribute("hx-get"), { source: el });
  }

  // ignores is all a closed tab does with htmx: it asks for nothing more and drops an answer still
  // on its way. What a person sent is not stopped, since serve may have done it already.
  ignores(e) {
    if (e.type === "htmx:beforeRequest") e.preventDefault();
    if (e.type === "htmx:beforeSwap") e.detail.shouldSwap = false;
  }

  asks(e) {
    const a = document.activeElement;
    if (!asked(e.detail)) {
      if (!this.visible || document.hidden) e.preventDefault();
      return;
    }
    // What a request disables loses the focus, so an answer to a person gives it back.
    if (this.box.contains(a)) this.held.set(e.detail.xhr, { el: a, caret: a.selectionStart != null ? [a.selectionStart, a.selectionEnd] : null });
  }

  // swaps readies an answer. htmx leaves a refusal out; serve's say why and what next, so they show
  // as an answer does.
  swaps(e) {
    const d = e.detail, { xhr, target } = d;
    if (!(xhr.getResponseHeader("Content-Type") || "").startsWith("text/html")) return;
    if (this.composing && !asked(d)) {
      d.shouldSwap = false;
      return;
    }
    if (xhr.status >= 400) {
      d.shouldSwap = true;
      d.isError = false;
    }
    const body = parsed(d.serverResponse, this.prefix);
    // A refresh with another run's section would put its forms in a page that is still the old one's.
    const uuid = (el) => el.querySelector("[data-uuid]")?.dataset.uuid, had = uuid(this.box), now = uuid(body);
    if (had && now && had !== now) {
      d.shouldSwap = false;
      this.renew();
      return;
    }
    if (target.matches("[data-change]")) {
      if (this.follows(body)) {
        d.shouldSwap = false;
        return;
      }
      // The notice stands at the top, which may be out of sight of the step he edits.
      const told = body.querySelector("[data-changed]");
      if (told && !target.querySelector("[data-changed]")) toast(told.firstChild.data.trim());
    }
    // A parser drops the first newline of these, and htmx parses this text again.
    for (const el of body.querySelectorAll("textarea, pre")) if (el.textContent[0] === "\n") el.prepend("\n");
    d.serverResponse = body.innerHTML;
    const box = target.querySelector("[data-diagram]"), a = document.activeElement;
    this.scrolled = box && [box.scrollLeft, box.scrollTop];
    if (target.contains(a) && !a.id && !this.held.has(xhr)) this.held.set(xhr, { el: a });
    const to = xhr.getResponseHeader("HX-Replace-Url");
    if (to) {
      this.path = to;
      this.on.moved(to);
    }
  }

  swapped(e) {
    const box = this.box.querySelector("[data-diagram]"), slot = e.detail.target, held = this.held.get(e.detail.xhr);
    if (box && this.scrolled) [box.scrollLeft, box.scrollTop] = this.scrolled;
    this.scrolled = null;
    this.graph.drawn();
    this.settle();
    if (held && document.activeElement === document.body) {
      const { el, caret } = held;
      const same = el.isConnected ? el : el.id ? this.box.querySelector("#" + CSS.escape(el.id))
        : [...this.box.querySelectorAll(el.tagName)].find((x) => x.getAttribute("href") === el.getAttribute("href") && x.name === el.name && x.textContent === el.textContent);
      same?.focus({ preventScroll: true });
      if (same && caret && same.setSelectionRange) try { same.setSelectionRange(...caret); } catch { /* not a text field */ }
    }
    // The block a confirm arrives in takes the focus, so one Tab reaches it, but never from a field
    // being typed in. Not its button: a held Enter would press that too.
    const confirm = asked(e.detail) && slot?.querySelector(".outcome form button")?.closest(".outcome");
    if (confirm && !document.activeElement?.matches("input:not([type=submit]), textarea, select")) {
      confirm.tabIndex = -1;
      confirm.focus();
    }
    const said = [slot, this.part("editor-outcome")].find((x) => x && /(__|-)outcome$/.test(x.id) && x.firstElementChild);
    if (said && asked(e.detail)) said.firstElementChild.scrollIntoView({ block: "nearest" });
  }

  // unanswered says that serve took nothing, for what a person sent.
  unanswered(e) {
    const { elt } = e.detail;
    if (!asked(e.detail)) return;
    const slot = this.part("editor-outcome") || (e.detail.target !== elt && e.detail.target);
    if (!slot) return;
    slot.replaceChildren(cell("p", "note warn", "munsu serve did not take that; what you typed is still here. Try again."));
    slot.firstElementChild.scrollIntoView({ block: "nearest" });
  }

  // settle runs after each change. data-sig changes with the state a page's outcomes answer to, so
  // one made stale goes; once the task stopped, so do the forms only a live task takes.
  settle() {
    const signed = this.box.querySelector("[data-sig]"), now = signed?.dataset.sig;
    if (signed && this.sig !== null && now !== this.sig) this.box.querySelectorAll(".outcome-slot [data-stale]").forEach((x) => x.remove());
    if (signed) this.sig = now;
    const task = this.part("task-state"), inbox = this.part("inbox");
    if (task && !("live" in task.dataset) || inbox && "ended" in inbox.dataset) this.box.querySelectorAll("[data-live-only]").forEach((x) => x.remove());
    this.on.settled();
  }

  // A page's filters change the tab's address; every other form is htmx's.
  submit(e) {
    const form = e.target;
    if (form.method !== "get") return;
    e.preventDefault();
    const q = new URLSearchParams([...new FormData(form, e.submitter)].filter(([, v]) => v));
    this.on.go(form.getAttribute("action") + (q.size ? "?" + q : ""));
  }

  click(e) {
    if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
    const a = e.target.closest("a[href]"), href = a?.getAttribute("href");
    if (!a || a.target || !/^[/#](?!\/)/.test(href)) return;
    e.preventDefault();
    if (href[0] === "#") this.jump(href.slice(1));
    else if (new URL(href, location.origin).pathname === new URL(this.path, location.origin).pathname) this.on.go(href);
    else this.on.open(href, e.altKey ? "beside" : undefined);
  }

  // The workflow editor's draft lives only in the page.
  touched(e) {
    const form = this.part("editor");
    if (!form?.contains(e.target) || e.target.name === "newvar") return;
    form.setAttribute("data-dirty", "");
    const note = form.querySelector("[data-unsaved]");
    if (note) note.hidden = false;
    // An Undo keeps the name.
    if (e.target.name !== "formula") this.graph.touched();
    this.on.settled();
  }
}

function cell(tag, cls, text) {
  const el = document.createElement(tag);
  el.className = cls;
  el.textContent = text;
  return el;
}

// when is ev's time as serve's pages show it: its local time, zone minutes from UTC.
function when(at, zone) {
  if (isNaN(at)) return "";
  const local = new Date(at.getTime() + zone * 60000).toISOString(), off = Math.abs(zone), two = (n) => String(n).padStart(2, "0");
  return local.slice(0, 10) + " " + local.slice(11, 19) + " " + (zone < 0 ? "-" : "+") + two(Math.floor(off / 60)) + ":" + two(off % 60);
}

function row(ev, zone) {
  const li = cell("li", "journal-row", ""), at = new Date(ev.time);
  li.dataset.seq = String(ev.seq);
  const time = cell("time", "journal-time", when(at, zone));
  time.dateTime = ev.time;
  li.append(time, cell("span", "journal-kind", ev.kind));
  const who = [ev.seat, ev.round && "round " + ev.round, ev.exchange].filter(Boolean);
  if (who.length) li.append(cell("span", "journal-who", who.join(" · ")));
  if (ev.detail) li.append(cell("span", "journal-detail", ev.detail));
  return li;
}

// followed is the journal a page asks to follow: a run's, or every run's.
function followed(box) {
  const el = box.querySelector("[data-events], [data-activity]:not([data-activity=''])");
  if (!el) return null;
  const kind = el.dataset.events ? "journal" : "activity", url = new URL(el.dataset.events || el.dataset.activity, location.origin), q = url.searchParams;
  q.delete("follow");
  return { el, kind, task: kind === "journal" ? decodeURIComponent(url.pathname.split("/")[2]) : "", uuid: q.get("uuid") || "", query: kind === "journal" ? "" : q.toString() };
}

// Page shows the page at path: { path, visible, beat, run, open, go, moved, onTitle, onDirty }. go
// changes this tab's address, moved says that it changed already, beat is any value that changes
// when the home did, and run is the uuid of the live run the address means, "" for none.
export function Page({ path, was, visible, beat, run, open, go, moved, onTitle, onDirty }) {
  const box = useRef(null), content = useRef(null);
  const [state, setState] = useState("loading");
  const [log, setLog] = useState(null);
  const [tries, again] = useState(0);
  const c = () => content.current;

  useLayoutEffect(() => {
    const made = content.current = new Content(box.current);
    const el = box.current, bind = { "htmx:configRequest": (e) => made.graph.sends(e), "htmx:beforeRequest": (e) => made.asks(e), "htmx:beforeSwap": (e) => made.swaps(e), "htmx:afterSettle": (e) => made.swapped(e),
      "htmx:sendError": (e) => made.unanswered(e), "htmx:responseError": (e) => made.unanswered(e), submit: (e) => made.submit(e), click: (e) => { made.graph.click(e); made.click(e); }, keydown: (e) => made.graph.key(e),
      pointerdown: (e) => made.graph.down(e), pointermove: (e) => made.graph.move(e), pointerup: (e) => made.graph.up(e), pointercancel: (e) => made.graph.up(e), input: (e) => made.touched(e), change: (e) => made.touched(e),
      compositionstart: () => { made.composing = true; }, compositionend: () => { made.composing = false; } };
    for (const [k, f] of Object.entries(bind)) el.addEventListener(k, (e) => (made.closed ? made.ignores(e) : f(e)));
    return () => {
      made.closed = true;
      made.stop.abort();
      onDirty(false);
    };
  }, []);
  useLayoutEffect(() => {
    Object.assign(c().on, { open, go, moved, failed: () => setState("failed"),
      shown: (title) => { setState("shown"); if (title) onTitle(title); },
      settled: () => {
        onDirty(!!box.current.querySelector("form[data-dirty]"));
        const f = followed(box.current);
        setLog((was) => (was?.el === f?.el ? was : f && { ...f, last: 0, seen: new Set([...f.el.querySelectorAll("[data-run]")].map((li) => li.dataset.run + ":" + li.dataset.seq)) }));
      } });
  });
  // A new start of a stopped id is another run, which the old one's sections never show: the page is
  // loaded again for it, once if the address changed too. A journal names the run it is of; any other
  // page is of the last one here.
  const seen = useRef({});
  useEffect(() => {
    const last = seen.current, had = log?.uuid || last.run, other = run && had && had !== run;
    seen.current = { path, tries, run: run || last.run };
    if (path === last.path && tries === last.tries) {
      if (other) c().renew();
      return;
    }
    // was is this page's address with the uuid its live run does not need.
    if (tries === 0 && !other && c().path && (bare(c().path) === bare(path) || was && bare(c().path) === bare(was))) {
      c().path = path;
      c().jump(c().own(path.split("#")[1]));
      return;
    }
    if (state === "failed") setState("loading");
    c().load(path);
  }, [path, tries, run]);
  useLayoutEffect(() => c().show(visible), [visible]);
  useEffect(() => { if (visible) journal(); }, [beat]);

  // The journal is replayed from the last event shown each time it is followed again.
  const follow = useMemo(() => visible && log && { kind: log.kind, task: log.task, uuid: log.uuid, query: log.kind === "journal" ? "after=" + log.last : log.query }, [visible, log]);
  const note = (text) => {
    const list = log.el.querySelector("ol");
    if (![...log.el.querySelectorAll("p.note")].some((p) => p.textContent === text)) list.before(cell("p", "note warn", text));
  };
  const live = useChannel(follow || null, {
    event: ({ event, data: ev }) => {
      const list = log.el.querySelector("ol");
      if (event === "gap" || event === "resync") return note(ev.note);
      if (typeof ev.seq !== "number") return;
      if (log.kind === "journal") {
        if (ev.seq <= log.last) return;
        log.last = ev.seq;
        list.append(row(ev, Number(log.el.dataset.zone)));
        journal();
        return;
      }
      const key = ev.uuid + ":" + ev.seq;
      if (log.seen.has(key)) return;
      log.seen.add(key);
      const li = row(ev, Number(log.el.dataset.zone)), a = cell("a", "link mono", ev.task);
      li.dataset.run = ev.uuid;
      a.href = "/tasks/" + encodeURIComponent(ev.task) + "?uuid=" + encodeURIComponent(ev.uuid);
      li.firstChild.after(a);
      list.prepend(li);
      log.el.querySelector("[data-none]")?.remove();
    },
    refused: ({ why, step }) => note(why + (step ? "; " + step : "")),
  });
  useEffect(() => {
    const el = log?.el.querySelector("[data-status]");
    if (el) el.textContent = { live: "live", waiting: "reconnecting", ended: log.kind === "journal" ? "stopped" : "ended" }[live] || "connecting";
  }, [log, live]);

  return html`<div class="body">
    ${state === "loading" && html`<p class="page-wait muted" role="status">Loading…</p>`}
    ${state === "failed" && html`<div class="page-wait"><${Outcome} data=${{ kind: "error", title: "This page did not load", step: "check that munsu serve runs, then try again" }} /><${Btn} onClick=${() => again((n) => n + 1)}>Try again<//></div>`}
    <div class="page" ref=${box} hidden=${state !== "shown"}></div>
  </div>`;
}
