// A seat's terminal: its screen comes over the window's stream as a "terminal" channel, and what
// is typed is posted to the view that channel names, in order, one batch at a time. A view's
// keys never move to another: when a view goes, what it had not sent is discarded.
import { html, useState, useRef, useEffect, api, useChannel } from "./lib.js";
import { Btn, Chip, JumpLatest, ask } from "./kit.js";
import { screen, keyBytes } from "./terminal-screen.js";

// BATCH is the most bytes one post types; serve refuses more.
const BATCH = 16 << 10;
const BATCH_MS = 25;
const KEYS = [["Ctrl", "ctrl"], ["Esc", "\x1b"], ["Tab", "\t"], ["^C", "\x03"], ["↑", "\x1b[A"], ["↓", "\x1b[B"], ["←", "\x1b[D"], ["→", "\x1b[C"], ["Enter", "\r"]];
const mac = /Mac|iP(hone|ad|od)/.test(navigator.platform);
const utf8 = new TextEncoder();

// sender posts to one view. refused is told why a batch typed nothing, and lost that a batch may
// or may not have arrived; either way what was queued is gone.
function sender({ view, input, leave }, refused, lost) {
  let queue = "", busy = false, timer = 0, over = false, held = false;
  const later = () => { if (!timer) timer = setTimeout(flush, BATCH_MS); };
  async function flush() {
    timer = 0;
    if (busy || !queue || over) return;
    let n = 0, bytes = 0;
    for (const ch of queue) {
      bytes += utf8.encode(ch).length;
      if (bytes > BATCH) break;
      n += ch.length;
    }
    const data = queue.slice(0, n);
    queue = queue.slice(n);
    busy = true;
    const res = await api(input, { form: { view, data } });
    busy = false;
    if (over) return;
    if (res.status === 204) {
      if (queue) later();
      return;
    }
    const dropped = queue !== "";
    queue = "";
    if (res.data?.refused) {
      held = true;
      refused(res.data.refused);
    } else lost(true, dropped);
  }
  return {
    type(data) {
      if (over || held) return;
      queue += data;
      later();
    },
    resume() { held = false; },
    get busy() { return busy; },
    get queued() { return queue !== ""; },
    stop() {
      if (over) return;
      over = true;
      queue = "";
      clearTimeout(timer);
      fetch(leave, { method: "POST", credentials: "same-origin", keepalive: true, body: new URLSearchParams({ view }) }).catch(() => {});
    },
  };
}

// Terminal is a seat's screen: { run, seat, visible, open, show }.
export function Terminal({ run, seat, visible }) {
  const tag = run.id + "/" + seat.name;
  const [info, setInfo] = useState(null);
  const [note, setNote] = useState(null);
  const [hold, setHold] = useState(false);
  const [ctrl, setCtrl] = useState(false);
  const [attempt, setAttempt] = useState(0);
  // over is set once the seat runs no process: the screen is its last one, or none was kept.
  const [over, setOver] = useState(null);
  // behind is set while newer output waits below a reader who scrolled up.
  const [behind, setBehind] = useState(false);
  // stopped is why this view is over until it is reopened: lost, or ended.
  const [stopped, setStopped] = useState("");
  const box = useRef(), rows = useRef(), field = useRef(), draw = useRef();
  // follow is whether the reader is at the newest output, which only their own scrolling changes:
  // a box that resizes keeps following.
  const now = useRef({ send: null, pending: null, frame: null, follow: true, ctrl: false, composing: false }).current;
  now.ctrl = ctrl;

  const selected = () => {
    const s = getSelection();
    return !s.isCollapsed && box.current?.contains(s.anchorNode);
  };
  // A reader who scrolled up or selected text keeps their place; the newest frame draws after.
  const show = (frame) => {
    if (!draw.current) return;
    if (now.frame && (!now.follow || selected())) {
      now.pending = frame;
      setBehind(!now.follow);
      return;
    }
    setBehind(false);
    now.pending = null;
    now.frame = frame;
    draw.current.draw(frame);
    // The field goes to the cursor but never past the rows, where it would add to what scrolls.
    const cursor = rows.current.querySelector(".term-cursor"), el = field.current;
    if (cursor && el) {
      el.style.left = Math.max(0, Math.min(cursor.offsetLeft, rows.current.offsetWidth - el.offsetWidth)) + "px";
      el.style.top = Math.max(0, Math.min(cursor.offsetTop, rows.current.offsetTop + rows.current.offsetHeight - el.offsetHeight)) + "px";
    }
    box.current.scrollTop = box.current.scrollHeight;
  };
  const catchUp = () => { if (now.pending && now.follow && !selected()) show(now.pending); };
  const latest = () => {
    getSelection().removeAllRanges();
    now.follow = true;
    catchUp();
    box.current.scrollTop = box.current.scrollHeight;
    box.current.focus({ preventScroll: true });
  };
  const scrolled = () => {
    const el = box.current;
    now.follow = el.scrollHeight - el.scrollTop - el.clientHeight < 4;
    catchUp();
  };

  const quit = (why) => {
    now.send?.stop();
    now.send = null;
    setStopped(why);
    setHold(false);
    setCtrl(false);
    if (field.current) field.current.value = "";
  };
  const lost = (sending, dropped) => {
    setNote({ why: (sending ? "Delivery of the last batch is unknown." : "Connection lost.") + (dropped ? " Queued keys discarded." : ""), reopen: true });
    quit("lost");
  };

  const state = useChannel(visible && !stopped ? { kind: "terminal", task: run.id, seat: seat.name, uuid: run.uuid, gen: seat.gen, try: attempt } : null, {
    view(v) {
      now.send?.stop();
      now.send = v.input ? sender(v, (no) => {
        setCtrl(false);
        setNote({ why: "Last batch refused. Queued keys discarded. " + no.why, step: no.step, resume: true });
      }, lost) : null;
      now.frame = null;
      now.follow = true;
      setHold(false);
      setNote(null);
      setOver(null);
      setInfo(v);
    },
    screen(f) {
      setNote((n) => (n && (n.resume || n.reopen) ? n : null));
      show(f);
    },
    // Called as the stream drops, before any queued batch can be due.
    lost() { if (now.send) lost(now.send.busy, now.send.queued); },
    // The seat's process ended. A restart is another generation, which mounts this anew.
    last(f) {
      now.frame = now.pending = null;
      draw.current?.clear();
      setBehind(false);
      show(f);
      const what = f.lines.length > 0 ? "Last screen munsu kept, not live." : f.unread ? "The screen munsu saved of this seat cannot be read; see the munsu serve logs." : "munsu kept no screen of this seat.";
      setOver({ kept: f.lines.length > 0, what, why: f.why, step: f.step });
      setInfo((i) => i && { ...i, input: "" });
      setNote(null);
      quit("ended");
    },
    typing: ({ typing }) => setHold(typing),
    notice: (n) => setNote((old) => (old?.resume ? old : n)),
    refused(n) {
      setBehind(false);
      now.frame = now.pending = null;
      draw.current?.clear();
      setInfo(null);
      setNote({ ...n, reopen: true });
      quit("ended");
    },
    end(n) {
      setNote(n);
      quit("ended");
    },
  });

  useEffect(() => {
    draw.current = screen(rows.current);
    const resized = new ResizeObserver(() => { if (now.follow && box.current) box.current.scrollTop = box.current.scrollHeight; });
    resized.observe(box.current);
    const gone = () => now.send?.stop();
    addEventListener("pagehide", gone);
    document.addEventListener("selectionchange", catchUp);
    return () => {
      resized.disconnect();
      removeEventListener("pagehide", gone);
      document.removeEventListener("selectionchange", catchUp);
      gone();
    };
  }, []);
  // A hidden tab has no view: what it queued goes with it.
  useEffect(() => {
    if (visible) return;
    now.send?.stop();
    now.send = null;
    setInfo(null);
    setHold(false);
    setCtrl(false);
  }, [visible]);

  const writable = !!info?.input && !stopped;
  const typing = writable && !note?.resume;
  const type = (data) => {
    if (now.ctrl) {
      const c = data.length === 1 ? data.toUpperCase().charCodeAt(0) : 0;
      if (c >= 64 && c <= 95) data = String.fromCharCode(c - 64);
      now.ctrl = false;
      setCtrl(false);
    }
    now.send?.type(data);
  };
  // Each new line of pasted text is an Enter in the seat, so it is asked first.
  const paste = async (text) => {
    // Ctrl is for the next key; a paste spends it.
    now.ctrl = false;
    setCtrl(false);
    text = text.replace(/\r\n?|\n/g, "\r");
    const to = now.send;
    const n = text.split("\r").length - 1;
    if (n && !(await ask({ title: "Paste " + (n + 1) + " lines?", text: "Each new line is pressed as Enter in " + tag + ".", ok: "Paste" }))) return;
    if (to && to === now.send) to.type(text);
    field.current?.focus();
  };
  // commit types what the field holds once no input method is still composing it.
  const commit = () => {
    const el = field.current;
    if (!el || now.composing || !el.value) return;
    const text = el.value;
    el.value = "";
    if (/[\r\n]/.test(text)) paste(text);
    else type(text);
  };
  const keydown = (e) => {
    // Ctrl with the backquote leaves the terminal, since Tab and Esc are the seat's.
    if (e.ctrlKey && e.code === "Backquote") {
      e.preventDefault();
      e.stopPropagation();
      box.current.focus();
      return;
    }
    if (e.shiftKey && (e.key === "PageUp" || e.key === "PageDown")) {
      e.preventDefault();
      box.current.scrollBy(0, (e.key === "PageUp" ? -0.9 : 0.9) * box.current.clientHeight);
      return;
    }
    // Ctrl C over text selected in this terminal copies it.
    if (e.ctrlKey && e.key === "c" && selected()) return;
    const bytes = typing && keyBytes(e, mac);
    if (bytes === null || bytes === false) return;
    e.preventDefault();
    e.stopPropagation();
    now.ctrl = false;
    setCtrl(false);
    now.send?.type(bytes);
  };
  const beforeinput = (e) => {
    if (e.isComposing || now.composing) return;
    const bytes = { deleteContentBackward: "\x7f", insertLineBreak: "\r", insertParagraph: "\r" }[e.inputType];
    if (e.inputType === "insertFromDrop") e.preventDefault();
    else if (bytes && !field.current.value) {
      e.preventDefault();
      type(bytes);
    }
  };
  const press = (key) => {
    if (now.composing) {
      field.current.blur();
      field.current.focus();
    }
    if (key === "ctrl") return setCtrl(!ctrl);
    setCtrl(false);
    now.send?.type(key);
  };

  const status = stopped === "lost" ? "disconnected" : stopped || (state === "waiting" ? "reconnecting" : state === "live" && info ? "live" : "connecting");
  return html`<div class="term-view">
    <div class="term-head">
      <span class="muted" data-term-status role="status">${status}</span>
      ${hold && html`<span data-term-hold><${Chip} tone="warn">on hold while you type<//></span>`}
      ${info?.headless && html`<span class="muted">run output</span>`}
    </div>
    ${over && html`<p class="term-over" role="status">${over.what} ${over.why}${over.step ? ". Next step: " + over.step : ""}</p>`}
    <div class="term-frame">
    <div class="term" hidden=${over && !over.kept} ref=${box} tabindex="0" role="log" aria-live="off" aria-label=${"Terminal of " + tag} data-term-screen
      onScroll=${scrolled}
      onKeyDown=${(e) => { if (e.key === "Enter" && e.target === box.current && writable) { e.preventDefault(); field.current.focus(); } }}
      onClick=${() => { if (writable && getSelection().isCollapsed) field.current.focus({ preventScroll: true }); }}>
      <div class=${"term-rows" + (writable ? " writable" : "")} ref=${rows}></div>
      ${writable && html`<textarea class="term-field" ref=${field} rows="1" tabindex="-1" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false"
        aria-label=${"Type into " + tag} aria-describedby=${"term-help-" + tag} readonly=${!typing}
        onKeyDown=${keydown} onBeforeInput=${beforeinput} onInput=${(e) => { if (!e.isComposing) commit(); }}
        oncompositionstart=${(e) => { now.composing = true; e.target.classList.add("composing"); }}
        oncompositionend=${(e) => { now.composing = false; e.target.classList.remove("composing"); commit(); }}
        onPaste=${(e) => { e.preventDefault(); if (typing) paste(e.clipboardData.getData("text/plain")); }}></textarea>`}
    </div>
    ${behind && html`<${JumpLatest} onClick=${latest} />`}
    </div>
    ${(note || info?.readOnly) && html`<div class="term-note" data-term-notice role="status">
      ${info?.readOnly && html`<p>Read-only. ${info.readOnly.why}. ${info.readOnly.step && "Next step: " + info.readOnly.step}</p>`}
      ${note && html`<p>${note.why}${note.step ? ". Next step: " + note.step : ""}</p>`}
      ${note?.resume && !stopped && html`<${Btn} onClick=${() => { now.send?.resume(); setNote(null); setTimeout(() => field.current?.focus()); }}>Resume typing<//>`}
      ${note?.reopen && html`<${Btn} onClick=${() => { setInfo(null); setNote(null); setStopped(""); setAttempt(attempt + 1); }}>Reopen terminal<//>`}
    </div>`}
    ${info?.input && html`<div class="keys">
      <div class="keybar" role="toolbar" aria-label="Keys">
        ${KEYS.map(([label, key]) => html`<${Btn} data-term-key=${label} disabled=${!typing} aria-pressed=${key === "ctrl" ? String(ctrl) : undefined}
          onMouseDown=${(e) => e.preventDefault()} onClick=${() => press(key)}>${label}<//>`)}
      </div>
      <p class="muted" id=${"term-help-" + tag}>Typing puts ${tag} on hold until a few seconds after the last key; the task journal records that you typed, never what. Enter on the screen starts typing; Ctrl + \` stops.</p>
    </div>`}
  </div>`;
}
