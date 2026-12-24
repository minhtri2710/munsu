import { html } from "./lib.js";

// Conversation is a seat's conversation: { run, seat, visible, open, show }.
export function Conversation({ run, seat }) {
  return html`<div class="body log"><div class="column"><p class="muted">The conversation of ${run.id}/${seat.name}</p></div></div>`;
}

// AccessSetting is the settings row that lets paired devices read conversations.
export function AccessSetting() {
  return null;
}
