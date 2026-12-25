// The workflow editor's direct edits: dragging from a box's dot to another box connects the two, or
// disconnects them, Delete removes the box in focus and Undo goes back a draft. serve makes every
// change, as it does for the form's own buttons; this module only presses one for it.
const MOST = 100;

export class Graph {
  constructor(box) {
    this.box = box;
    this.past = [];
    this.draft = null;
    this.typed = false;
    this.drag = null;
  }

  field(name) { return this.box.querySelector('form [name="' + name + '"]'); }
  press(value) {
    const b = this.box.querySelector("[data-press]");
    b.value = value;
    b.click();
  }

  // drawn takes the draft of an answer that drew the editor again; fresh is another page, which has
  // no past.
  drawn(fresh) {
    const el = this.field("draft"), now = el?.value ?? null;
    if (el === this.el && !fresh) return;
    this.el = el;
    this.drag = null;
    if (fresh) this.past = [];
    else if (this.undoing && now === this.undoing) this.past.pop();
    else if (this.draft !== null && now !== null && now !== this.draft) this.past = [...this.past.slice(1 - MOST), this.draft];
    this.undoing = null;
    this.draft = now;
    this.typed = false;
    this.offer();
  }
  touched() {
    this.typed = true;
    this.offer();
  }
  offer() {
    const b = this.box.querySelector("[data-undo]");
    if (b) b.disabled = !this.typed && !this.past.length;
  }

  // What is typed and not yet in the draft is the last change, so it is undone first.
  click(e) {
    if (!e.target.closest("[data-undo]")) return;
    this.undoing = this.typed ? null : this.past.at(-1);
    this.field("undo").value = this.undoing ?? this.draft;
  }

  key(e) {
    if (!this.field("draft") || e.target.closest("input, textarea, select") || e.altKey || e.shiftKey) return;
    const at = e.target.closest("[data-box]")?.dataset.at;
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "z") this.box.querySelector("[data-undo]").click();
    else if (at && (e.key === "Delete" || e.key === "Backspace") && !e.repeat) this.press("remove:" + at);
    else return;
    e.preventDefault();
  }

  down(e) {
    const dot = e.target.closest("[data-dot]");
    if (!dot || e.button || !e.isPrimary || dot.closest("fieldset").disabled) return;
    e.preventDefault();
    const svg = dot.closest("svg"), line = document.createElementNS(svg.namespaceURI, "path"), hint = this.box.querySelector("[data-hint]");
    const at = dot.getBoundingClientRect(), from = this.place(svg, at.x + at.width / 2, at.y + 10);
    line.setAttribute("class", "dg-edge dg-drag");
    svg.append(line);
    this.drag = { id: e.pointerId, svg, line, hint, was: hint.textContent, from, at: dot.dataset.at, steps: JSON.parse(this.draft).steps };
  }
  place(svg, x, y) {
    const r = svg.getBoundingClientRect();
    return [x - r.x, y - r.y];
  }
  // over is the box under the pointer. The browser gives a touch's events to where it began.
  over(e) {
    const el = document.elementFromPoint(e.clientX, e.clientY)?.closest("[data-at]");
    return el && this.drag.svg.contains(el) && el.dataset.at !== this.drag.at ? el.dataset.at : null;
  }
  move(e) {
    const d = this.drag;
    if (e.pointerId !== d?.id) return;
    d.line.setAttribute("d", "M " + d.from.join(" ") + " L " + this.place(d.svg, e.clientX, e.clientY).join(" "));
    const to = this.over(e), a = d.steps[d.at], b = d.steps[to];
    for (const x of d.svg.querySelectorAll("[data-box]")) x.classList.toggle("dg-over", x.dataset.at === to);
    d.hint.textContent = !b ? "Release on another box to connect " + a.id + "." : b.needs?.includes(a.id) || b.of === a.id ? "Release to disconnect " + b.id + " from " + a.id + "." : "Release to have " + b.id + " wait on " + a.id + ".";
  }
  up(e) {
    const d = this.drag;
    if (e.pointerId !== d?.id) return;
    const to = e.type === "pointerup" ? this.over(e) : null;
    this.drag = null;
    d.line.remove();
    d.hint.textContent = d.was;
    for (const x of d.svg.querySelectorAll(".dg-over")) x.classList.remove("dg-over");
    if (to !== null) this.press("connect:" + d.at + ":" + to);
  }
}
