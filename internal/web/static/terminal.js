// munsu workbench: a seat's terminal. The server streams the seat's screen as frames of rows
// (scrollback first, SGR colors only), and this draws each in xterm.js. For a seat that takes
// input, xterm's keys are batched and posted in order to the seat's input route; the server puts
// the seat on hold for the typing and takes it off when typing idles or this page leaves.
(function () {
  "use strict";

  var KEYS = { esc: "\x1b", tab: "\t", "ctrl-c": "\x03", up: "\x1b[A", down: "\x1b[B", right: "\x1b[C", left: "\x1b[D", enter: "\r" };
  var BATCH_MS = 25;

  function open(section) {
    var stream = section.dataset.termStream;
    var inputURL = section.dataset.termInput || "";
    var leaveURL = section.dataset.termLeave || "";
    var status = section.querySelector("[data-term-status]");
    var notice = section.querySelector("[data-term-notice]");
    var holdPill = section.querySelector("[data-term-hold]");
    var term = new window.Terminal({
      convertEol: false,
      cursorBlink: !!inputURL,
      disableStdin: !inputURL,
      fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--mono") || "monospace",
      fontSize: window.matchMedia("(max-width: 600px)").matches ? 11 : 13,
      scrollback: 2000
    });
    var fit = new window.FitAddon.FitAddon();
    term.loadAddon(fit);
    term.open(section.querySelector("[data-term-screen]"));

    var view = "";
    var frame = null;
    var pending = null;
    var ended = false;

    function say(text) { status.textContent = text; }
    function tell(why, step) {
      if (ended) return;
      if (!why) {
        notice.hidden = true;
        notice.textContent = "";
        return;
      }
      notice.hidden = false;
      notice.textContent = step ? why + ". Next step: " + step : why;
    }

    // size fits the terminal's rows to its box, and its columns to the seat pane's width when the
    // server knows it, so a seat's full-width screen is not rewrapped; the box scrolls sideways.
    function size() {
      var d = fit.proposeDimensions();
      if (!d || isNaN(d.cols) || isNaN(d.rows)) return;
      var cols = frame && frame.cols ? frame.cols : d.cols;
      if (term.cols !== cols || term.rows !== d.rows) term.resize(Math.max(cols, 2), Math.max(d.rows, 2));
    }

    function atBottom() {
      var b = term.buffer.active;
      return b.viewportY >= b.baseY;
    }

    function draw(f) {
      frame = f;
      size();
      var lines = f.lines || [];
      var out = "\x1b[?25l\x1b[0m\x1b[H\x1b[2J\x1b[3J" + lines.join("\x1b[0m\r\n") + "\x1b[0m";
      var bottom = Math.min(lines.length, term.rows) - 1;
      var row = bottom - ((f.rows || 0) - 1 - f.y);
      if (f.y >= 0 && row >= 0 && f.rows > 0) {
        out += "\x1b[" + (row + 1) + ";" + (f.x + 1) + "H\x1b[?25h";
      }
      term.write(out);
    }

    // A viewer scrolled up to read keeps their place; the newest frame draws once they are back.
    function take(f) {
      if (atBottom()) {
        pending = null;
        draw(f);
      } else {
        pending = f;
      }
    }
    term.onScroll(function () {
      if (pending && atBottom()) take(pending);
    });
    window.addEventListener("resize", function () {
      if (frame) draw(frame);
      else size();
    });

    var source = new EventSource(stream);
    function json(msg) {
      try { return JSON.parse(msg.data); } catch (_) { return null; }
    }
    source.addEventListener("open", function () { say("live"); });
    source.addEventListener("error", function () {
      if (inputURL) disconnect();
      else say(source.readyState === EventSource.CLOSED ? "disconnected; reload the page" : "reconnecting");
    });
    source.addEventListener("view", function (msg) {
      var v = json(msg);
      if (v && typeof v.view === "string") {
        view = v.view;
        if (queue) schedule();
      }
    });
    source.addEventListener("screen", function (msg) {
      var f = json(msg);
      if (!f || !Array.isArray(f.lines)) return;
      if (!refused) tell("");
      take(f);
    });
    // The server says when a typing session, and the hold it put on the seat, opens and ends.
    source.addEventListener("typing", function (msg) {
      var t = json(msg);
      if (t && holdPill) holdPill.hidden = !t.typing;
    });
    source.addEventListener("notice", function (msg) {
      var n = json(msg);
      if (n && !refused) tell(n.why, n.step);
    });
    source.addEventListener("end", function (msg) {
      var n = json(msg);
      if (n) tell(n.why, n.step);
      finish("ended");
    });

    // A stream owns one view. Never move queued or in-flight keys to a replacement.
    function discard() {
      queue = "";
      clearTimeout(timer);
      timer = 0;
      arm(false);
    }
    function disable(on) {
      term.options.disableStdin = on;
      section.querySelectorAll("[data-term-key]").forEach(function (b) { b.disabled = on; });
    }
    function finish(state) {
      ended = true;
      source.close();
      view = "";
      discard();
      say(state);
      if (holdPill) holdPill.hidden = true;
      disable(true);
    }
    function disconnect() {
      if (ended) return;
      tell(busy ? "Delivery of the last batch is unknown. Queued keys discarded." : "Connection lost. Queued keys discarded.");
      finish("disconnected");
      var link = document.createElement("a");
      link.href = location.pathname;
      link.textContent = "Reopen terminal";
      notice.append(" ", link);
    }

    if (!inputURL) {
      window.addEventListener("pagehide", function () { source.close(); });
      return;
    }

    // Input is posted one batch at a time, so the seat gets the keys in the order they were typed.
    // The queue holds the batch form-encoded: onData's text as UTF-8, and onBinary's, whose
    // characters are each one byte (a mouse report in binary mode), as those bytes.
    var queue = "";
    var busy = false;
    var timer = 0;
    var refused = false;
    function flush() {
      timer = 0;
      if (busy || !queue || !view || ended) return;
      var data = queue;
      queue = "";
      busy = true;
      fetch(inputURL, {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: "view=" + encodeURIComponent(view) + "&data=" + data
      }).then(function (res) {
        if (res.status === 204) return;
        if (res.status === 401) {
          disconnect();
          window.location.assign("/login");
          return;
        }
        return res.json().then(function (body) {
          if (ended) return;
          if (!body || !body.refused) return disconnect();
          discard();
          refused = true;
          disable(true);
          tell("Last batch refused. Queued keys discarded. " + body.refused.why, body.refused.step);
          var resume = document.createElement("button");
          resume.type = "button";
          resume.textContent = "Resume typing";
          resume.addEventListener("click", function () {
            if (ended) return;
            refused = false;
            tell("");
            disable(false);
            term.focus();
          });
          notice.append(" ", resume);
        }, disconnect);
      }, function () {
        disconnect();
      }).then(function () {
        busy = false;
        if (queue) schedule();
      });
    }
    function schedule() {
      if (!timer) timer = window.setTimeout(flush, BATCH_MS);
    }
    function queueEncoded(encoded) {
      if (ended || refused) return;
      queue += encoded;
      schedule();
    }
    function type(data) { queueEncoded(encodeURIComponent(data)); }
    // Ctrl on the key bar is a one-shot modifier: the next letter or one of @[\]^_ typed becomes
    // its control character, as a hardware Ctrl makes it.
    var ctrlKey = section.querySelector('[data-term-key="ctrl"]');
    var ctrl = false;
    function arm(on) {
      ctrl = on;
      if (ctrlKey) ctrlKey.setAttribute("aria-pressed", on ? "true" : "false");
    }
    function typed(data) {
      if (ctrl && data.length === 1) {
        var c = data.toUpperCase().charCodeAt(0);
        if (c >= 64 && c <= 95) data = String.fromCharCode(c - 64);
      }
      if (ctrl) arm(false);
      type(data);
    }
    function typeBytes(data) {
      var out = "";
      for (var i = 0; i < data.length; i++) {
        out += "%" + (0x100 + (data.charCodeAt(i) & 0xff)).toString(16).slice(1);
      }
      queueEncoded(out);
    }
    term.onData(typed);
    term.onBinary(typeBytes);
    section.querySelectorAll("[data-term-key]").forEach(function (b) {
      // A key bar button keeps the focus, and with it a phone's keyboard, on the terminal.
      b.addEventListener("mousedown", function (e) { e.preventDefault(); });
      b.addEventListener("click", function () {
        if (b.dataset.termKey === "ctrl") {
          arm(!ctrl);
        } else {
          var k = KEYS[b.dataset.termKey];
          if (ctrl) arm(false);
          if (k) type(k);
        }
      });
    });

    // Leaving ends this page's view, and with it the typing session and the hold it put on.
    window.addEventListener("pagehide", function () {
      var leaving = view;
      disconnect();
      if (!leaving) return;
      fetch(leaveURL, {
        method: "POST",
        credentials: "same-origin",
        keepalive: true,
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({ view: leaving })
      }).catch(function () {});
    });
    term.focus();
  }

  function init() {
    if (!window.Terminal || !window.FitAddon) return;
    document.querySelectorAll("[data-term-stream]").forEach(open);
  }
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
