import { html } from "./lib.js";

// Terminal is a seat's screen: { run, seat, visible, open, show }.
export function Terminal({ run, seat }) {
  return html`<div class="body"><p class="column muted">The terminal of ${run.id}/${seat.name}</p></div>`;
}
