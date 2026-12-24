import { html } from "./lib.js";

// Composer sends a seat a message: { run, seat, visible, open, show }.
export function Composer({ run, seat }) {
  return html`<p class="column muted">Message to ${run.id}/${seat.name}</p>`;
}
