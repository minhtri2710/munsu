// The workspace: it reads the tab from the address and draws it.
import { html, render, useState, useFeed, startStream, seatURL } from "./lib.js";
import { Overlays, Mark, Empty } from "./kit.js";
import { Conversation } from "./conversation.js";
import { Composer } from "./composer.js";
import { Terminal } from "./terminal.js";
import { Changes, Diff } from "./changes.js";

function Seat({ run, seat, view, open }) {
  const key = [run.uuid, seat.name, seat.gen].join(" ");
  const props = { run, seat, visible: true, open, show: (v) => open(seatURL(run.id, seat.name, v)) };
  return html`<div class="view" key=${key}>${view === "terminal" ? html`<${Terminal} ...${props} />` : html`<${Conversation} ...${props} /><${Composer} ...${props} />`}</div>`;
}

function Tab({ at, tree, open }) {
  const url = new URL(at, location.origin), [, , id, what, name, view] = url.pathname.split("/").map(decodeURIComponent);
  const run = tree.runs.find((r) => r.id === id);
  if (!run) return html`<${Empty} title="No tab"><p>Choose an agent.</p><//>`;
  const seat = run.seats.find((s) => s.name === name);
  if (what === "seats" && seat) return html`<${Seat} run=${run} seat=${seat} view=${view} open=${open} />`;
  if (what === "handin" && url.searchParams.get("file")) return html`<${Diff} run=${run} sha=${name} file=${url.searchParams.get("file")} visible open=${open} />`;
  return html`<${Empty} title=${run.id}><p>${run.state}</p><//>`;
}

function Shell() {
  const { tree, state } = useFeed();
  const [at, open] = useState(new URLSearchParams(location.search).get("at") || "/");
  const run = tree?.runs?.find((r) => at.startsWith("/tasks/" + r.id + "/"));
  return html`<div class="frame panel">
    <nav id="side" aria-label="Workbench"><p class="muted">${state}</p>${(tree?.runs || []).map((r) => r.seats.map((s) => html`<button type="button" class="nav" onClick=${() => open(seatURL(r.id, s.name))}><${Mark} kind=${s.harness} state=${s.state} />${r.id} / ${s.name}</button>`))}</nav>
    <main id="panes"><section class="pane">${tree?.runs && html`<${Tab} at=${at} tree=${tree} open=${open} />`}</section></main>
    <aside id="panel" aria-label="Changes and review">${run && html`<${Changes} run=${run} sha=${run.sha} visible open=${open} close=${() => {}} />`}</aside>
  </div><${Overlays} />`;
}

render(html`<${Shell} />`, document.getElementById("app"));
startStream();
