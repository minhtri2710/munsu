// The rows this browser pins in the tree. A key is the tree's own name for a row.

const KEY = "munsu.pins.v1";
const MAX = 200;
const listeners = new Set();

function read() {
  try {
    const kept = JSON.parse(localStorage.getItem(KEY) || "[]");
    return Array.isArray(kept) ? kept.filter((k) => typeof k === "string") : [];
  } catch {
    return [];
  }
}

let current = read();

function changed(next) {
  current = next;
  for (const fn of listeners) fn(pins());
}

export const pins = () => current.slice();
export const isPinned = (k) => current.includes(k);

export function togglePin(k) {
  const next = current.includes(k) ? current.filter((p) => p !== k) : [...current, k].slice(-MAX);
  try {
    localStorage.setItem(KEY, JSON.stringify(next));
  } catch {
    // Pinned until the page closes.
  }
  changed(next);
}

// onPins calls fn with the pins after each change, this window's or another's.
export function onPins(fn) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

addEventListener("storage", (ev) => {
  if (ev.key === KEY || ev.key === null) changed(read());
});
