// The workspace's common parts: icons, agent marks, buttons, outcomes, and the menu, dialog and
// toast that any module opens and the shell draws once.
import { html, useState, useEffect, useLayoutEffect, useRef } from "./lib.js";

const ICONS = {
  search: 'M7 2.5a4.5 4.5 0 1 0 0 9 4.5 4.5 0 0 0 0-9M10.5 10.5 14 14',
  plus: 'M8 3v10M3 8h10',
  chev: 'M6 4l4 4-4 4',
  back: 'M10 3 5 8l5 5',
  down: 'M4 6l4 4 4-4',
  close: 'M4 4l8 8M12 4l-8 8',
  side: 'M2.5 3h11v10h-11zM6 3v10',
  panel: 'M2.5 3h11v10h-11zM10 3v10',
  splitR: 'M2.5 3h11v10h-11zM8 3v10',
  splitD: 'M2.5 3h11v10h-11zM2.5 8h11',
  beside: 'M9 3h4.5v10H9zM2 8h5M5 5.5 7.5 8 5 10.5',
  more: 'M3 8h.3M7.85 8h.3M12.7 8h.3',
  check: 'M3.5 8.5 6.5 11.5 12.5 4.5',
  alert: 'M8 2 14.5 13.5h-13zM8 6.5v3M8 11.5v.1',
  flow: 'M5.5 2.5h5v3h-5zM2 10.5h4.5v3H2zM9.5 10.5H14v3H9.5zM8 5.5V8M4.25 10.5V8h7.5v2.5',
  clock: 'M8 2.5a5.5 5.5 0 1 0 0 11 5.5 5.5 0 0 0 0-11M8 5v3.2l2.2 1.3',
  pulse: 'M1.5 8.5H4l2-5 4 9 2-4h2.5',
  cost: 'M8 1.8v12.4M11 4.3H6.6a1.9 1.9 0 0 0 0 3.8h2.8a1.9 1.9 0 0 1 0 3.8H5',
  inbox: 'M2.5 9.5 4.5 3h7l2 6.5V13h-11zM2.5 9.5H6l.8 1.6h2.4l.8-1.6h3.5',
  device: 'M4.5 1.8h7v12.4h-7zM7 12h2',
  gear: 'M8 5.8a2.2 2.2 0 1 0 0 4.4 2.2 2.2 0 0 0 0-4.4M8 1.8v2M8 12.2v2M1.8 8h2M12.2 8h2M3.6 3.6 5 5M11 11l1.4 1.4M3.6 12.4 5 11M11 5l1.4-1.4',
  tasks: 'M2.5 3.5h4v4h-4zM2.5 10h4v3h-4zM9 4.5h4.5M9 11.5h4.5',
  term: 'M2.5 3h11v10h-11zM5 6l2 2-2 2M8.5 10.5H11',
  chat: 'M2.5 3h11v8H7l-3 2.5V11H2.5z',
  file: 'M4 2h5l3 3v9H4zM9 2v3h3',
  pin: 'M5.5 2.5h5l-.8 4 2.3 2.5H4l2.3-2.5zM8 9v4.5',
  clip: 'M11.5 6.5 7 11a1.8 1.8 0 0 1-2.600-2.600l5-5a2.800 2.800 0 0 1 4 4l-5.200 5.200a4 4 0 0 1-5.600-5.600L7 2.600',
  send: 'M8 13V3M4 7l4-4 4 4',
  stop: 'M5 5h6v6H5z',
  grow: 'M9.5 2.5h4v4M13.5 2.5 9 7M6.5 13.5h-4v-4M2.5 13.5 7 9',
  branch: 'M5 2.5v11M5 10c4 0 6-1.5 6-4.5M11 2.5v3',
};

export const Icon = ({ name }) => html`<svg viewBox="0 0 16 16" class=${"i i-" + name} aria-hidden="true"><path d=${ICONS[name]} /></svg>`;

// Name is a name that may be cut: of "formula · step", the step after the last dot stays, and the
// formula before it is cut first. A seat that follows, " / seat", may be cut too.
export function Name({ text }) {
  const at = text.lastIndexOf(" · ");
  if (at < 0) return text;
  const tail = text.slice(at + 3), seat = tail.indexOf(" / ");
  return html`<span class="nm"><span>${text.slice(0, at)}</span><span class="step"><span class="dot-sep"> · </span>${seat < 0 ? tail : tail.slice(0, seat)}</span>${seat >= 0 && html`<span>${tail.slice(seat)}</span>`}</span>`;
}

// A harness has its own drawn mark, and a state's badge differs in shape as well as in colour.
const KIND = {
  claude: 'M8 2.8 13.2 8 8 13.2 2.8 8z',
  pi: 'M8 3a5 5 0 1 0 0 10A5 5 0 0 0 8 3M8 7v2',
  codex: 'M8 3.2 13.4 12.6H2.6z',
  task: 'M3.5 3.5h9v9h-9zM6 8.2l1.5 1.5L10.5 6.5',
  other: 'M4 4h8v8H4z',
};
const STATE = {
  running: ["run", "M8 2.5a5.5 5.5 0 1 1-5.5 5.5"],
  starting: ["run", "M8 2.5a5.5 5.5 0 1 1-5.5 5.5"],
  waiting: ["warn", "M8 3.5v5.5M8 12.3v.2"],
  done: ["ok", "M4 8.3 6.8 11 12 5.5"],
  idle: ["quiet", "M8 3a5 5 0 1 0 0 10A5 5 0 0 0 8 3"],
  unknown: ["quiet", "M5.8 6a2.2 2.2 0 1 1 3.200 2c-.7.4-1 .9-1 1.6M8 12.5v.2"],
  ended: ["quiet", "M5.5 5.5h5v5h-5z"],
  stopped: ["quiet", "M5.5 5.5h5v5h-5z"],
  exited: ["bad", "M5 5l6 6M11 5l-6 6"],
  bad: ["bad", "M5 5l6 6M11 5l-6 6"],
  queued: ["quiet", "M8 2.5a5.5 5.5 0 1 0 0 11 5.5 5.5 0 0 0 0-11"],
};
export const toneOf = (state) => (STATE[state] || STATE.unknown)[0];

// Badge is the shape of a state alone.
export function Badge({ state }) {
  const s = STATE[state] ? state : "unknown", [tone, d] = STATE[s];
  return html`<span class=${"badge " + tone + " " + s}><svg viewBox="0 0 16 16"><path d=${d} /></svg></span>`;
}

export function Mark({ kind, state, size }) {
  const k = KIND[kind] ? kind : "other";
  return html`<span class=${"mark " + k + (size ? " " + size : "")} aria-hidden="true">
    <svg viewBox="0 0 16 16" class="i"><path d=${KIND[k]} /></svg>
    <${Badge} state=${state} />
  </span>`;
}

// Btn is a button of class kind: primary, ghost, danger, sm, or several. A busy one does nothing
// and, unlike a disabled one, keeps the focus.
export const Btn = ({ kind = "", busy, onClick, children, ...rest }) => html`<button type="button" ...${rest} aria-disabled=${busy ? "true" : null} onClick=${busy ? (e) => e.preventDefault() : onClick} class=${"btn " + kind}>${children}</button>`;
export const IconBtn = ({ icon, label, class: cls = "", ...rest }) => html`<button type="button" aria-label=${label} title=${label} ...${rest} class=${"ib " + cls}><${Icon} name=${icon} /></button>`;
// The chip tones of a run, by the tone the tree gives it.
export const RUN_TONE = { live: "ok", bad: "bad", warn: "warn", notice: "run" };
// JumpLatest goes back to the newest of a view a reader scrolled up in, once something new came
// below. The caller places it.
export const JumpLatest = ({ onClick }) => html`<${Btn} kind="sm jump-latest" onClick=${onClick}><${Icon} name="down" />Jump to latest<//>`;
export const Chip = ({ tone = "quiet", children }) => html`<span class=${"chip " + tone}>${children}</span>`;
export const Empty = ({ title, children }) => html`<div class="empty"><p class="empty-title">${title}</p>${children}</div>`;

// Outcome is an action's answer, as api gives it: done, or refused with why and the next step.
// With take it takes the focus from the button that asked, which may be gone.
export function Outcome({ data, take }) {
  const ref = useRef(null);
  useLayoutEffect(() => {
    const at = document.activeElement;
    if (take && data && (at === document.body || at?.tagName === "BUTTON")) ref.current.focus();
  }, [data]);
  if (!data) return null;
  const done = data.kind === "done";
  return html`<div ref=${ref} tabindex=${take ? "-1" : null} class=${done ? "result" : "refusal"} role=${done ? "status" : "alert"}>
    ${data.title && html`<p><b>${data.title}</b></p>`}
    ${data.why && html`<p>${data.why}</p>`}
    ${(data.hint || data.step) && html`<p><b>Next step: </b>${data.hint || data.step}</p>`}
    ${data.hint && data.step && html`<p class="muted">Or in a terminal: ${data.step}</p>`}
    ${(data.lines || []).map((l) => html`<p class=${l.warn ? "warn" : ""}>${l.subject && html`<b>${l.subject} </b>`}${l.text}</p>`)}
    ${(data.warnings || []).map((w) => html`<p class="warn">${w}</p>`)}
  </div>`;
}

// The overlays: one menu, a stack of dialogs and one toast.
const over = { menu: null, dialogs: [], toast: "", draw: () => {}, lost: () => {} };
// onLostFocus sets what takes the focus when a dialog closes and what opened it is gone.
export const onLostFocus = (fn) => { over.lost = fn; };
let toastTimer = 0, dialogs = 0;

export function toast(text) {
  over.toast = text;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { over.toast = ""; over.draw(); }, 4000);
  over.draw();
}

// openMenu opens a menu at el. An item is { label, run, why, checked, count }, why disabling it and
// saying so, { head } for a title over those that follow, or null for a rule. at, a pointer event, opens it there instead.
export function openMenu(el, label, items, at) {
  over.menu = { el, label, items, at: at && { x: at.clientX, y: at.clientY } };
  over.draw();
}

// openDialog shows body, a function of close, in a dialog of class cls, and returns close.
export function openDialog(title, body, { cls = "", onClose } = {}) {
  const d = { id: ++dialogs, title, body, cls };
  d.close = () => {
    if (!over.dialogs.includes(d)) return;
    over.dialogs = over.dialogs.filter((x) => x !== d);
    over.draw();
    onClose?.();
  };
  over.dialogs = [...over.dialogs, d];
  over.draw();
  return d.close;
}
export function closeOverlays() {
  over.menu = null;
  for (const d of over.dialogs) d.close();
  over.draw();
}

// ask resolves to whether the person confirmed.
export function ask({ title, text, ok, danger }) {
  return new Promise((resolve) => {
    let said = false;
    openDialog(title, (close) => html`<p>${text}</p><div class="actions">
      <${Btn} kind="ghost" onClick=${close}>Cancel<//>
      <${Btn} kind=${danger ? "danger" : "primary"} data-autofocus onClick=${() => { said = true; close(); }}>${ok}<//>
    </div>`, { cls: "small-dlg", onClose: () => resolve(said) });
  });
}

function Menu({ menu }) {
  const ref = useRef(null);
  useLayoutEffect(() => {
    const m = ref.current, r = menu.at ? { top: menu.at.y, bottom: menu.at.y, right: menu.at.x + m.offsetWidth } : menu.el.getBoundingClientRect();
    m.showPopover?.();
    // Above what opened it where there is no room below, so it never lies under the pointer.
    const below = r.bottom + 4, above = r.top - 4 - m.offsetHeight, last = innerHeight - m.offsetHeight - 8;
    m.style.top = Math.max(8, below > last && above >= 8 ? above : Math.min(below, last)) + "px";
    m.style.left = Math.max(8, Math.min(r.right - m.offsetWidth, innerWidth - m.offsetWidth - 8)) + "px";
    m.querySelector("button:not(:disabled)")?.focus();
    const away = (e) => { if (!m.contains(e.target)) close(false); };
    document.addEventListener("pointerdown", away, true);
    return () => document.removeEventListener("pointerdown", away, true);
  }, [menu]);
  const close = (back = true) => {
    over.menu = null;
    over.draw();
    if (back && menu.el.isConnected) menu.el.focus();
  };
  const keys = (e) => {
    const all = [...ref.current.querySelectorAll("button:not(:disabled)")], i = all.indexOf(e.target);
    const to = { ArrowDown: (i + 1) % all.length, ArrowUp: (i + all.length - 1) % all.length, Home: 0, End: all.length - 1 }[e.key];
    if (to !== undefined) all[to]?.focus();
    else if (e.key === "Escape" || e.key === "Tab") close();
    else return;
    e.preventDefault();
    e.stopPropagation();
  };
  return html`<div id="menu" role="menu" popover="manual" aria-label=${menu.label} ref=${ref} onKeyDown=${keys}>
    ${menu.items.map((it) => it?.head ? html`<p class="side-label" role="presentation">${it.head}</p>` : it ? html`<button type="button" role=${it.checked === undefined ? "menuitem" : "menuitemradio"} aria-checked=${it.checked === undefined ? null : String(it.checked)} tabindex="-1" disabled=${!!it.why}
      onClick=${() => { close(); it.run(); }}><span>${it.label}</span>${it.why ? html`<small>${it.why}</small>` : it.checked ? html`<${Icon} name="check" />` : it.count ? html`<span class="count">${it.count}</span>` : null}</button>` : html`<hr />`)}
  </div>`;
}

// giving is true while a dialog gives the focus back, which is no move of the person's.
export let giving = false;
// modal opens dialog el and returns what ends it: the focus goes back once, to what had it, unless
// something else took it since.
export function modal(el) {
  const from = document.activeElement;
  el.showModal();
  return () => {
    const at = document.activeElement, ours = at === document.body || el.contains(at);
    // The rest of the page takes no focus while it is open. close() gives the focus back itself, but
    // in Chrome without the caret, so a text field that has the focus takes no keys.
    el.remove();
    if (!ours) return;
    giving = true;
    if (from?.isConnected && from !== document.body) from.focus();
    else over.lost();
    giving = false;
  };
}

function Dialog({ d }) {
  const ref = useRef(null);
  useLayoutEffect(() => {
    const el = ref.current, end = modal(el);
    (el.querySelector("[data-autofocus]") || el.querySelector("input, textarea, select, .list button"))?.focus();
    return end;
  }, []);
  return html`<dialog ref=${ref} class=${d.cls} aria-label=${d.title} onCancel=${(e) => { e.preventDefault(); d.close(); }}
    onClick=${(e) => { if (e.target === ref.current) d.close(); }}>
    <div class="dlg-body"><div class="dlg-head"><h2>${d.title}</h2><${IconBtn} icon="close" label="Close" onClick=${d.close} /></div>${d.body(d.close)}</div>
  </dialog>`;
}

export function Overlays() {
  const [, set] = useState(0);
  useEffect(() => { over.draw = () => set((n) => n + 1); }, []);
  return html`${over.dialogs.map((d) => html`<${Dialog} key=${d.id} d=${d} />`)}
    ${over.menu && html`<${Menu} menu=${over.menu} />`}
    <div id="toast" class=${over.toast ? "on" : ""} role="status" aria-live="polite">${over.toast}</div>`;
}
