// munsu workbench: follows a task's journal and lets htmx show refusals. Event data is only ever
// set as text, never parsed as markup.
(function () {
  "use strict";

  // A paired browser may have accepted a self-signed certificate for this tab only.
  // Don't request a worker over HTTPS until opened as an installed app.
  if ("serviceWorker" in navigator && (location.protocol === "http:" || matchMedia("(display-mode: standalone)").matches)) {
    navigator.serviceWorker.register("/sw.js").catch(function () {});
  }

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

  // On network loss or page suspension, resume from the last event we actually handled.
  // A CLOSED response (e.g. revoked sign-in) isn't retried. Never replay a mutation.
  function stream(url, status, listen) {
    var target = new URL(url, location.href);
    var source;
    var done = false;
    function say(text) { status.textContent = text; }
    function pause() {
      if (done) return;
      if (source) source.close();
      source = null;
      say("reconnecting");
    }
    function stop(text) {
      pause();
      done = true;
      say(text);
    }
    function connect() {
      if (done || source) return;
      if (!navigator.onLine) return pause();
      source = new EventSource(target.href);
      source.addEventListener("open", function () { say("live"); });
      source.addEventListener("error", function () {
        if (!navigator.onLine) pause();
        else if (source.readyState === EventSource.CLOSED) stop("disconnected; reload the page");
        else say("reconnecting");
      });
      listen(function (kind, take) {
        source.addEventListener(kind, function (msg) {
          take(msg, stop);
          if (msg.lastEventId) target.searchParams.set("after", msg.lastEventId);
        });
      });
    }
    window.addEventListener("offline", pause);
    window.addEventListener("online", connect);
    window.addEventListener("pagehide", pause);
    window.addEventListener("pageshow", connect);
    connect();
  }

  function follow(section) {
    var list = section.querySelector(".journal-rows");
    var status = section.querySelector("[data-status]");
    var kinds = (section.dataset.kinds || "").split(" ").filter(Boolean);
    var last = 0;
    function take(msg, stop) {
      var ev;
      try { ev = JSON.parse(msg.data); } catch (_) { return; }
      if (typeof ev.seq !== "number" || ev.seq <= last) return;
      last = ev.seq;
      list.appendChild(row(ev));
      if (window.htmx) window.htmx.trigger(document.body, "journal");
      if (ev.kind === "task.stopped") {
        stop("stopped");
      }
    }
    stream(section.dataset.events, status, function (on) {
      kinds.forEach(function (k) { on(k, take); });
      on("message", take);
    });
  }

  // The task page's state section, a seat's, and a workflow run's, carries data-sig, which changes with its
  // state; the task page's carries data-live while the task is live. When the sig changes, a
  // refusal or a stop preview the page shows answers a state that is gone, so it goes. Once the
  // task stops (no data-live, or an inbox section marked data-ended), the forms only a live task
  // takes go too.
  var sig = null;
  function settle() {
    var state = document.getElementById("task-state");
    var signed = state || document.getElementById("seat-state") || document.getElementById("workflow-state");
    if (signed) {
      var now = signed.dataset.sig;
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

  // An action's result goes into an outcome slot, which can be far from the button that asked for
  // it, so it is scrolled to; one above the view shows from its top.
  document.addEventListener("htmx:afterSettle", function (e) {
    var slot = e.detail.target;
    var said = slot && /(^|-)outcome$/.test(slot.id) && slot.firstElementChild;
    if (said) said.scrollIntoView({ block: said.getBoundingClientRect().top < 0 ? "start" : "nearest" });
  });

  // The board's text filter keeps to the cards whose id, state, project, layout or harness has
  // every word typed, and filters again when the board refreshes.
  function filterTasks() {
    var input = document.getElementById("task-filter");
    var list = document.getElementById("tasks");
    if (!input || !list) return;
    var words = input.value.toLowerCase().split(/\s+/).filter(Boolean);
    var shown = 0;
    var rows = list.querySelectorAll(".task[data-task], .task[data-queued]");
    rows.forEach(function (row) {
      var text = ((row.dataset.task || row.dataset.queued) + " " + row.textContent).toLowerCase();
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

  // A refresh swaps the board, reviews or agents section whole; a link focused in it stays
  // focused, found again by its href, so the keyboard does not lose its place every few seconds.
  var refocus = null;
  document.addEventListener("htmx:beforeSwap", function (e) {
    var a = document.activeElement;
    refocus = a && a.getAttribute && e.detail.target.contains(a) ? a.getAttribute("href") : null;
  });
  document.addEventListener("htmx:afterSettle", function () {
    if (!refocus) return;
    var href = refocus;
    refocus = null;
    var to = Array.prototype.find.call(document.querySelectorAll("a[href]"), function (a) { return a.getAttribute("href") === href; });
    if (to) to.focus({ preventScroll: true });
  });

  // A hand-in's files collapse and expand together.
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-files]");
    if (!b) return;
    var open = b.dataset.files === "expand";
    document.querySelectorAll("details.diff-file").forEach(function (d) { d.open = open; });
  });

  // The activity page follows every run's new events: each streamed event's id is the cursor just
  // past it, which EventSource sends back as Last-Event-ID when it reconnects, so a reconnect
  // neither repeats nor skips. A run seen in the page is matched by uuid and seq, never twice.
  function followActivity(section) {
    var list = section.querySelector("[data-rows]");
    var status = section.querySelector("[data-status]");
    var seen = {};
    list.querySelectorAll("[data-run]").forEach(function (li) { seen[li.dataset.run + ":" + li.dataset.seq] = true; });
    function noteRow(cls, text) {
      var p = document.createElement("p");
      p.className = cls;
      p.textContent = text;
      list.parentNode.insertBefore(p, list);
    }
    function activity(msg) {
      var ev;
      try { ev = JSON.parse(msg.data); } catch (_) { return; }
      var key = ev.uuid + ":" + ev.seq;
      if (typeof ev.seq !== "number" || seen[key]) return;
      seen[key] = true;
      var li = row(ev);
      li.dataset.run = ev.uuid;
      li.dataset.seq = String(ev.seq);
      var a = document.createElement("a");
      a.className = "link mono";
      a.href = "/tasks/" + encodeURIComponent(ev.task) + "?uuid=" + encodeURIComponent(ev.uuid);
      a.textContent = ev.task;
      li.insertBefore(a, li.children[1] || null);
      list.insertBefore(li, list.firstChild);
      var none = section.querySelector("[data-none]");
      if (none) none.remove();
    }
    stream(section.dataset.activity, status, function (on) {
      on("activity", activity);
      on("gap", function (msg) {
        try { noteRow("note warn", JSON.parse(msg.data).note); } catch (_) {}
      });
      on("resync", function (msg) {
        try { noteRow("note warn", JSON.parse(msg.data).note + " (followed from now)"); } catch (_) {}
      });
    });
  }

  // The workflow editor's draft lives only in the page: it is marked unsaved as soon as a field
  // changes, leaving then asks, and a swap keeps the focus and where each diagram was scrolled.
  function editor() { return document.getElementById("editor"); }
  function touched(e) {
    var form = editor();
    if (!form || !form.contains(e.target) || e.target.id === "new-var") return;
    form.setAttribute("data-dirty", "");
    var note = form.querySelector("[data-unsaved]");
    if (note) note.hidden = false;
  }
  document.addEventListener("input", touched);
  document.addEventListener("change", touched);
  // A post of the form itself, which htmx did not take over, carries the draft with it.
  var posting = false;
  document.addEventListener("submit", function (e) {
    if (e.target === editor() && !e.defaultPrevented) posting = true;
  });
  window.addEventListener("beforeunload", function (e) {
    var form = editor();
    if (form && !posting && form.hasAttribute("data-dirty")) {
      e.preventDefault();
      e.returnValue = "";
    }
  });
  var focused = "", scrolled = null;
  document.addEventListener("htmx:beforeRequest", function (e) {
    if (e.detail.elt === editor()) focused = document.activeElement && document.activeElement.id;
  });
  // No answer, or one htmx does not swap in, is said on the page, which keeps the draft.
  function unanswered(e) {
    var slot = document.getElementById("editor-outcome");
    if (e.detail.elt !== editor() || !slot) return;
    var p = document.createElement("p");
    p.className = "note warn";
    p.textContent = "munsu serve did not take that; your draft is still here. Try again.";
    slot.replaceChildren(p);
    slot.scrollIntoView({ block: "nearest" });
  }
  document.addEventListener("htmx:sendError", unanswered);
  document.addEventListener("htmx:responseError", unanswered);
  document.addEventListener("htmx:beforeSwap", function () {
    var box = document.querySelector("[data-diagram]");
    scrolled = box && { left: box.scrollLeft, top: box.scrollTop };
  });
  document.addEventListener("htmx:afterSettle", function (e) {
    var box = document.querySelector("[data-diagram]");
    if (box && scrolled) {
      box.scrollLeft = scrolled.left;
      box.scrollTop = scrolled.top;
    }
    var form = editor();
    if (!form || !form.contains(e.target) && e.target !== form) return;
    var slot = document.getElementById("editor-outcome");
    if (slot && slot.firstElementChild) {
      slot.scrollIntoView({ block: "nearest" });
    } else if (focused) {
      var el = document.getElementById(focused);
      if (el) el.focus({ preventScroll: true });
    }
    focused = "";
  });

  function init() {
    document.querySelectorAll("[data-events]").forEach(follow);
    document.querySelectorAll("[data-activity]:not([data-activity=''])").forEach(followActivity);
    settle();
    filterTasks();
  }
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
