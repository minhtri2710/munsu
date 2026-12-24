// A draft is the unsent text of one seat of one run, kept in this window and shown only to the
// principal that typed it: principal is the server's marker of it, and no draft is read or kept
// while it is unknown. Storage that fails keeps nothing.

const PREFIX = "munsu.draft.";
const key = (uuid, seat) => PREFIX + uuid + "/" + seat;

export function readDraft(principal, uuid, seat) {
  if (!principal) return "";
  try {
    const kept = JSON.parse(sessionStorage.getItem(key(uuid, seat)) || "null");
    if (kept && kept.principal === principal && typeof kept.text === "string") return kept.text;
    sessionStorage.removeItem(key(uuid, seat));
  } catch {
    // Nothing kept.
  }
  return "";
}

export function writeDraft(principal, uuid, seat, text) {
  try {
    if (principal && text) sessionStorage.setItem(key(uuid, seat), JSON.stringify({ principal, text }));
    else sessionStorage.removeItem(key(uuid, seat));
  } catch {
    // Nothing kept.
  }
}

export function clearDrafts() {
  try {
    for (const k of Object.keys(sessionStorage)) {
      if (k.startsWith(PREFIX)) sessionStorage.removeItem(k);
    }
  } catch {
    // Nothing kept.
  }
}
