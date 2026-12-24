import { html } from "./lib.js";

// Changes is the content of the right panel, or of its sheet: { run, sha, visible, open, close, narrow }.
export function Changes({ run }) {
  return html`<p class="muted">The changes of ${run.id}</p>`;
}

// Diff is one file of a hand-in: { run, sha, file, visible, open }.
export function Diff({ sha, file }) {
  return html`<div class="view"><div class="view-head"><code class="path">${file}</code><span class="meta">${sha.slice(0, 7)}</span></div></div>`;
}
