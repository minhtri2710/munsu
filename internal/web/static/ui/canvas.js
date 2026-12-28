// The canvas beside a chat: one workflow, or one plan, run or diagram of the chat, drawn by the page
// serve has for it. It follows what the agent last proposed, started or drew until the Human chooses, and his choice
// is kept for the chat in this browser.
import { html, api, store, useEffect, useRef, useState } from "./lib.js";
import { Btn, Empty, Icon, IconBtn, Outcome, openMenu } from "./kit.js";
import { Page } from "./page.js";
import { leaving, open, ws } from "./shell-state.js";

const NEW = "/workflows/create", editURL = (name) => "/workflows/edit/" + encodeURIComponent(name), runURL = (id) => "/workflows/" + encodeURIComponent(id);
export const diagramURL = (chat, name) => "/chats/" + chat + "/diagrams/" + name;
// OWN is the pages about one workflow, plan or run. A link to any other opens a tab.
const OWN = /^\/workflows\/(create|(edit|new)\/([^/?#]+)|[0-9a-f]{8}-[0-9a-f-]{27})$/;
// NOT_FOUND is the title of serve's page for what is not there.
const NOT_FOUND = "Not found";

// useKept is the canvas of a chat as this browser keeps it: { shown, large, path }, path "" while it
// follows the chat. Those of chats that are gone go with the next change.
export function useKept(chat) {
  const [kept, set] = useState(() => store.get("canvas", {})[chat] || { path: "" });
  return [kept, (part) => set((was) => {
    const now = { ...was, ...part }, there = ws.chats?.chats;
    store.set("canvas", { ...Object.fromEntries(Object.entries(store.get("canvas", {})).filter(([id]) => !there || there.some((c) => c.id === id))), [chat]: now });
    return now;
  })];
}

const saysRun = (r) => r.name + ", " + (r.plan ? (r.state === "waiting" ? "a plan that waits for your approval" : "an approved plan") : r.state === "awaiting" ? "needs you" : r.state);

// useNames is the workflows there are, read when now changes to true and by again.
function useNames(now) {
  const [got, set] = useState(null);
  const again = async () => {
    const res = await api("/ui/workflows");
    set(res);
    return res;
  };
  useEffect(() => { if (now) again(); }, [now]);
  return [got, again];
}

// Offer is what there is to show, where nothing is shown.
function Offer({ title, text, runs, got, choose }) {
  const names = got?.ok ? got.data : [];
  return html`<div class="body"><${Empty} title=${title}>${text && html`<p>${text}</p>`}
    ${got && !got.ok && html`<${Outcome} data=${got.data} />`}
    <div class="list">${runs.map((r) => html`<button type="button" class="item" key=${r.id} onClick=${() => choose(runURL(r.id))}><${Icon} name="flow" /><span>${saysRun(r)}</span></button>`)}
      ${names.map((n) => html`<button type="button" class="item" key=${n} onClick=${() => choose(editURL(n))}><${Icon} name="flow" /><span>${n}</span></button>`)}</div>
    <${Btn} kind=${names.length || runs.length ? "" : "primary"} onClick=${() => choose(NEW)}>New workflow<//><//></div>`;
}

// mentionOf is how what is at the address own matched is named to the agent, by munsu's ids alone, "" for
// nothing: none of it is another's words, as the agent reads it as the Human's.
function mentionOf(own, plan, diagram) {
  const name = own?.[3] || "";
  if (diagram) return "Diagram " + diagram.name + " (munsu diagram " + diagram.name + "): ";
  if (plan) return "Plan " + plan.name + " (munsu formula show " + plan.name + "): ";
  if (own?.[2]) return /^[a-z0-9][a-z0-9-]*$/.test(name) ? "Workflow " + name + " (munsu formula show " + name + "): " : "";
  return own && own[1] !== "create" ? "Run " + own[1] + " (munsu formula status " + own[1] + "): " : "";
}

// Canvas shows what kept says of chat, in project. work is the chat's work, null while it is not known.
// mention puts a text in the box of the chat, and is null where there is none. pick is a ref to what
// shows an address here, as he asked for it in the chat.
export function Canvas({ chat, pick: picked, work, project, visible, kept, keep, onDirty, mention }) {
  const [loads, load] = useState(0), dirty = useRef(false), last = useRef(null), [title, setTitle] = useState("");
  // The work goes and comes with the connection, and what is shown stays meanwhile.
  if (work) last.current = work;
  const runs = [...(last.current?.runs || [])].sort((a, b) => Date.parse(b.at) - Date.parse(a.at));
  const diagrams = last.current?.diagrams || [], newest = diagrams[0];
  const follows = newest && !(Date.parse(runs[0]?.at) > Date.parse(newest.at)) ? diagramURL(chat, newest.name) : runs.length ? runURL(runs[0].id) : "";
  const path = kept.path || follows, at = path.split(/[?#]/)[0], own = OWN.exec(at);
  const gone = title === NOT_FOUND, [names, again] = useNames(visible && (!path || gone));
  const run = runs.find((r) => runURL(r.id) === at), name = own?.[3] && decodeURIComponent(own[3]);
  const diagram = diagrams.find((d) => diagramURL(chat, d.name) === at);
  const what = run ? run.name : diagram ? diagram.name : name || (at === NEW ? "New workflow" : title.replace(/^(Workflow|Diagram) /, ""));
  const says = mention && mentionOf(own, run?.plan && last.current.plans.find((p) => p.digest === run.plan), diagram);
  const show = (to) => { setTitle(""); keep({ path: to }); };
  // go shows another page here. The run form asks for a project, and the chat has one.
  const go = async (to) => {
    if (to && /^\/workflows\/new\/[^?]+$/.test(to) && project) to += "?" + new URLSearchParams({ project });
    // What is shown already is loaded again when that drops an edit of it, which he agrees to.
    if (to === kept.path && !dirty.current) return;
    if (dirty.current) {
      if (!(await leaving())) return;
      load((n) => n + 1);
    }
    show(to);
  };
  // Following what he asks for goes on.
  picked.current = (to) => { if (to !== path) go(to); };
  const choose = async (e) => {
    const el = e.currentTarget, res = await again(), pick = (label, to, on) => ({ label, checked: on, run: () => go(to) });
    openMenu(el, "Show on the canvas", [
      { head: "This chat" }, pick("Follow the newest", "", !kept.path), ...runs.map((r) => pick(saysRun(r), runURL(r.id), !!kept.path && r === run)), ...diagrams.map((d) => pick(d.name + ", a diagram", diagramURL(chat, d.name), !!kept.path && d === diagram)),
      { head: "Workflows" }, ...(res.ok ? res.data.map((n) => pick(n, editURL(n), n === name)) : [{ label: "They could not be read", why: res.data.why, run() {} }]), pick("New workflow", NEW, at === NEW)]);
  };
  return html`<aside class=${"canvas-view" + (kept.large ? " large" : "")} aria-label="Canvas of this chat" hidden=${!kept.shown}>
    <div class="canvas-head"><button type="button" class="nav chooser" aria-haspopup="menu" aria-label=${"Choose what the canvas shows, now " + (what || "nothing")} title=${what} onClick=${choose}><${Icon} name="flow" /><b class="name">${what || "Choose a workflow"}</b><${Icon} name="down" /></button><span class="spacer"></span>
      ${own?.[2] === "edit" && !gone && html`<${Btn} kind="sm" aria-label=${"Run " + name} onClick=${() => go("/workflows/new/" + own[3])}>Run<//>`}
      ${says && !gone && html`<${IconBtn} icon="chat" label="Mention it in the chat" onClick=${() => mention(says)} />`}
      <${IconBtn} icon="grow" label=${kept.large ? "Make the canvas smaller" : "Make the canvas larger"} aria-pressed=${String(!!kept.large)} onClick=${() => keep({ large: !kept.large })} /></div>
    ${!path ? html`<${Offer} title="Nothing on the canvas yet" text=${names?.ok && !names.data.length ? "There is no workflow yet. A workflow is a set of steps you save and run again." : "Choose a workflow. A plan your agent proposes, or a diagram it draws, shows here by itself."} runs=${[]} got=${names} choose=${go} />`
      : gone && html`<${Offer} title=${(what && what !== NOT_FOUND ? what : "What you chose") + " is no longer there"} runs=${runs.filter((r) => r !== run)} got=${names} choose=${go} />`}
    ${path && html`<div class="canvas-page" hidden=${gone}><${Page} key=${loads} path=${path} visible=${visible && !gone} beat=${ws.tree} run="" go=${go} moved=${(to) => keep({ path: to })} open=${(to, where) => OWN.test(to.split(/[?#]/)[0]) && !where ? go(to) : open(to, where)}
      onTitle=${setTitle} onDirty=${(d) => { dirty.current = d; onDirty(d); }} /></div>`}
  </aside>`;
}
