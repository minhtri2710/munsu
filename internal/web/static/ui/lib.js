// What every module of the workspace shares: Preact with htm, requests to serve, and the window's
// one event stream. A browser opens about six connections to one HTTP/1.1 origin, so no other
// module opens an EventSource: the tree and every live view come over this one, as channels.
import { html, render, createContext, useState, useReducer, useEffect, useLayoutEffect, useRef, useMemo, useCallback, useContext, useErrorBoundary } from "../vendor/htm/standalone.module.js";
export { html, render, createContext, useState, useReducer, useEffect, useLayoutEffect, useRef, useMemo, useCallback, useContext, useErrorBoundary };

const gone = new Set();

// principal marks who this page was opened by: the machine that runs munsu, or one paired device,
// which paired says. It proves nothing. Keep it with anything kept for this window, and drop what
// bears another.
const opener = document.querySelector("meta[name=munsu-principal]");
export const principal = opener?.content || "";
export const paired = !!opener?.hasAttribute("data-device");

// onSignedOut calls f once when this device was unpaired or another principal took its place, before
// the page goes: drop what it shows and holds.
export function onSignedOut(f) {
  gone.add(f);
  return () => gone.delete(f);
}

let left = false;
function leave(go) {
  if (left) return;
  left = true;
  for (const f of gone) {
    try { f(); } catch (e) { console.warn(e); }
  }
  try { sessionStorage.clear(); } catch { /* none kept */ }
  source?.close();
  for (const c of channels.values()) if (!c.over) c.on.current.lost?.("ended");
  document.getElementById("app").replaceChildren();
  go();
}
export const signedOut = () => leave(() => location.assign("/"));

// check reloads the page when who answers is not who opened it.
function check(who) {
  if (!who || who === principal) return true;
  leave(() => location.reload());
  return false;
}

// admitted is whether an answer of status, marked with principal who, is for this window's principal.
// When it is not, the window drops what it holds and leaves, and the answer must not be used.
export function admitted(status, who) {
  if (status !== 401) return check(who);
  signedOut();
  return false;
}

// request is fetch for this window: it never throws, and res is null when no answer came or when
// the answer says this device is no longer paired, which it then leaves for.
export async function request(path, init = {}) {
  let res;
  try {
    res = await fetch(path, { credentials: "same-origin", ...init });
  } catch (e) {
    return { res: null, aborted: e.name === "AbortError" };
  }
  return admitted(res.status, res.headers.get("X-Munsu-Principal")) ? { res } : { res: null, aborted: true, status: res.status };
}

// api asks serve for path and never throws: it resolves to { ok, status, data }, data being the
// parsed JSON, or { kind, title, why, step } made here when none came. form is an object posted as
// a form, an array in it as a field for each value, json one posted as JSON, body anything else; any of them makes the request a POST.
export async function api(path, { method, form, json, body, headers, signal } = {}) {
  const init = { method: method || (form || json || body ? "POST" : "GET"), headers: { Accept: "application/json", ...headers }, signal };
  if (form) {
    init.body = new URLSearchParams();
    for (const [k, vs] of Object.entries(form)) for (const v of [vs].flat()) {
      if (v !== undefined && v !== null && v !== false) init.body.append(k, v === true ? "1" : v);
    }
  }
  else if (json) {
    init.body = JSON.stringify(json);
    init.headers["Content-Type"] = "application/json";
  } else if (body) init.body = body;
  const { res, aborted, status = 0 } = await request(path, init);
  if (!res) return { ok: false, status, aborted, data: { kind: "error", title: "munsu serve did not answer", why: aborted ? "the request was stopped" : "the connection failed", step: "check that munsu serve runs, then try again" } };
  let data = null;
  try {
    if (res.status !== 204) data = await res.json();
  } catch {
    data = { kind: "error", title: "No readable answer", why: "munsu serve answered " + res.status + " with no data", step: "see the munsu serve logs" };
    return { ok: false, status: res.status, data };
  }
  return { ok: res.ok, status: res.status, data };
}

// The stream. channels are what the window shows now, by key; over is set once one ended, and it
// is then not asked for again.
const channels = new Map();
const watchers = new Set();
const feed = { state: "connecting", tree: null, end: null };
let source = null, conn = "", rev = 0, keys = 0, dirty = false, posting = false, retry = 0, timer = 0;

function changed(patch) {
  Object.assign(feed, patch);
  for (const f of watchers) f();
}

function each(state) {
  for (const c of channels.values()) if (!c.over && c.state !== state) {
    c.state = state;
    c.on.current.lost?.(state);
    c.say(state);
  }
}

function drop(state) {
  if (source) source.close();
  source = null;
  conn = "";
  changed({ state });
  each(state);
}

function later() {
  clearTimeout(timer);
  timer = setTimeout(connect, Math.min(15000, 500 * 2 ** retry++));
}

// lost ends stream es, unless a newer one took its place, and opens another after asking whether the
// device is still paired, which neither a failed event stream nor a 404 says.
async function lost(es) {
  if (source !== es) return;
  drop("waiting");
  if ((await api("/ui/tree")).status !== 401) later();
}

function connect() {
  if (source || left || feed.end || !navigator.onLine) return;
  const es = source = new EventSource("/ui/events");
  es.addEventListener("conn", (m) => {
    const first = JSON.parse(m.data);
    if (!check(first.principal)) return;
    conn = first.conn;
    rev = 0;
    changed({ state: "live" });
    post();
  });
  es.addEventListener("tree", (m) => changed({ tree: JSON.parse(m.data) }));
  es.addEventListener("ch", (m) => {
    const { key, event, data } = JSON.parse(m.data);
    const c = channels.get(key);
    if (!c || c.over) return;
    c.over = event === "end" || event === "refused";
    c.state = c.over ? "ended" : "live";
    c.say(c.state);
    c.on.current[event]?.(data);
  });
  es.addEventListener("end", (m) => {
    const why = JSON.parse(m.data);
    if (why.signedOut) return signedOut();
    changed({ end: why });
    drop("ended");
  });
  // The browser would reconnect to the same stream by itself; this one opens a new one instead.
  es.addEventListener("error", () => lost(es));
}

async function post() {
  dirty = true;
  if (posting || !conn) return;
  posting = true;
  await null;
  while (dirty && conn) {
    dirty = false;
    const to = conn, es = source;
    const list = [...channels].filter(([, c]) => !c.over).map(([key, c]) => ({ key, ...c.params }));
    const res = await api("/ui/events/" + to, { json: { rev: ++rev, channels: list } });
    // Only an accepted list ends the back-off: serve may open streams and know none of them.
    if (res.ok) retry = 0;
    // Serve no longer has this stream, though the browser may not have seen it end.
    else if (res.status === 404) lost(es);
    else if (res.status === 0 && conn === to) {
      dirty = true;
      await new Promise((r) => setTimeout(r, 1000));
    }
  }
  posting = false;
}

export function startStream() {
  window.addEventListener("offline", () => drop("waiting"));
  window.addEventListener("online", connect);
  window.addEventListener("pagehide", () => drop("waiting"));
  window.addEventListener("pageshow", connect);
  connect();
}

// useFeed is the stream itself: { state, tree, end }, tree null until the first one came.
export function useFeed() {
  const [, again] = useReducer((n) => n + 1, 0);
  useEffect(() => {
    watchers.add(again);
    again();
    return () => watchers.delete(again);
  }, []);
  return feed;
}

// useChannel shows a live view while params is set and closes it when params is null, changes or
// the component goes. params is { kind, task, seat, uuid, gen }, and any other field, such as a
// try count, only makes it another channel. on maps an event to its handler; "refused" and "end"
// take { why, step } and are the last, after which the view drops what it shows. "lost" is called
// with the new state in the same task as the connection goes, before any render, for a view that
// must stop sending at once. It returns
// connecting, live, waiting (the connection is lost: the channel opens again from the start) or
// ended.
export function useChannel(params, on) {
  const [state, say] = useState("connecting");
  const handlers = useRef(on);
  handlers.current = on;
  const what = params && JSON.stringify(params);
  useEffect(() => {
    if (!what) return;
    const key = String(++keys);
    channels.set(key, { params: JSON.parse(what), on: handlers, say, state: "connecting", over: false });
    say("connecting");
    post();
    return () => {
      channels.delete(key);
      post();
    };
  }, [what]);
  return state;
}

// store is one feature's own state in this browser, under munsu.<name>. It keeps nothing when the
// browser refuses storage.
export const store = {
  get(name, or) {
    try { return JSON.parse(localStorage.getItem("munsu." + name)) ?? or; } catch { return or; }
  },
  set(name, value) {
    try { localStorage.setItem("munsu." + name, JSON.stringify(value)); } catch { /* not kept */ }
  },
};

// seatURL is the path of a seat's tab: view is chat, terminal or "" for its details.
export function seatURL(task, seat, view = "chat", uuid = "") {
  return "/tasks/" + encodeURIComponent(task) + "/seats/" + encodeURIComponent(seat) + (view && "/" + view) + (uuid && "?uuid=" + encodeURIComponent(uuid));
}

export function handinURL(task, sha, { uuid = "", file = "" } = {}) {
  const q = new URLSearchParams();
  if (uuid) q.set("uuid", uuid);
  if (file) q.set("file", file);
  return "/tasks/" + encodeURIComponent(task) + "/handin/" + encodeURIComponent(sha) + (q.size ? "?" + q : "");
}

// useMedia follows a media query.
export function useMedia(query) {
  const [hit, set] = useState(() => matchMedia(query).matches);
  useEffect(() => {
    const q = matchMedia(query), f = () => set(q.matches);
    f();
    q.addEventListener("change", f);
    return () => q.removeEventListener("change", f);
  }, [query]);
  return hit;
}
