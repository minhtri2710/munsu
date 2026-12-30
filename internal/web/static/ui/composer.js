// The message box under a conversation: send, queue or steer, attached files, @ names and the
// stop of a running turn. It sends nothing again by itself.
import { html, api, principal, useEffect, useRef, useState, useMedia } from "./lib.js";
import { Icon, IconBtn, Mark, Chip, Outcome } from "./kit.js";
import { readDraft, writeDraft } from "./drafts.js";

export { clearDrafts } from "./drafts.js";

const MAX_BYTES = 10 << 20;
const MAX_FILES = 10;
const AT = /(^|\s)@([^\s@]*)$/;

// The boxes on screen, told of each send that went through: one mounted while its seat's send
// was pending still shows the text that has now gone.
const boxes = new Set();

// Composer sends a seat a message: { run, seat, visible, open, show }.
export function Composer({ run, seat, visible, show }) {
  const tag = run.id + "/" + seat.name;
  const base = "/tasks/" + encodeURIComponent(run.id) + "/seats/" + encodeURIComponent(seat.name) + "/";
  const coarse = useMedia("(pointer: coarse)");
  const [text, setText] = useState(() => readDraft(principal, run.uuid, seat.name));
  const [files, setFiles] = useState([]);
  const [state, setState] = useState(null);
  const [steer, setSteer] = useState(false);
  const [busy, setBusy] = useState(false);
  const [said, setSaid] = useState(null);
  const [sent, setSent] = useState(false);
  const [menu, setMenu] = useState(null);
  const [over, setOver] = useState(false);
  const [pressed, setPressed] = useState("");
  const [again, setAgain] = useState(0);
  const box = useRef(null), picker = useRef(null), alive = useRef(true), asked = useRef(0), ids = useRef(0), uploads = useRef(Promise.resolve());

  useEffect(() => () => { alive.current = false; }, []);
  useEffect(() => {
    const gone = (uuid, name, sent) => {
      if (uuid === run.uuid && name === seat.name) setText((now) => now === sent ? "" : now);
    };
    boxes.add(gone);
    return () => boxes.delete(gone);
  }, [run.uuid, seat.name]);

  // An answer about another generation of the seat is not used to steer or stop, and a choice to
  // steer ends with the generation it was made for.
  useEffect(() => setSteer(false), [seat.gen]);
  const current = state && state.gen === seat.gen ? state : null;
  // Busy is what the seat's hook or its session says; only the session proves a turn to stop.
  const running = seat.state === "running" || state?.turn?.state === "running";
  const steerable = running && !!current?.steer.ok;

  // A spawn holds the task's lock, so a send waits for its end. The tree says so until the first read.
  const starting = state ? !!state.starting : seat.state === "starting";

  // The turn and the notes change on their own, so they are read again while the box shows, and
  // sooner while a turn may be running or the agent starts.
  useEffect(() => {
    if (!visible || !run.live) return;
    let done = false, timer = 0;
    const read = async () => {
      let soon = false;
      if (!document.hidden) {
        const res = await api(base + "composer?uuid=" + encodeURIComponent(run.uuid));
        if (done) return;
        setState(res.ok ? res.data : { failed: res.data });
        soon = res.ok && res.data.starting && !document.hidden;
      }
      clearTimeout(timer);
      timer = setTimeout(read, soon ? 500 : running ? 2500 : 10000);
    };
    const shown = () => { if (!document.hidden) read(); };
    read();
    document.addEventListener("visibilitychange", shown);
    return () => { done = true; clearTimeout(timer); document.removeEventListener("visibilitychange", shown); };
  }, [visible, run.live, run.uuid, seat.gen, seat.state, seat.hold, running, again]);

  const type = (value, caret) => {
    setSent(false);
    setText(value);
    writeDraft(principal, run.uuid, seat.name, value);
    const at = AT.exec(value.slice(0, caret));
    if (at) look(at[2], caret - at[2].length - 1, caret);
    else close();
  };

  const close = () => { asked.current++; setMenu(null); };

  const look = async (q, from, to) => {
    const n = ++asked.current;
    await new Promise((r) => setTimeout(r, 150));
    if (n !== asked.current || !alive.current) return;
    const res = await api(base + "files", { json: { uuid: run.uuid, q } });
    if (n !== asked.current || !alive.current) return;
    if (!res.ok) return setMenu({ items: [], note: res.data.why, at: 0, from, to });
    const items = [
      ...res.data.seats.map((s) => ({ name: s, kind: "agent" })),
      ...res.data.files.map((f) => ({ name: f, kind: "file" })),
    ];
    const note = res.data.why || (res.data.cut ? "More match: type more of the name." : items.length ? "" : "No file or agent matches.");
    setMenu({ items, note, at: 0, from, to });
  };

  const pick = (item) => {
    const put = "@" + item.name + " ";
    const next = text.slice(0, menu.from) + put + text.slice(menu.to);
    const caret = menu.from + put.length;
    close();
    setText(next);
    writeDraft(principal, run.uuid, seat.name, next);
    requestAnimationFrame(() => { box.current?.focus(); box.current?.setSelectionRange(caret, caret); });
  };

  // Every file of one choice that was refused is named, not the last alone.
  const refused = (name, why) => setSaid((now) => ({ kind: "refused", title: "Not attached", files: true, lines: [...(now?.files ? now.lines : []), { subject: name, text: why }] }));

  const attach = (list) => {
    let room = MAX_FILES - files.length;
    setSaid(null);
    for (const file of list) {
      const id = ++ids.current;
      const why = room <= 0 ? "a message takes at most " + MAX_FILES + " files" : file.size > MAX_BYTES ? "it is over 10 MiB" : "";
      if (why) {
        refused(file.name, why);
        continue;
      }
      room--;
      setFiles((now) => [...now, { id, label: file.name, name: "" }]);
      // One after another: each takes the task's lock, and serve refuses one that waits long for it.
      uploads.current = uploads.current.then(() => alive.current && api(base + "attachments", { body: file, headers: { "Content-Type": "application/octet-stream", "X-Munsu-Name": encodeURIComponent(file.name), "X-Munsu-Run": run.uuid } })).then((res) => {
        if (!alive.current) return;
        if (res.ok) return setFiles((now) => now.map((f) => f.id === id ? { id, label: res.data.label, name: res.data.name } : f));
        setFiles((now) => now.filter((f) => f.id !== id));
        refused(file.name, [res.data.why, res.data.step].filter(Boolean).join("; "));
      });
    }
  };

  const uploading = files.some((f) => !f.name);
  const landing = steerable && steer;

  const send = async () => {
    if (busy || starting || uploading || (!text.trim() && !files.length)) return;
    close();
    setBusy(true);
    setSaid(null);
    setSent(false);
    const body = new URLSearchParams({ to: tag, uuid: run.uuid, text });
    if (landing) body.set("steer", "1");
    for (const f of files) body.append("attachment", f.name);
    // The box stays open while this is pending, so only what went is cleared.
    const sent = text, went = new Set(files.map((f) => f.id));
    const res = await api("/send", { body });
    if (res.ok) {
      if (readDraft(principal, run.uuid, seat.name) === sent) writeDraft(principal, run.uuid, seat.name, "");
      for (const gone of boxes) gone(run.uuid, seat.name, sent);
    }
    if (!alive.current) return;
    setBusy(false);
    if (res.ok) {
      setFiles((now) => now.filter((f) => !went.has(f.id)));
      setAgain((n) => n + 1);
    }
    if (res.ok) {
      // The conversation shows what went; only what becomes of it is left to say.
      const lines = (res.data.lines || []).filter((l) => l.subject !== "route");
      setSent(!lines.length && !res.data.warnings?.length);
      setSaid(lines.length || res.data.warnings?.length ? { kind: "done", title: "Sent.", lines, warnings: res.data.warnings } : null);
    } else setSaid(res.status === 0 ? { ...res.data, why: "The message may have gone.", step: "check that munsu serve runs, and look at the conversation before sending it again" } : res.data);
  };

  // One key a turn: serve refuses a second, and the button stays off meanwhile.
  const spent = current?.turn && pressed === current.turn.id;

  const stop = async () => {
    setPressed(current.turn.id);
    setBusy(true);
    setSaid(null);
    const res = await api(base + "interrupt", { json: { uuid: run.uuid, gen: seat.gen, turn: current.turn.id } });
    if (!alive.current) return;
    setBusy(false);
    setAgain((n) => n + 1);
    if (res.ok) setSaid(res.data.stopped ? { kind: "done", title: res.data.text } : { kind: "unproven", title: res.data.text, step: "Read its screen in the terminal." });
    else setSaid(res.status === 0 ? { ...res.data, why: "The key may have been sent.", step: "check that munsu serve runs, and look at the conversation" } : { kind: "refused", title: "Not stopped", ...res.data });
  };

  const keys = (e) => {
    // Safari gives the Enter that ends a composition as key code 229, not as composing.
    if (e.isComposing || e.keyCode === 229) return;
    if (menu) {
      const n = menu.items.length;
      if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); return close(); }
      if (n && (e.key === "ArrowDown" || e.key === "ArrowUp")) {
        e.preventDefault();
        return setMenu({ ...menu, at: (menu.at + (e.key === "ArrowDown" ? 1 : n - 1)) % n });
      }
      if (n && (e.key === "Enter" || e.key === "Tab") && !e.shiftKey) { e.preventDefault(); return pick(menu.items[menu.at]); }
    }
    // A touch keyboard has no Shift+Enter, so there Enter breaks the line and the button sends.
    if (e.key === "Enter" && !e.shiftKey && (!coarse || e.metaKey || e.ctrlKey)) { e.preventDefault(); send(); }
  };

  const blocked = !run.live ? { why: "The task has stopped, so this conversation is read only.", step: "Start a new task to go on from here." } : state?.blocked;
  if (blocked) {
    return html`<div class="composer-wrap"><div class="column"><div class="blocked"><p>${blocked.why}</p><p class="muted">${blocked.step}</p></div></div></div>`;
  }

  const list = "composer-at-" + run.uuid + "-" + seat.name;
  const label = landing ? "Send as steer" : "Send";
  const how = state?.failed ? state.failed.why
    : state && !current ? "The seat restarted: steer and stop wait until this box updates."
    : current?.stale ? ""
    : running && current ? (landing ? "Steer rings the seat now, in the middle of its turn." : current.steer.ok ? "Queue rings the seat when its turn ends." : current.steer.why)
      + (current.stop.ok ? "" : " " + current.stop.why + ".")
    : current?.turn.state === "unknown" && seat.state === "unknown" ? "munsu cannot tell whether a turn is running. Send queues the message; a turn is stopped in the terminal."
    : "";
  const dragged = (e) => [...(e.dataTransfer?.types || [])].includes("Files");

  return html`<div class="composer-wrap">
    ${state?.notes?.length ? html`<div class="column"><div class="banner" role="status">${state.notes.map((n) => html`<p class=${n.warn ? "warn" : ""}>${n.text}</p>`)}</div></div>` : null}
    <form class=${"composer column" + (over ? " over" : "")} onSubmit=${(e) => { e.preventDefault(); send(); }}
      onDragOver=${(e) => { if (dragged(e)) { e.preventDefault(); setOver(true); } }}
      onDragLeave=${(e) => { if (!e.currentTarget.contains(e.relatedTarget)) setOver(false); }}
      onDrop=${(e) => { if (dragged(e)) { e.preventDefault(); setOver(false); attach(e.dataTransfer.files); } }}>
      ${menu && html`<div class="at">
        <ul id=${list} role="listbox" aria-label="Files and agents">
          ${menu.items.map((it, i) => html`<li id=${list + "-" + i} role="option" aria-selected=${String(i === menu.at)}
            ref=${i === menu.at ? (el) => el?.scrollIntoView({ block: "nearest" }) : null}
            onPointerDown=${(e) => e.preventDefault()} onClick=${() => pick(it)}><${Icon} name=${it.kind === "file" ? "file" : "chat"} /><span>${it.name}</span><small>${it.kind}</small></li>`)}
        </ul>
        ${menu.note && html`<p class="muted" role="status">${menu.note}</p>`}
      </div>`}
      <div class="box">
        ${files.length ? html`<ul class="files" aria-label="Attached files">${files.map((f) => html`<li key=${f.id}>
          <${Icon} name="file" /><span>${f.label}</span>${f.name ? null : html`<small role="status">uploading</small>`}
          <${IconBtn} icon="close" label=${"Remove " + f.label} disabled=${busy} onClick=${() => setFiles((now) => now.filter((x) => x.id !== f.id))} />
        </li>`)}</ul>` : null}
        <textarea ref=${box} rows="1" value=${text} aria-label=${"Message to " + tag}
          aria-autocomplete="list" aria-controls=${menu ? list : null} aria-activedescendant=${menu?.items.length ? list + "-" + menu.at : null}
          placeholder=${running ? (landing ? "Steer the running turn…" : "Add instructions, queued after this turn…") : "Reply, or give the next step…"}
          onInput=${(e) => type(e.target.value, e.target.selectionStart)} onKeyDown=${keys} onBlur=${close}
          onPaste=${(e) => { if (e.clipboardData.files.length) { e.preventDefault(); attach(e.clipboardData.files); } }}></textarea>
        <div class="composer-row">
          <input ref=${picker} type="file" multiple hidden onChange=${(e) => { attach(e.target.files); e.target.value = ""; }} />
          <${IconBtn} icon="clip" label="Attach files" class="clip" disabled=${starting} onClick=${() => picker.current.click()} />
          ${steerable ? html`<div class="seg" role="group" aria-label="When it lands">
            <button type="button" aria-pressed=${String(!steer)} onClick=${() => setSteer(false)}>Queue</button>
            <button type="button" aria-pressed=${String(steer)} onClick=${() => setSteer(true)}>Steer</button>
          </div>` : null}
          <span class="spacer"></span>
          <span class="who"><${Mark} kind=${seat.harness} state=${seat.state} /><span>${seat.harness}</span>${seat.model && html`<span class="model">${seat.model}</span>`}${seat.effort ? html`<${Chip} tone="run">${seat.effort}<//>` : null}</span>
          ${running ? html`<button type="button" class="stop" aria-label="Stop the turn" title=${current?.stop.why || "Stop the turn"} disabled=${busy || starting || spent || !current?.stop.ok} onClick=${stop}><${Icon} name="stop" /></button>` : null}
          <button type="submit" class="send" aria-label=${label} title=${label} disabled=${busy || starting || uploading || (!text.trim() && !files.length)}><${Icon} name="send" /></button>
        </div>
      </div>
      ${starting ? html`<p class="how" role="status">The agent is starting. You can send in a moment.</p>`
        : how ? html`<p class="how">${how}${running && current && !current.stop.ok && show ? html` <button type="button" class="btn sm ghost" onClick=${() => show("terminal")}>Open the terminal</button>` : null}</p>` : null}
    </form>
    <p class=${sent && !state?.shows ? "column muted" : "sr"} role="status">${sent ? "Sent." : ""}</p>
    ${said ? html`<div class="column"><${Outcome} data=${said} />${said.kind !== "done" && !said.files && show ? html`<p><button type="button" class="btn sm ghost" onClick=${() => show("terminal")}>Open the terminal</button></p>` : null}</div>` : null}
  </div>`;
}
