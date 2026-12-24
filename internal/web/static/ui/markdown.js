// The marks an agent writes, built as elements: headings, bold, *emphasis*, lists, fenced and inline code,
// tables, and http and https links. Everything else stays as it was typed, and so does a mark
// that is not closed. Nothing is ever read as markup. Each pass moves forward only, so a long or
// hostile text costs its length. _x_ and __x__ are left alone: they are names in code.
import { html, useMemo } from "./lib.js";

const FENCE = /^ {0,3}(~~~|```)/;
const HEADING = /^ {0,3}(#{1,6})[ \t]+(?=\S)/;
const ITEM = /^([ \t]*)([-*+]|(\d{1,9})[.)])[ \t]+(?=\S)/;
const RULE = /^:?-+:?$/;
// Deeper lists are drawn at the deepest level, and a wider table stays text.
const DEPTH = 6, COLUMNS = 40;

const cells = (line) => {
  const t = line.trim();
  return t.slice(t.startsWith("|") ? 1 : 0, t.endsWith("|") && !t.endsWith("\\|") ? -1 : t.length).split(/(?<!\\)\|/).map((c) => c.trim().replaceAll("\\|", "|"));
};

// Markdown draws a text once: the same elements come back while the text is the same, so a page
// drawn again parses and compares nothing it has shown.
export function Markdown({ text = "" }) {
  return useMemo(() => blocks(text), [text]);
}

function blocks(text) {
  const lines = text.split("\n"), out = [];
  // A fence that found no end means that no later one of its kind has one either.
  const open = new Set();
  let plain = [];
  const flush = () => {
    let from = 0, to = plain.length;
    while (from < to && !plain[from]) from++;
    while (to > from && !plain[to - 1]) to--;
    const said = plain.slice(from, to).join("\n");
    plain = [];
    if (said.trim()) out.push(html`<div class="prose">${inline(said)}</div>`);
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const fence = FENCE.exec(line)?.[1];
    if (fence && !open.has(fence)) {
      let end = i + 1;
      while (end < lines.length && !(lines[end].trim().startsWith(fence) && !lines[end].trim().replaceAll(fence[0], ""))) end++;
      if (end < lines.length) {
        flush();
        out.push(html`<pre tabindex="0">${lines.slice(i + 1, end).join("\n")}</pre>`);
        i = end;
        continue;
      }
      open.add(fence);
    }
    const head = HEADING.exec(line);
    if (head) {
      flush();
      const H = "h" + Math.min(6, head[1].length + 2);
      out.push(html`<${H} class="md-h">${inline(line.slice(head[0].length).trimEnd())}<//>`);
      continue;
    }
    if (ITEM.test(line)) {
      flush();
      const items = [];
      for (; i < lines.length; i++) {
        const m = ITEM.exec(lines[i]);
        if (m) items.push({ indent: m[1].length, start: m[3], text: [lines[i].slice(m[0].length)] });
        // A line indented under an item goes on with it.
        else if (/^[ \t]{2,}\S/.test(lines[i])) items.at(-1).text.push(lines[i].trim());
        else break;
      }
      i--;
      for (const node of list(items)) out.push(node);
      continue;
    }
    if (line.includes("|") && i + 1 < lines.length && lines[i + 1].includes("-")) {
      const names = cells(line), rule = cells(lines[i + 1]);
      if (names.length <= COLUMNS && names.length === rule.length && rule.every((c) => RULE.test(c)) && (names.length > 1 || lines[i + 1].includes("|"))) {
        flush();
        const rows = [];
        for (i += 2; i < lines.length && lines[i].includes("|"); i++) rows.push(cells(lines[i]));
        i--;
        out.push(html`<div class="md-table" tabindex="0"><table><thead><tr>${names.map((c) => html`<th>${inline(c)}</th>`)}</tr></thead>
          <tbody>${rows.map((r) => html`<tr>${names.map((_, n) => html`<td>${inline(r[n] || "")}</td>`)}</tr>`)}</tbody></table></div>`);
        continue;
      }
    }
    plain.push(line);
  }
  flush();
  return out;
}

// list builds the items as nested lists by their indent.
function list(items) {
  const root = { kids: [] }, stack = [{ indent: -1, node: root }];
  for (const it of items) {
    while (stack.length > 1 && it.indent <= stack.at(-1).indent) stack.pop();
    const node = { item: it, kids: [] };
    stack.at(-1).node.kids.push(node);
    if (stack.length <= DEPTH) stack.push({ indent: it.indent, node });
  }
  return draw(root.kids);
}

function draw(nodes) {
  const out = [];
  for (let i = 0; i < nodes.length;) {
    const ordered = nodes[i].item.start !== undefined, from = i;
    while (i < nodes.length && (nodes[i].item.start !== undefined) === ordered) i++;
    const items = nodes.slice(from, i).map((n) => html`<li>${inline(n.item.text.join("\n"))}${n.kids.length > 0 && draw(n.kids)}</li>`);
    out.push(ordered ? html`<ol start=${nodes[from].item.start}>${items}</ol>` : html`<ul>${items}</ul>`);
  }
  return out;
}

const TOKEN = /`+|\*\*|\*|\[|https?:\/\//g;
// Bounded, and no part can hold its own opening mark, so a failed try costs little.
const LINK = /\[([^[\]\n]{1,300})\]\((https?:\/\/(?:[^\s()<>"]|\([^\s()<>"]{0,200}\)){1,2000})\)/y;
const BARE = /https?:\/\/[^\s<>"'`]*[^\s<>"'`.,;:!?)\]}*]/y;

const anchor = (href, label) => html`<a href=${href} target="_blank" rel="noopener noreferrer">${label}</a>`;

// An address part of which was redacted leads nowhere it names, so it is no link.
const hidden = (href) => href.includes("[redacted");

// A written link shows where it really goes beside its words.
function link(label, href) {
  if (hidden(href)) return null;
  let host;
  try { host = new URL(href).host; } catch { return null; }
  return html`${anchor(href, html`<bdi>${label}</bdi>`)} <bdi class="md-host">(${host})</bdi>`;
}

const WORD = /[\p{L}\p{N}*]/u;

// The places one * may close emphasis, in order: after neither a space nor a *, before no letter,
// digit or *, and outside code and link addresses.
function ends(text, ticks) {
  const held = [], runs = [...text.matchAll(/`+/g)];
  let past = 0;
  // Pairs are told from the start, wherever the caller's cursors stand.
  for (const run of ticks.values()) run.next = 0;
  for (const m of runs) {
    if (m.index < past) continue;
    const run = ticks.get(m[0].length);
    while (run.next < run.at.length && run.at[run.next] <= m.index) run.next++;
    if (run.at[run.next] !== undefined) held.push([m.index, past = run.at[run.next] + m[0].length]);
  }
  for (const run of ticks.values()) run.next = 0;
  for (const form of [LINK, BARE]) for (const m of text.matchAll(new RegExp(form.source, "g"))) held.push([m.index, m.index + m[0].length]);
  held.sort((a, b) => a[0] - b[0]);
  const out = [];
  let next = 0, until = 0;
  for (let i = text.indexOf("*"); i >= 0; i = text.indexOf("*", i + 1)) {
    while (next < held.length && held[next][0] <= i) until = Math.max(until, held[next++][1]);
    if (i >= until && i > 0 && !/[\s*]/.test(text[i - 1]) && !WORD.test(text[i + 1] || "")) out.push(i);
  }
  return out;
}

function inline(text, bold = true, emphasis = true) {
  // Where each run of backticks of a length lies, and where a ** can close.
  const ticks = new Map(), closers = [];
  for (const m of text.matchAll(/`+/g)) {
    if (!ticks.has(m[0].length)) ticks.set(m[0].length, { at: [], next: 0 });
    ticks.get(m[0].length).at.push(m.index);
  }
  if (bold) for (let i = text.indexOf("**"); i >= 0; i = text.indexOf("**", i + 1)) if (i > 0 && !/\s/.test(text[i - 1])) closers.push(i);
  const out = [];
  // blank is the next blank line and line the next line end, each found once however many openers
  // lie before it.
  let done = 0, close = 0, blank = -1, line = -1, single, shut = 0;
  const put = (from, to, node) => {
    if (from > done) out.push(text.slice(done, from));
    out.push(node);
    done = to;
  };
  TOKEN.lastIndex = 0;
  for (let m, at = 0; (TOKEN.lastIndex = at, m = TOKEN.exec(text));) {
    const i = m.index, mark = m[0];
    at = i + mark.length;
    if (mark[0] === "`") {
      const run = ticks.get(mark.length);
      while (run && run.next < run.at.length && run.at[run.next] <= i) run.next++;
      const end = run?.at[run.next];
      if (end === undefined) continue;
      put(i, end + mark.length, html`<code>${text.slice(at, end)}</code>`);
      at = done;
    } else if (mark === "**") {
      if (!bold || at >= text.length || /[\s*]/.test(text[at])) continue;
      while (close < closers.length && closers[close] <= at) close++;
      const end = closers[close];
      if (end === undefined) continue;
      // A blank line ends what a mark can reach.
      if (blank < at) blank = (text.indexOf("\n\n", at) + 1 || Infinity) - 1;
      if (blank < end) continue;
      put(i, end + 2, html`<strong>${inline(text.slice(at, end), false, emphasis)}</strong>`);
      at = done;
    } else if (mark === "*") {
      if (!emphasis || WORD.test(text[i - 1] || "") || at >= text.length || /[\s*]/.test(text[at])) continue;
      single ||= ends(text, ticks);
      while (shut < single.length && single[shut] <= at) shut++;
      const end = single[shut];
      if (end === undefined) continue;
      if (line < at) line = (text.indexOf("\n", at) + 1 || Infinity) - 1;
      if (line < end) continue;
      put(i, end + 1, html`<em>${inline(text.slice(at, end), bold, false)}</em>`);
      at = done;
    } else if (mark === "[") {
      LINK.lastIndex = i;
      const l = LINK.exec(text);
      if (!l) continue;
      // A refused one stays as typed and is passed whole, never read again from inside.
      const node = link(l[1], l[2]);
      if (node) put(i, LINK.lastIndex, node);
      at = LINK.lastIndex;
    } else {
      BARE.lastIndex = i;
      const l = BARE.exec(text);
      if (!l) continue;
      if (!hidden(l[0])) put(i, BARE.lastIndex, anchor(l[0], l[0]));
      at = BARE.lastIndex;
    }
  }
  if (done < text.length) out.push(text.slice(done));
  return out;
}
