// munsu workbench: keyboard shortcuts and the go-to palette. Ctrl K (⌘ K) opens the palette over
// pages, live tasks and the links of the page; g t, g r, g a, g w, g e, g c, g i and g d go to
// tasks, reviews, agents, workflows, activity, cost, inbox and devices;
// / filters the task list (or opens the palette); ? lists the keys; j and k step through a
// hand-in's files. Bare keys never fire while a field or the seat terminal has focus. Fetched
// pages are read as text through DOMParser, never put in the page as markup.
(function () {
  "use strict";

  var palette = document.getElementById("palette");
  var help = document.getElementById("keys-help");
  if (!palette || !help) return;
  var q = palette.querySelector("[data-palette-q]");
  var list = palette.querySelector("#palette-list");
  var entries = [];
  var shown = [];
  var at = 0;

  function editable(el) {
    return !!el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName));
  }
  function inTerminal(el) {
    return !!(el && el.closest && el.closest("[data-term-screen]"));
  }

  function entry(title, href, group) {
    return { title: title, href: href, group: group };
  }

  // pageEntries are the fixed pages and what this page links to: its seats' terminals and
  // inboxes, its hand-ins, its lead inbox.
  function pageEntries() {
    var out = [entry("Tasks", "/", "Page"), entry("Reviews", "/reviews", "Page"), entry("Agents", "/agents", "Page"), entry("Workflows", "/workflows", "Page"), entry("Schedules", "/schedules", "Page"), entry("Activity", "/activity", "Page"), entry("Cost", "/cost", "Page"), entry("Search", "/search", "Page"), entry("Start a task", "/#start", "Action"),
      entry("Inbox of every task", "/inbox", "Page"), entry("Devices", "/devices", "Page")];
    var seen = {};
    document.querySelectorAll(".content a.link[href^='/']").forEach(function (a) {
      var href = a.getAttribute("href");
      if (seen[href]) return;
      seen[href] = true;
      var row = a.closest("[data-seat]");
      var title = (row ? row.dataset.seat + " " : "") + a.textContent.trim().replace(/\s+/g, " ");
      out.push(entry(title, href, "This page"));
    });
    return out;
  }

  // taskEntries fetches the task list and offers each live task and its lead inbox.
  function taskEntries() {
    return fetch("/", { headers: { "HX-Request": "true" }, credentials: "same-origin" })
      .then(function (res) { return res.ok ? res.text() : ""; })
      .then(function (html) {
        var doc = new DOMParser().parseFromString(html, "text/html");
        var out = [];
        doc.querySelectorAll("[data-task]").forEach(function (li) {
          var id = li.dataset.task;
          var state = li.querySelector(".pill");
          out.push(entry(id, "/tasks/" + encodeURIComponent(id), "Task" + (state ? " · " + state.textContent.trim() : "")));
          out.push(entry(id + " lead inbox", "/tasks/" + encodeURIComponent(id) + "/inbox", "Task"));
        });
        return out;
      })
      .catch(function () { return []; });
  }

  // score is how well text matches every word of query, in order of its letters; -1 for no match.
  function score(text, query) {
    text = text.toLowerCase();
    var words = query.toLowerCase().split(/\s+/).filter(Boolean);
    var total = 0;
    for (var i = 0; i < words.length; i++) {
      var w = words[i];
      var at = text.indexOf(w);
      if (at >= 0) { total += at === 0 ? 0 : 1; continue; }
      var j = 0, gaps = 0, last = -1;
      for (var k = 0; k < text.length && j < w.length; k++) {
        if (text[k] === w[j]) { if (last >= 0) gaps += k - last - 1; last = k; j++; }
      }
      if (j < w.length) return -1;
      total += 5 + gaps;
    }
    return total;
  }

  function render() {
    var query = q.value.trim();
    shown = entries
      .map(function (e, i) { return { e: e, s: query ? score(e.title + " " + e.group, query) : 0, i: i }; })
      .filter(function (x) { return x.s >= 0; })
      .sort(function (a, b) { return a.s - b.s || a.i - b.i; })
      .slice(0, 50)
      .map(function (x) { return x.e; });
    at = Math.min(at, Math.max(shown.length - 1, 0));
    list.textContent = "";
    if (!shown.length) {
      var none = document.createElement("li");
      none.className = "muted palette-none";
      none.textContent = "Nothing matches.";
      list.appendChild(none);
      return;
    }
    shown.forEach(function (e, i) {
      var li = document.createElement("li");
      li.id = "palette-opt-" + i;
      li.setAttribute("role", "option");
      li.setAttribute("aria-selected", i === at ? "true" : "false");
      li.dataset.i = String(i);
      var t = document.createElement("span");
      t.className = "palette-title";
      t.textContent = e.title;
      var g = document.createElement("span");
      g.className = "muted";
      g.textContent = e.group;
      li.appendChild(t);
      li.appendChild(g);
      list.appendChild(li);
    });
    q.setAttribute("aria-activedescendant", "palette-opt-" + at);
    var cur = list.children[at];
    if (cur && cur.scrollIntoView) cur.scrollIntoView({ block: "nearest" });
  }

  function go(e) {
    if (!e) return;
    palette.close();
    var url = new URL(e.href, location.href);
    if (url.pathname === location.pathname && url.hash) {
      var target = document.getElementById(url.hash.slice(1));
      if (target) {
        if (target.tagName === "DETAILS") target.open = true;
        target.scrollIntoView({ block: "start" });
        return;
      }
    }
    location.assign(e.href);
  }

  function openPalette() {
    if (palette.open) return;
    if (help.open) help.close();
    entries = pageEntries();
    q.value = "";
    at = 0;
    render();
    palette.showModal();
    q.focus();
    taskEntries().then(function (tasks) {
      entries = tasks.concat(entries);
      if (palette.open) render();
    });
  }

  q.addEventListener("input", function () { at = 0; render(); });
  q.addEventListener("keydown", function (e) {
    if (e.key === "ArrowDown") { at = Math.min(at + 1, shown.length - 1); render(); e.preventDefault(); }
    else if (e.key === "ArrowUp") { at = Math.max(at - 1, 0); render(); e.preventDefault(); }
    else if (e.key === "Enter") { go(shown[at]); e.preventDefault(); }
    // A search field's Escape would only clear it; in the palette it closes.
    else if (e.key === "Escape") { palette.close(); e.preventDefault(); }
  });
  list.addEventListener("click", function (e) {
    var li = e.target.closest("[data-i]");
    if (li) go(shown[Number(li.dataset.i)]);
  });
  // A tap on the backdrop, outside the dialog's box, closes it.
  [palette, help].forEach(function (d) {
    d.addEventListener("click", function (e) {
      if (e.target === d) d.close();
    });
  });
  help.querySelector("[data-close]").addEventListener("click", function () { help.close(); });
  document.querySelectorAll("[data-palette-open]").forEach(function (b) { b.addEventListener("click", openPalette); });

  // step moves to the next (1) or previous (-1) file of a hand-in from the one at the top of the
  // view, below the sticky top bar, and opens it.
  function step(dir) {
    var files = Array.prototype.slice.call(document.querySelectorAll("details.diff-file"));
    if (!files.length) return false;
    var bar = document.querySelector(".topbar");
    var top = (bar ? bar.getBoundingClientRect().bottom : 0) + 8;
    var f = null;
    files.forEach(function (x) {
      var y = x.getBoundingClientRect().top;
      if (dir > 0 && !f && y > top + 2) f = x;
      if (dir < 0 && y < top - 2) f = x;
    });
    if (!f) f = dir > 0 ? files[files.length - 1] : files[0];
    f.open = true;
    f.scrollIntoView({ block: "start" });
    f.querySelector("summary").focus({ preventScroll: true });
    return true;
  }

  var prefix = 0;
  document.addEventListener("keydown", function (e) {
    if (e.defaultPrevented || e.isComposing) return;
    var t = e.target;
    if ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === "k") {
      // Ctrl K in the seat terminal is the seat's key.
      if (inTerminal(t)) return;
      e.preventDefault();
      if (palette.open) palette.close(); else openPalette();
      return;
    }
    if (e.ctrlKey || e.metaKey || e.altKey || editable(t) || inTerminal(t) || palette.open) return;
    if (help.open && e.key !== "?") return;
    var now = Date.now();
    if (prefix && now - prefix < 1200) {
      prefix = 0;
      var to = { t: "/", r: "/reviews", a: "/agents", w: "/workflows", e: "/activity", c: "/cost", i: "/inbox", d: "/devices" }[e.key];
      if (to) { e.preventDefault(); location.assign(to); }
      return;
    }
    prefix = 0;
    switch (e.key) {
      case "g":
        prefix = now;
        break;
      case "/": {
        e.preventDefault();
        var filter = document.getElementById("task-filter");
        // The filter is hidden while no task is live; then / opens the palette.
        if (filter && filter.offsetParent !== null) { filter.focus(); filter.select(); } else openPalette();
        break;
      }
      case "?":
        e.preventDefault();
        if (help.open) help.close(); else help.showModal();
        break;
      case "j":
        if (step(1)) e.preventDefault();
        break;
      case "k":
        if (step(-1)) e.preventDefault();
        break;
    }
  });
})();
