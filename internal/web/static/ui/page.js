// A page's own content, which serve renders, as a tab shows it. Its hx- attributes say what a form
// or a refresh asks for and where the answer goes; every lookup stays inside this tab, so the same
// page may be open twice. Markup is parsed apart from the page, where no script of it runs.
import { html, request, useChannel, useState, useEffect, useLayoutEffect, useMemo, useRef } from "./lib.js";
import { Outcome, Btn } from "./kit.js";

const HEAD = { Accept: "text/html", "X-Requested-With": "munsu" };
const bare = (path) => path.split("#")[0];
const parsed = (text) => new DOMParser().parseFromString(text, "text/html");
const typed = (el) => !!el && /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName);

class Content {
  constructor(box) {
    this.box = box;
    this.on = {};
    this.path = "";
    this.stop = new AbortController();
    this.due = new WeakMap();
    this.busy = new WeakSet();
    this.fired = new WeakSet();
    this.turn = 0;
    this.sig = null;
  }

  // at is the element of selector sel as el names it: "this", "next .x", "#id" or any other.
  at(el, sel) {
    if (!sel || sel === "this") return el;
    if (sel.startsWith("next ")) return [...this.box.querySelectorAll(sel.slice(5))].find((x) => el.compareDocumentPosition(x) & Node.DOCUMENT_POSITION_FOLLOWING);
    return this.box.querySelector(sel);
  }

  async load(path) {
    const turn = ++this.turn;
    this.path = path;
    const { res, aborted } = await request(bare(path), { headers: HEAD, signal: this.stop.signal });
    if (turn !== this.turn || aborted) return;
    if (!res) return this.on.failed();
    await this.whole(res, turn);
  }

  // whole shows a page res carries in place of this one.
  async whole(res, turn) {
    const text = await res.text();
    if (turn !== this.turn || this.stop.signal.aborted) return;
    const main = parsed(text).querySelector("main");
    if (!main) return this.on.failed();
    this.sig = null;
    this.box.replaceChildren(...main.childNodes);
    this.on.shown(main.dataset.page || "");
    this.settle();
    this.jump(this.path.split("#")[1]);
  }

  jump(id) {
    const to = id && this.box.querySelector("#" + CSS.escape(id));
    if (!to) return;
    to.scrollIntoView({ block: "start" });
    if (!to.hasAttribute("tabindex")) to.tabIndex = -1;
    to.focus({ preventScroll: true });
  }

  // send asks for url as el says and swaps the answer in. user is whether a person asked; a
  // refresh of their own does nothing over text being composed, and says nothing when it fails.
  async send(el, method, url, body, user) {
    if (this.busy.has(el)) return;
    this.busy.add(el);
    const active = document.activeElement;
    const off = user ? this.off(el) : [];
    const { res, aborted } = await request(url, { method, body, headers: { ...HEAD, "HX-Request": "true" }, signal: this.stop.signal });
    const text = res && (res.headers.get("Content-Type") || "").startsWith("text/html") ? await res.text() : null;
    this.busy.delete(el);
    for (const x of off) x.disabled = false;
    if (user && active?.isConnected && document.activeElement === document.body) active.focus({ preventScroll: true });
    if (aborted || this.stop.signal.aborted || !user && (!el.isConnected || this.composing)) return;
    const head = (k) => res?.headers.get(k);
    const target = this.at(el.isConnected ? el : null, head("HX-Retarget") || el.getAttribute("hx-target") || (el.isConnected ? "this" : "none"));
    if (text === null) {
      if (user) this.unanswered(el, target);
      return;
    }
    if (!target) return;
    const doc = parsed(text), sel = el.getAttribute("hx-select");
    const how = head("HX-Reswap") || el.getAttribute("hx-swap") || "innerHTML";
    this.swap(target, sel ? [...doc.querySelectorAll(sel)] : [...doc.body.childNodes], how.startsWith("outerHTML"));
    if (head("HX-Replace-Url")) {
      this.path = head("HX-Replace-Url");
      this.on.moved(this.path);
    }
    this.settle();
    if (user) this.said(target.isConnected ? target : this.box);
    if (head("HX-Trigger") === "journal") this.journal();
  }

  off(el) {
    const what = el.getAttribute("hx-disabled-elt");
    const all = !what ? [] : what.startsWith("find ") ? [...el.querySelectorAll(what.slice(5))] : [this.at(el, what)];
    const now = all.filter((x) => x && !x.disabled);
    for (const x of now) x.disabled = true;
    return now;
  }

  unanswered(el, target) {
    const slot = this.box.querySelector("#editor-outcome") || (target !== el && target) || el.querySelector(".outcome-slot");
    if (!slot) return;
    const p = document.createElement("p");
    p.className = "note warn";
    p.textContent = "munsu serve did not take that; what you typed is still here. Try again.";
    slot.replaceChildren(p);
    this.said(slot);
  }

  said(target) {
    const slot = [target, ...target.querySelectorAll(".outcome-slot")].find((x) => /(^|-)outcome$/.test(x.id) && x.firstElementChild);
    slot?.firstElementChild.scrollIntoView({ block: "nearest" });
  }

  // swap keeps what a person has in hand: a form marked hx-preserve, the focus and its caret, and
  // where a diagram was scrolled.
  swap(target, nodes, outer) {
    const active = target.contains(document.activeElement) ? document.activeElement : null;
    const caret = active && typed(active) && active.selectionStart != null ? [active.selectionStart, active.selectionEnd] : null;
    const box = target.querySelector("[data-diagram]"), was = box && [box.scrollLeft, box.scrollTop];
    const frag = document.createDocumentFragment();
    frag.append(...nodes);
    for (const el of frag.querySelectorAll("[hx-preserve][id]")) {
      const old = target.querySelector("#" + CSS.escape(el.id));
      if (old) el.replaceWith(old);
    }
    const first = frag.firstElementChild;
    if (outer) target.replaceWith(frag);
    else target.replaceChildren(frag);
    const now = outer ? first : target;
    const drawn = was && now?.querySelector("[data-diagram]");
    if (drawn) [drawn.scrollLeft, drawn.scrollTop] = was;
    if (!active || !now || document.activeElement === active) return;
    const same = active.isConnected ? active : active.id ? now.querySelector("#" + CSS.escape(active.id))
      : [...now.querySelectorAll(active.tagName)].find((x) => x.getAttribute("href") === active.getAttribute("href") && x.name === active.name && x.textContent === active.textContent);
    same?.focus({ preventScroll: true });
    if (same && caret && same.setSelectionRange) try { same.setSelectionRange(...caret); } catch { /* not a text field */ }
  }

  // settle runs after each change. data-sig changes with the state a page's outcomes answer to, so
  // one made stale goes; once the task stopped, so do the forms only a live task takes.
  settle() {
    const signed = this.box.querySelector("[data-sig]"), now = signed?.dataset.sig;
    if (signed && this.sig !== null && now !== this.sig) this.box.querySelectorAll(".outcome-slot [data-stale]").forEach((x) => x.remove());
    if (signed) this.sig = now;
    const task = this.box.querySelector("#task-state");
    if (task && !("live" in task.dataset) || this.box.querySelector("#inbox[data-ended]")) this.box.querySelectorAll("[data-live-only]").forEach((x) => x.remove());
    for (const el of this.box.querySelectorAll("[hx-trigger=load]")) if (!this.fired.has(el)) {
      this.fired.add(el);
      this.send(el, "GET", el.getAttribute("hx-get"));
    }
    this.on.settled();
  }

  // tick sends each refresh that is due; journal sends those an event asks for, soon.
  tick() {
    for (const el of this.box.querySelectorAll("[hx-trigger*='every ']")) {
      const every = 1000 * /every (\d+)s/.exec(el.getAttribute("hx-trigger"))[1], at = this.due.get(el);
      if (at === undefined || Date.now() < at) {
        if (at === undefined) this.due.set(el, Date.now() + every);
        continue;
      }
      this.due.set(el, Date.now() + every);
      this.send(el, "GET", el.getAttribute("hx-get"));
    }
  }

  journal() {
    clearTimeout(this.soon);
    this.soon = setTimeout(() => {
      for (const el of this.box.querySelectorAll("[hx-trigger*=journal]")) this.send(el, "GET", el.getAttribute("hx-get"));
    }, 400);
  }

  submit(e) {
    const form = e.target, action = form.getAttribute("action") || "";
    e.preventDefault();
    const body = new URLSearchParams(new FormData(form, e.submitter));
    if ((form.getAttribute("method") || "get").toLowerCase() === "get") {
      for (const [k, v] of [...body]) if (!v) body.delete(k, v);
      return this.on.go(action + (body.size ? "?" + body : ""));
    }
    if (form.hasAttribute("hx-post")) return this.send(form, "POST", form.getAttribute("hx-post"), body, true);
    return this.post(form, action, body);
  }

  async post(form, action, body) {
    if (this.busy.has(form)) return;
    this.busy.add(form);
    const turn = ++this.turn;
    const { res, aborted } = await request(action, { method: "POST", body, headers: HEAD, signal: this.stop.signal });
    this.busy.delete(form);
    if (res) await this.whole(res, turn);
    else if (!aborted) this.on.failed();
  }

  click(e) {
    if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
    const b = e.target.closest("button[hx-get]");
    if (b) return this.send(b, "GET", b.getAttribute("hx-get"), null, true);
    const a = e.target.closest("a[href]"), href = a?.getAttribute("href");
    if (!a || a.target || !/^[/#](?!\/)/.test(href)) return;
    e.preventDefault();
    if (href[0] === "#") this.jump(href.slice(1));
    else if (new URL(href, location.origin).pathname === new URL(this.path, location.origin).pathname) this.on.go(href);
    else this.on.open(href, e.altKey ? "beside" : undefined);
  }

  // The workflow editor's draft lives only in the page.
  touched(e) {
    const form = e.target.closest("#editor");
    if (!form || e.target.id === "new-var") return;
    form.setAttribute("data-dirty", "");
    const note = form.querySelector("[data-unsaved]");
    if (note) note.hidden = false;
    this.on.settled();
  }
}

function cell(tag, cls, text) {
  const el = document.createElement(tag);
  el.className = cls;
  el.textContent = text;
  return el;
}

function row(ev) {
  const li = cell("li", "journal-row", ""), at = new Date(ev.time);
  li.dataset.seq = String(ev.seq);
  const time = cell("time", "journal-time", isNaN(at) ? "" : at.toLocaleTimeString());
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

// Page shows the page at path: { path, visible, beat, open, go, moved, onTitle, onDirty }. go
// changes this tab's address, moved says that it changed already, and beat is any value that
// changes when the home did.
export function Page({ path, visible, beat, open, go, moved, onTitle, onDirty }) {
  const box = useRef(null), content = useRef(null);
  const [state, setState] = useState("loading");
  const [log, setLog] = useState(null);
  const [tries, again] = useState(0);
  const c = () => content.current;

  useLayoutEffect(() => {
    const made = content.current = new Content(box.current);
    const el = box.current, bind = { submit: (e) => made.submit(e), click: (e) => made.click(e), input: (e) => made.touched(e), change: (e) => made.touched(e),
      compositionstart: () => { made.composing = true; }, compositionend: () => { made.composing = false; } };
    for (const [k, f] of Object.entries(bind)) el.addEventListener(k, f);
    return () => {
      made.stop.abort();
      clearTimeout(made.soon);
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
  useEffect(() => {
    if (tries === 0 && c().path && bare(c().path) === bare(path)) {
      c().path = path;
      c().jump(path.split("#")[1]);
      return;
    }
    if (state === "failed") setState("loading");
    c().load(path);
  }, [path, tries]);
  useEffect(() => {
    if (!visible) return;
    c().tick();
    const timer = setInterval(() => document.hidden || c().tick(), 1000);
    return () => clearInterval(timer);
  }, [visible]);
  useEffect(() => { if (visible) c().journal(); }, [visible, beat]);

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
        list.append(row(ev));
        c().journal();
        return;
      }
      const key = ev.uuid + ":" + ev.seq;
      if (log.seen.has(key)) return;
      log.seen.add(key);
      const li = row(ev), a = cell("a", "link mono", ev.task);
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
