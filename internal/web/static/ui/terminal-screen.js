// Draws a seat's screen frames as text: rows of spans, never markup. A row holds text, SGR and,
// from rex, the erase (CSI n X) and move right (CSI n C) over blank cells; every other sequence
// is dropped. Colours are computed here and set through element.style, which the workspace's
// policy allows where a style element or attribute is not.

const FG = "#e6e8ee", BG = "#0d0f13";
const BASE = ["#2e3436", "#cc0000", "#4e9a06", "#c4a000", "#3465a4", "#75507b", "#06989a", "#d3d7cf",
  "#555753", "#ef2929", "#8ae234", "#fce94f", "#729fcf", "#ad7fa8", "#34e2e2", "#eeeeec"];

const hex = (r, g, b) => "#" + [r, g, b].map((n) => Math.min(255, n || 0).toString(16).padStart(2, "0")).join("");

function indexed(n) {
  if (n < 16) return BASE[n];
  if (n > 231) return hex(8 + (n - 232) * 10, 8 + (n - 232) * 10, 8 + (n - 232) * 10);
  const c = (v) => v && 55 + v * 40;
  n -= 16;
  return hex(c(Math.floor(n / 36)), c(Math.floor(n / 6) % 6), c(n % 6));
}

const PLAIN = { fg: null, bg: null, bold: false, dim: false, italic: false, underline: false, inverse: false, hidden: false, strike: false };

// sgr is style after the parameters of one SGR sequence. A parameter may hold ":" sub-parameters,
// as 4:3 (a curly underline) and 38:2::r:g:b do.
function sgr(style, params) {
  const s = { ...style };
  const list = params.split(";");
  for (let i = 0; i < list.length; i++) {
    const sub = list[i].split(":").map((v) => Number(v) || 0);
    const n = sub[0];
    if (n === 38 || n === 48 || n === 58) {
      let mode, args;
      if (sub.length > 1) {
        mode = sub[1];
        args = sub.slice(mode === 2 ? -3 : -1);
      } else {
        mode = Number(list[++i]);
        args = mode === 2 ? [list[++i], list[++i], list[++i]].map(Number) : [Number(list[++i])];
      }
      if (n === 58) continue;
      const colour = mode === 2 ? hex(...args) : mode === 5 && args[0] >= 0 && args[0] < 256 ? indexed(args[0]) : null;
      if (n === 38) s.fg = colour;
      else s.bg = colour;
    } else if (n === 0) Object.assign(s, PLAIN);
    else if (n === 1) s.bold = true;
    else if (n === 2) s.dim = true;
    else if (n === 3) s.italic = true;
    else if (n === 4) s.underline = sub.length < 2 || sub[1] > 0;
    else if (n === 7) s.inverse = true;
    else if (n === 8) s.hidden = true;
    else if (n === 9) s.strike = true;
    else if (n === 22) s.bold = s.dim = false;
    else if (n === 23) s.italic = false;
    else if (n === 24) s.underline = false;
    else if (n === 27) s.inverse = false;
    else if (n === 28) s.hidden = false;
    else if (n === 29) s.strike = false;
    else if (n >= 30 && n <= 37) s.fg = indexed(n - 30);
    else if (n === 39) s.fg = null;
    else if (n >= 40 && n <= 47) s.bg = indexed(n - 40);
    else if (n === 49) s.bg = null;
    else if (n >= 90 && n <= 97) s.fg = indexed(n - 82);
    else if (n >= 100 && n <= 107) s.bg = indexed(n - 92);
  }
  return s;
}

// A CSI sequence, a string sequence (OSC, DCS and the like) to its BEL or ST, or another escape.
const SEQ = /\x1b(?:\[([0-?]*)[ -/]*([@-~])|[\]P_^X][^\x07\x1b]*(?:\x07|\x1b\\)?|[\s\S]?)|[\x00-\x08\x0a-\x1f\x7f-\x9f]/g;

// parse is a row as runs of text in one style.
function parse(row) {
  const runs = [];
  let style = PLAIN, erase = null, at = 0, m;
  const add = (text, s) => { if (text) runs.push([text, s]); };
  const text = (t) => {
    add(t, style);
    if (erase && t) erase = erase.n > t.length ? { n: erase.n - t.length, style: erase.style } : null;
  };
  SEQ.lastIndex = 0;
  while ((m = SEQ.exec(row))) {
    text(row.slice(at, m.index));
    at = SEQ.lastIndex;
    const n = Math.min(1000, Math.max(1, Number(m[1]) || 1));
    if (m[2] === "m" && /^[0-9;:]*$/.test(m[1])) style = sgr(style, m[1]);
    else if (m[2] === "X") erase = { n, style };
    else if (m[2] === "C") {
      const k = erase ? Math.min(n, erase.n) : 0;
      if (k) add(" ".repeat(k), erase.style);
      add(" ".repeat(n - k), PLAIN);
      erase = erase && erase.n > k ? { n: erase.n - k, style: erase.style } : null;
    }
  }
  text(row.slice(at));
  if (erase && (erase.style.bg || erase.style.inverse)) add(" ".repeat(erase.n), erase.style);
  return runs;
}

// Characters a monospace font draws one cell wide: Latin with its combining marks, which holds
// Vietnamese, Greek, Cyrillic, punctuation, box drawing and blocks. Any other is boxed to its
// cells, so a fallback font cannot shift the columns after it.
const NARROW = /^[\x20-\x7e\u00a0-\u052f\u1e00-\u1eff\u2010-\u2027\u2500-\u259f]*$/;
const WIDE = /[\u1100-\u115f\u2e80-\u303e\u3041-\u33ff\u3400-\u4dbf\u4e00-\u9fff\ua000-\ua4cf\uac00-\ud7a3\uf900-\ufaff\ufe30-\ufe4f\uff00-\uff60\uffe0-\uffe6]|\p{Emoji_Presentation}|\ufe0f|[\u{20000}-\u{3fffd}]/u;
const segmenter = new Intl.Segmenter();

// cells splits text into [text, width, boxed]: a run of narrow characters, or one boxed one.
function cells(text) {
  if (NARROW.test(text)) return [[text, [...text.replace(/\p{M}/gu, "")].length, false]];
  const out = [];
  let run = "", n = 0;
  for (const { segment } of segmenter.segment(text)) {
    if (NARROW.test(segment)) {
      run += segment;
      n++;
      continue;
    }
    if (run) out.push([run, n, false]);
    run = "";
    n = 0;
    out.push([segment, WIDE.test(segment) ? 2 : 1, true]);
  }
  if (run) out.push([run, n, false]);
  return out;
}

function span(text, style, width, cursor) {
  const el = document.createElement("span");
  el.textContent = text;
  let fg = style.fg, bg = style.bg;
  if (style.inverse) [fg, bg] = [bg || BG, fg || FG];
  if (style.hidden) fg = bg || BG;
  if (fg) el.style.color = fg;
  if (bg) el.style.backgroundColor = bg;
  if (style.bold) el.style.fontWeight = "700";
  if (style.dim) el.style.opacity = "0.6";
  if (style.italic) el.style.fontStyle = "italic";
  const line = [style.underline && "underline", style.strike && "line-through"].filter(Boolean).join(" ");
  if (line) el.style.textDecorationLine = line;
  if (width) {
    el.className = "term-box";
    el.style.width = width + "ch";
  }
  if (cursor) el.classList.add("term-cursor");
  return el;
}

// paint draws row into el, with the cursor over column x when x is not negative.
function paint(el, row, x) {
  const out = [];
  let col = 0;
  for (const [text, style] of parse(row)) {
    for (const [part, n, boxed] of cells(text)) {
      if (x >= col && x < col + n) {
        const chars = boxed ? [part] : [...segmenter.segment(part)].map((s) => s.segment);
        const i = boxed ? 0 : x - col;
        if (i) out.push(span(chars.slice(0, i).join(""), style));
        out.push(span(chars[i] || " ", style, boxed ? n : 0, true));
        if (chars.length > i + 1) out.push(span(chars.slice(i + 1).join(""), style));
      } else out.push(span(part, style, boxed ? n : 0));
      col += n;
    }
  }
  if (x >= col) {
    if (x > col) out.push(span(" ".repeat(x - col), PLAIN));
    out.push(span(" ", PLAIN, 0, true));
  }
  el.replaceChildren(...out);
}

// screen draws frames into box, one element a row, touching only the rows that changed. Rows that
// scrolled up are dropped from the top rather than repainted.
export function screen(box) {
  let drawn = [];
  return {
    draw({ lines = [], rows = 0, x = 0, y = -1 }) {
      const cursorRow = y >= 0 && rows > 0 ? lines.length - rows + y : -1;
      const next = lines.map((line, i) => [line, i === cursorRow ? x : -1]);
      let shift = 0;
      const same = (k) => next.slice(0, 3).every((r, i) => drawn[k + i] && drawn[k + i][0] === r[0]);
      if (next.length > 3 && !same(0)) {
        for (let k = 1; k < drawn.length - 2; k++) if (same(k)) { shift = k; break; }
      }
      for (let i = 0; i < shift; i++) box.firstChild.remove();
      drawn = drawn.slice(shift);
      next.forEach(([line, col], i) => {
        let el = box.children[i];
        if (!el) {
          el = document.createElement("div");
          box.append(el);
        } else if (drawn[i] && drawn[i][0] === line && drawn[i][1] === col) return;
        paint(el, line, col);
      });
      while (box.children.length > next.length) box.lastChild.remove();
      drawn = next;
    },
    clear() {
      drawn = [];
      box.replaceChildren();
    },
  };
}

// keyBytes is what a key press types, as a terminal sends it, or null for one the browser keeps
// or whose text arrives as input.
export function keyBytes(e, mac) {
  if (e.isComposing || e.keyCode === 229 || e.metaKey) return null;
  const mod = 1 + (e.shiftKey ? 1 : 0) + (e.altKey ? 2 : 0) + (e.ctrlKey ? 4 : 0);
  const arrow = { ArrowUp: "A", ArrowDown: "B", ArrowRight: "C", ArrowLeft: "D", Home: "H", End: "F" }[e.key];
  if (arrow) return mod > 1 ? "\x1b[1;" + mod + arrow : "\x1b[" + arrow;
  const tilde = { Insert: 2, Delete: 3, PageUp: 5, PageDown: 6, F5: 15, F6: 17, F7: 18, F8: 19, F9: 20, F10: 21, F11: 23, F12: 24 }[e.key];
  if (tilde) return mod > 1 ? "\x1b[" + tilde + ";" + mod + "~" : "\x1b[" + tilde + "~";
  const f = { F1: "P", F2: "Q", F3: "R", F4: "S" }[e.key];
  if (f) return mod > 1 ? "\x1b[1;" + mod + f : "\x1bO" + f;
  const alt = e.altKey ? "\x1b" : "";
  if (e.key === "Enter") return alt + "\r";
  if (e.key === "Backspace") return alt + (e.ctrlKey ? "\x08" : "\x7f");
  if (e.key === "Tab") return e.shiftKey ? "\x1b[Z" : "\t";
  if (e.key === "Escape") return "\x1b";
  if (e.key.length !== 1) return null;
  if (e.ctrlKey) {
    // AltGr reads as Ctrl with Alt; its text arrives as input. Ctrl Shift is the browser's.
    if (e.altKey || e.shiftKey) return null;
    if (e.key === " ") return "\x00";
    let c = e.key.toUpperCase().charCodeAt(0);
    // A layout with no Latin letter on the key names it by its place.
    if ((c < 64 || c > 95) && /^Key[A-Z]$/.test(e.code)) c = e.code.charCodeAt(3);
    return c >= 64 && c <= 95 ? String.fromCharCode(c - 64) : null;
  }
  // On a Mac, Option types characters.
  return e.altKey && !mac ? "\x1b" + e.key : null;
}
