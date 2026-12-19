// munsu workbench: follows a task's journal and lets htmx show refusals. Event data is only ever
// set as text, never parsed as markup.
(function () {
  "use strict";

  // htmx leaves 4xx and 5xx responses unswapped; the workbench's are outcome fragments that say
  // why and what next, so they replace the target like a success does. A 401 carries HX-Redirect
  // to sign-in, which htmx follows instead.
  document.addEventListener("htmx:beforeSwap", function (e) {
    var xhr = e.detail.xhr;
    var html = (xhr.getResponseHeader("Content-Type") || "").indexOf("text/html") === 0;
    if (xhr.status >= 400 && xhr.status !== 401 && html) {
      e.detail.shouldSwap = true;
      e.detail.isError = false;
    }
  });

  function cell(cls, text) {
    var span = document.createElement("span");
    span.className = cls;
    span.textContent = text;
    return span;
  }

  function row(ev) {
    var li = document.createElement("li");
    li.className = "journal-row";
    li.dataset.seq = String(ev.seq);
    var at = new Date(ev.time);
    var time = document.createElement("time");
    time.className = "journal-time";
    time.dateTime = ev.time;
    time.textContent = isNaN(at) ? "" : at.toLocaleTimeString();
    li.appendChild(time);
    li.appendChild(cell("journal-kind", ev.kind));
    var who = [];
    if (ev.seat) who.push(ev.seat);
    if (ev.round) who.push("round " + ev.round);
    if (ev.exchange) who.push(ev.exchange);
    if (who.length) li.appendChild(cell("journal-who", who.join(" · ")));
    if (ev.detail) li.appendChild(cell("journal-detail", ev.detail));
    return li;
  }

  function follow(section) {
    var list = section.querySelector(".journal-rows");
    var status = section.querySelector("[data-status]");
    var kinds = (section.dataset.kinds || "").split(" ").filter(Boolean);
    var last = 0;
    // EventSource resends the last id it saw as Last-Event-ID when it reconnects, so the server
    // replays only what the page has not shown.
    var source = new EventSource(section.dataset.events);
    function say(text) { status.textContent = text; }
    source.addEventListener("open", function () { say("live"); });
    source.addEventListener("error", function () {
      say(source.readyState === EventSource.CLOSED ? "disconnected; reload the page" : "reconnecting");
    });
    function take(msg) {
      var ev;
      try { ev = JSON.parse(msg.data); } catch (_) { return; }
      if (typeof ev.seq !== "number" || ev.seq <= last) return;
      last = ev.seq;
      list.appendChild(row(ev));
      if (window.htmx) window.htmx.trigger(document.body, "journal");
      if (ev.kind === "task.stopped") {
        source.close();
        say("stopped");
      }
    }
    kinds.forEach(function (k) { source.addEventListener(k, take); });
    source.addEventListener("message", take);
  }

  // The task page's state section carries data-sig, which changes with the task's state, and
  // data-live while the task is live. When the sig changes, a refusal or a stop preview the page
  // shows answers a state that is gone, so it goes. Once the task stops (no data-live, or an inbox
  // section marked data-ended), the forms only a live task takes go too.
  var sig = null;
  function settle() {
    var state = document.getElementById("task-state");
    if (state) {
      var now = state.dataset.sig;
      if (sig !== null && now !== sig) {
        document.querySelectorAll("#outcome [data-stale], #inbox-outcome [data-stale], #send-outcome [data-stale]").forEach(function (el) { el.remove(); });
      }
      sig = now;
    }
    if ((state && !("live" in state.dataset)) || document.querySelector("#inbox[data-ended]")) {
      document.querySelectorAll("[data-live-only]").forEach(function (el) { el.remove(); });
    }
  }
  document.addEventListener("htmx:afterSettle", settle);

  // The task list's filter keeps to the rows whose id, project or layout has every word typed,
  // and filters again when the list refreshes.
  function filterTasks() {
    var input = document.getElementById("task-filter");
    var list = document.getElementById("tasks");
    if (!input || !list) return;
    var words = input.value.toLowerCase().split(/\s+/).filter(Boolean);
    var shown = 0;
    var rows = list.querySelectorAll(".task[data-task]");
    rows.forEach(function (row) {
      var text = (row.dataset.task + " " + row.querySelector(".task-meta").textContent).toLowerCase();
      var hit = words.every(function (w) { return text.indexOf(w) >= 0; });
      row.hidden = !hit;
      if (hit) shown++;
    });
    var none = list.querySelector("[data-filter-none]");
    if (!none && rows.length) {
      none = document.createElement("p");
      none.className = "muted filter-none";
      none.dataset.filterNone = "";
      list.appendChild(none);
    }
    if (none) {
      none.hidden = shown > 0 || !rows.length;
      none.textContent = "No task matches “" + input.value.trim() + "”.";
    }
  }
  document.addEventListener("input", function (e) {
    if (e.target.id === "task-filter") filterTasks();
  });
  document.addEventListener("htmx:afterSettle", filterTasks);

  // A hand-in's files collapse and expand together.
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-files]");
    if (!b) return;
    var open = b.dataset.files === "expand";
    document.querySelectorAll("details.diff-file").forEach(function (d) { d.open = open; });
  });

  function init() {
    document.querySelectorAll("[data-events]").forEach(follow);
    settle();
    filterTasks();
  }
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
