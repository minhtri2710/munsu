package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

type sse struct{ event, data string }

// follow opens a workspace window as c, shows a seat's terminal in it for run uuid and
// generation gen, and sends that channel's events, and the window's end, to the channel until
// cancel closes the window.
func follow(t *testing.T, c *http.Client, base, id, seat, uuid string, gen int) (<-chan sse, context.CancelFunc) {
	t.Helper()
	in, cancel := window(t, c, base, nil)
	t.Cleanup(cancel)
	conn := connOf(t, nextEvent(t, in, "conn"))
	body, err := json.Marshal(map[string]any{"rev": 1, "channels": []channel{{Key: "1", Kind: "terminal", Task: id, Seat: seat, UUID: uuid, Gen: gen}}})
	noErr(t, err)
	req, err := http.NewRequestWithContext(t.Context(), "POST", base+"/ui/events/"+conn, bytes.NewReader(body))
	noErr(t, err)
	req.Header.Set("Origin", base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	res, err := c.Do(req)
	noErr(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("channels: %d", res.StatusCode)
	}
	ch := make(chan sse, 256)
	go func() {
		defer close(ch)
		for ev := range in {
			switch ev.event {
			case "ch":
				var said struct {
					Event string
					Data  json.RawMessage
				}
				if json.Unmarshal([]byte(ev.data), &said) == nil {
					ch <- sse{said.Event, string(said.Data)}
				}
			case "end":
				ch <- sse(ev)
			}
		}
	}()
	return ch, cancel
}

// next is the stream's next event of kind whose data holds want.
func next(t *testing.T, ch <-chan sse, kind, want string) sse {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("the stream ended before a %s event holding %q", kind, want)
			}
			if ev.event == kind && strings.Contains(ev.data, want) {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event holding %q", kind, want)
		}
	}
}

func viewID(t *testing.T, ch <-chan sse) string {
	t.Helper()
	var v struct{ View string }
	noErr(t, json.Unmarshal([]byte(next(t, ch, "view", "").data), &v))
	return v.View
}

// TestSeatTerminal drives a seat's terminal as the lead would from a browser: the screen
// streams, keys reach the pane, the first key of a session puts the seat on hold and the hold
// comes off when the typing idles, the page leaves, the stream drops or the sign-in ends, a hold
// the lead put on stays, and each session's start and end are in the journal without the text.
// Each refusal (a headless seat, a host that cannot type, a dead pane, a closed view, a stopped
// task, no sign-in, a cross-origin post) has the valid case beside it.
func TestSeatTerminal(t *testing.T) {
	r := newRig(t, Config{TermPoll: 20 * time.Millisecond, TermIdle: 400 * time.Millisecond})
	// fake gets a headless mode, and layout term a headless reader, which a review of a hand-in
	// opens.
	noErr(t, os.WriteFile(r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [sh, -c, \"echo fake 1.2.3\"]\ncommand: [fakeagent]\nisolate:\n  argv: [--isolated]\nheadless: {args: [-p], format: claude-stream-json}\n"), 0o600))
	a, err := harness.Load("fake", r.h.Harnesses())
	noErr(t, err)
	v := &harness.Verified{}
	for _, row := range []harness.VerifiedRow{{Harness: "fake", Version: "1.2.3", Provider: "direct", Args: a.ArgsKey("", "", nil), Date: "2026-12-18"},
		{Harness: "fake", Version: "1.2.3", Provider: "clone", Args: a.ArgsKey("", "", nil), Date: "2026-12-18", Headless: true}} {
		noErr(t, v.Record(r.h, row))
	}
	noErr(t, os.MkdirAll(r.h.Layouts(), 0o700))
	noErr(t, os.WriteFile(r.h.Layouts("term.yaml"), []byte("name: term\nreview_on_demand: true\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))

	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, _ := do(t, browser, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"term.t"}, "project": {"app"}, "brief": {"b"}, "layout": {"term"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	const seat, reader = "term.t/soldier-1", "term.t/reviewer-1.r1"
	base := "/tasks/term.t/seats/soldier-1/terminal"
	e := task.Env{Home: r.h, Sys: task.OS()}
	tk, err := task.Load(e, "term.t")
	noErr(t, err)
	noErr(t, tk.TakeHandin(e, r.sha))
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks/term.t/review", hx, url.Values{"uuid": {tk.UUID}}}); res.StatusCode != 200 {
		t.Fatalf("review: %d %s", res.StatusCode, body)
	}
	held := func() bool {
		_, err := os.Lstat(tk.SeatDir("soldier-1").Hold())
		return err == nil
	}
	journal := func() []taskdir.Event {
		evs, err := tk.Dir().ReadEvents(0)
		noErr(t, err)
		var out []taskdir.Event
		for _, ev := range evs {
			if strings.HasPrefix(ev.Kind, "terminal.") {
				out = append(out, ev)
			}
		}
		return out
	}
	typed := func(n int, end string) {
		t.Helper()
		var j []taskdir.Event
		testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool {
			j = journal()
			return len(j) >= n && j[n-1].Kind == taskdir.EventTerminalTyped && strings.Contains(j[n-1].Detail, "ended "+end)
		}, "terminal.typed %d ending %s; journal %v", n, end, &j)
	}
	input := func(c *http.Client, h map[string]string, view, data string) (int, string) {
		res, body := do(t, c, r.srv, call{"POST", base + "/input", h, url.Values{"view": {view}, "data": {data}}})
		return res.StatusCode, body
	}

	// The task page links each seat's terminal, whose address is the workspace under its own
	// policy: no inline styles or scripts.
	if _, body := do(t, browser, r.srv, call{"GET", "/tasks/term.t", nil, nil}); !strings.Contains(body, `href="`+base+`"`) {
		t.Error("the task page does not link the seat's terminal")
	}
	res, body := do(t, browser, r.srv, call{"GET", base, map[string]string{"Sec-Fetch-Mode": "navigate"}, nil})
	if p := res.Header.Get("Content-Security-Policy"); res.StatusCode != 200 || !strings.Contains(body, "ui/shell.js") || !strings.Contains(p, "style-src 'self';") || strings.Contains(p, "unsafe") {
		t.Fatalf("terminal tab: %d %v %s", res.StatusCode, res.Header, body)
	}

	// The screen streams, and again only when it changes.
	r.host.show(seat, "\x1b[32m$\x1b[0m ready")
	ch, cancel := follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	view := viewID(t, ch)
	next(t, ch, "screen", "ready")
	r.host.show(seat, "$ ready", "$ next")
	next(t, ch, "screen", "next")

	// The first key of a session puts the seat on hold and journals the session; the keys reach
	// the pane as typed. Typing idles: the hold comes off, and the end is journaled with counts.
	const secret = "s3cr3t-typed"
	if code, body := input(browser, same, view, secret+"\r"); code != 204 {
		t.Fatalf("input: %d %s", code, body)
	}
	if !held() {
		t.Error("the first key did not put the seat on hold")
	}
	if code, _ := input(browser, same, view, "\x03"); code != 204 || r.host.typedInto(seat) != secret+"\r\x03" {
		t.Errorf("input: %d, pane got %q", code, r.host.typedInto(seat))
	}
	typed(2, task.TypingIdle)
	if held() {
		t.Error("an idle session left the seat on hold")
	}
	// The stream tells the page the session, and its hold, opened and then ended.
	next(t, ch, "typing", `"typing":true`)
	next(t, ch, "typing", `"typing":false`)
	if j := journal(); j[0].Kind != taskdir.EventTerminalTyping || j[0].Seat != "soldier-1" || !strings.Contains(j[1].Detail, "14 bytes in 2 sends") || !strings.Contains(j[1].Detail, "hold taken off") {
		t.Errorf("journal %+v", j)
	}

	// A session's hold is the workbench's, as the task page says, until munsu hold takes it over
	// during the session: then the session's end leaves it on. munsu hold --off takes it off.
	// The sole stream runs its idle check before each View. Park it inside View so
	// the typing session cannot idle out before the takeover or the stop.
	park := func() func() {
		entered, resumeView := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resumeView) })
		t.Cleanup(release)
		gate := func() { close(entered); <-resumeView }
		r.host.beforeView.Store(&gate)
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("stream did not reach the screen gate")
		}
		return release
	}
	release := park()
	if code, _ := input(browser, same, view, "k"); code != 204 || !held() || !task.HeldByWorkbench(tk.Dir(), "soldier-1") {
		t.Fatalf("input: %d, held %v", code, held())
	}
	if _, body := do(t, browser, r.srv, call{"GET", "/tasks/term.t", nil, nil}); !strings.Contains(body, "workbench") {
		t.Error("the task page does not say the workbench holds the seat")
	}
	// The seat's page offers no way to take that hold off under the typing, and a post is refused.
	seatPage := strings.TrimSuffix(base, "/terminal")
	off := call{"POST", seatPage + "/hold", hx, url.Values{"uuid": {tk.UUID}, "gen": {"1"}, "off": {"1"}}}
	if _, body := do(t, browser, r.srv, call{"GET", seatPage, nil, nil}); !strings.Contains(body, "while the lead types") || strings.Contains(body, seatPage+"/hold\"") {
		t.Errorf("the seat's page while the lead types: %s", body)
	}
	if res, body := do(t, browser, r.srv, off); res.StatusCode != 409 || !strings.Contains(body, "is typing") || !held() {
		t.Errorf("hold off under a typing session: %d, held %v: %s", res.StatusCode, held(), body)
	}
	// A serve that ended mid-session left that hold, which no typing of the next one ends: its
	// page names munsu hold --off.
	again, err := New(Config{Home: r.h, Load: func() (task.Env, error) { return task.Env{}, errors.New("restarted") },
		Auth: func(s string) bool { return s == token }, Log: log.New(io.Discard, "", 0)})
	noErr(t, err)
	restarted := httptest.NewServer(again)
	_, body = do(t, http.DefaultClient, restarted.URL, call{"GET", "/tasks/term.t", map[string]string{"Authorization": "Bearer " + token}, nil})
	restarted.Close()
	if !strings.Contains(body, "munsu hold --off "+seat) || strings.Contains(body, "while the lead types") {
		t.Error("a restarted serve's task page does not name munsu hold --off for the hold left behind")
	}
	noErr(t, task.Hold(e, seat, true))
	if task.HeldByWorkbench(tk.Dir(), "soldier-1") {
		t.Error("munsu hold left the hold the workbench's")
	}
	release()
	typed(4, task.TypingIdle)
	if j := journal(); !held() || !strings.Contains(j[3].Detail, "no longer the workbench's") {
		t.Errorf("a hold munsu hold took over: held %v, journal %+v", held(), j)
	}
	noErr(t, task.Hold(e, seat, false))
	if held() {
		t.Error("munsu hold --off left the seat on hold")
	}
	noErr(t, task.Hold(e, seat, true))
	if res, body := do(t, browser, r.srv, off); res.StatusCode != 200 || held() {
		t.Errorf("hold off once the typing ended: %d, held %v: %s", res.StatusCode, held(), body)
	}

	// A hold the lead put on stays through a session, which leave ends.
	noErr(t, task.Hold(e, seat, true))
	if code, _ := input(browser, same, view, "y"); code != 204 {
		t.Fatalf("input on hold: %d", code)
	}
	if res, _ := do(t, browser, r.srv, call{"POST", base + "/leave", same, url.Values{"view": {view}}}); res.StatusCode != 204 {
		t.Fatalf("leave: %d", res.StatusCode)
	}
	typed(6, task.TypingLeft)
	if j := journal(); !held() || !strings.Contains(j[4].Detail, "on hold already") || !strings.Contains(j[5].Detail, "stays on the hold") {
		t.Errorf("a hold the lead put on: held %v, journal %+v", held(), j)
	}
	// The view left: its keys are refused, and the nearest valid case, a new view, types.
	if code, body := input(browser, same, view, "z"); code != 409 || !strings.Contains(body, "closed") || !strings.Contains(body, "reload the page") {
		t.Errorf("input into a closed view: %d %s", code, body)
	}
	cancel()
	noErr(t, task.Hold(e, seat, false))

	// A stream that drops ends the session it typed in.
	ch, cancel = follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	view = viewID(t, ch)
	if code, _ := input(browser, same, view, "z"); code != 204 || !held() {
		t.Fatalf("input: %d, held %v", code, held())
	}
	cancel()
	typed(8, task.TypingLeft)
	if held() {
		t.Error("a dropped stream left the seat on hold")
	}

	// The seat's last view leaves while an input to it is between its view check and its typing:
	// the input types nothing and puts no hold on, as no stream would end it. The nearest valid
	// case, input to a view still open, types and holds.
	ch, cancel = follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	view = viewID(t, ch)
	before := r.host.typedInto(seat)
	left := 0
	leave := func() {
		res, _ := do(t, browser, r.srv, call{"POST", base + "/leave", same, url.Values{"view": {view}}})
		left = res.StatusCode
	}
	r.beforeLoad.Store(&leave)
	if code, body := input(browser, same, view, "r"); code != 409 || left != 204 || !strings.Contains(body, "closed") || held() || r.host.typedInto(seat) != before {
		t.Errorf("input that raced the last leave: %d %s, leave %d, held %v, typed %q", code, body, left, held(), r.host.typedInto(seat)[len(before):])
	}
	cancel()
	ch, cancel = follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	view = viewID(t, ch)
	if code, _ := input(browser, same, view, "r"); code != 204 || !held() {
		t.Fatalf("input to an open view: %d, held %v", code, held())
	}
	cancel()
	typed(10, task.TypingLeft)
	if held() {
		t.Error("a dropped stream left the seat on hold")
	}

	// A sign-in that ends ends the stream, and the session with it.
	other := client(t)
	if res, _ := do(t, other, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatal("second sign-in")
	}
	ch, _ = follow(t, other, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	view = viewID(t, ch)
	if code, _ := input(other, same, view, "w"); code != 204 {
		t.Fatalf("input: %d", code)
	}
	// Another sign-in cannot post to this view.
	if code, _ := input(browser, same, view, "q"); code != 409 {
		t.Errorf("input into another sign-in's view: %d, want 409", code)
	}
	do(t, other, r.srv, call{"POST", "/logout", same, nil})
	next(t, ch, "end", "sign-in ended")
	typed(12, task.TypingExpired)

	// Without a session nothing is typed; a cross-origin post with one is refused too.
	ch, cancel = follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	view = viewID(t, ch)
	before = r.host.typedInto(seat)
	anon := client(t)
	if code, _ := input(anon, same, view, "x"); code != 401 {
		t.Errorf("input without a session: %d, want 401", code)
	}
	if code, _ := input(browser, map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, view, "x"); code != 403 {
		t.Errorf("cross-origin input: %d, want 403", code)
	}
	for _, in := range []call{{"GET", base, map[string]string{"HX-Request": "true"}, nil}, {"GET", "/ui/events", map[string]string{"Accept": "text/event-stream"}, nil},
		{"POST", base + "/leave", same, url.Values{"view": {view}}}} {
		if res, _ := do(t, anon, r.srv, in); res.StatusCode != 401 {
			t.Errorf("%s %s without a session: %d, want 401", in.method, in.path, res.StatusCode)
		}
	}
	if res, _ := do(t, anon, r.srv, call{"GET", base, map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}); res.StatusCode != 303 {
		t.Errorf("terminal tab without a session: %d, want 303", res.StatusCode)
	}
	if got := r.host.typedInto(seat); got != before {
		t.Errorf("a refused post typed %q", got[len(before):])
	}

	// A headless seat shows its run's activity, read-only: no reply text, and no keys.
	tr, err := task.Load(e, "term.t")
	noErr(t, err)
	// A run that wrote nothing yet shows no lines, as a list the page can walk.
	noErr(t, os.WriteFile(tr.SeatDir("reviewer-1.r1").HeadlessOut(), nil, 0o600))
	quiet, qcancel := follow(t, browser, r.srv, tk.ID, "reviewer-1.r1", tk.UUID, 0)
	next(t, quiet, "screen", `"lines":[]`)
	noErr(t, os.WriteFile(tr.SeatDir("reviewer-1.r1").HeadlessOut(), []byte(`{"type":"system","subtype":"init","model":"m1"}`+"\n"+
		`{"type":"assistant","message":{"content":[{"type":"text","text":"private reply"}]}}`+"\n"), 0o600))
	next(t, quiet, "screen", "session started, model m1")
	qcancel()
	hbase := "/tasks/term.t/seats/reviewer-1.r1/terminal"
	hch, hcancel := follow(t, browser, r.srv, tk.ID, "reviewer-1.r1", tk.UUID, 0)
	opened := next(t, hch, "view", "runs headless")
	if !strings.Contains(opened.data, "munsu send "+reader) || strings.Contains(opened.data, `"input"`) {
		t.Errorf("headless seat's view: %s", opened.data)
	}
	var hv struct{ View string }
	noErr(t, json.Unmarshal([]byte(opened.data), &hv))
	hview := hv.View
	if ev := next(t, hch, "screen", "session started, model m1"); strings.Contains(ev.data, "private reply") {
		t.Errorf("the headless view shows a reply's text: %s", ev.data)
	}
	if res, body := do(t, browser, r.srv, call{"POST", hbase + "/input", same, url.Values{"view": {hview}, "data": {"x"}}}); res.StatusCode != 409 || !strings.Contains(body, "headless") {
		t.Errorf("input into a headless seat: %d %s", res.StatusCode, body)
	}
	sd := tr.SeatDir("reviewer-1.r1")
	st, err := sd.Seat()
	noErr(t, err)
	st.Gen++
	noErr(t, store.WriteYAML(sd.SeatYAML(), st))
	noErr(t, os.WriteFile(sd.HeadlessOut(), []byte(`{"type":"system","subtype":"init","model":"m2"}`+"\n"), 0o600))
	next(t, hch, "screen", "session started, model m2")
	hcancel()

	// A host that cannot type shows the pane read-only; with the ability it takes keys again.
	r.host.mu.Lock()
	r.host.noType = true
	r.host.mu.Unlock()
	tch, tcancel := follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	if ev := next(t, tch, "view", "cannot type"); !strings.Contains(ev.data, "munsu attach "+seat) || strings.Contains(ev.data, `"input"`) {
		t.Errorf("a host that cannot type: %s", ev.data)
	}
	tcancel()
	r.host.mu.Lock()
	r.host.noType = false
	r.host.mu.Unlock()

	// A seat whose state the host cannot read, or that wrote no ident, takes no keys and gets no
	// hold; the nearest valid case, the same seat readable with its ident, types below.
	before = r.host.typedInto(seat)
	r.host.setUnknown(true)
	if code, body := input(browser, same, view, "u"); code != 409 || !strings.Contains(body, "is unknown, so nothing was typed") || !strings.Contains(body, "munsu ls "+seat) || held() {
		t.Errorf("input into a seat whose state is unknown: %d %s, held %v", code, body, held())
	}
	r.host.setUnknown(false)
	ident := tk.SeatDir("soldier-1").Ident()
	saved, err := os.ReadFile(ident)
	noErr(t, err)
	noErr(t, os.Remove(ident))
	if code, body := input(browser, same, view, "u"); code != 409 || !strings.Contains(body, "has not started") || held() {
		t.Errorf("input into a seat with no ident: %d %s, held %v", code, body, held())
	}
	noErr(t, os.WriteFile(ident, saved, 0o600))
	if got := r.host.typedInto(seat); got != before {
		t.Errorf("a refused input typed %q", got[len(before):])
	}

	// A dead pane refuses keys with the step that revives it; the stream says so too.
	release = park()
	if code, _ := input(browser, same, view, "v"); code != 204 {
		t.Fatalf("input before the pane died: %d", code)
	}
	noErr(t, r.host.Kill(pane.SeatAddr(seat), proc.Ident{}))
	testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool {
		id, _ := tk.SeatDir("soldier-1").ReadIdent()
		return proc.Running(id, proc.Probe) != proc.Alive
	}, "the seat's process to end")
	if code, body := input(browser, same, view, "v"); code != 409 || !strings.Contains(body, "not running") || !strings.Contains(body, "munsu restart "+seat) {
		t.Errorf("input into a dead pane: %d %s", code, body)
	}

	// A stopped task ends the stream; its record's journal gets the session's end.
	stop := url.Values{"uuid": {tk.UUID}}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks/term.t/stop", hx, stop}); res.StatusCode != 200 {
		t.Fatalf("stop: %d %s", res.StatusCode, body)
	}
	release()
	next(t, ch, "last", "not running")
	next(t, ch, "end", "stopped")
	cancel()
	sch, scancel := follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
	next(t, sch, "refused", "is stopped")
	scancel()
	rec, err := task.Stopped(e, "term.t")
	noErr(t, err)
	testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool {
		evs, err := rec.Dir().ReadEvents(0)
		noErr(t, err)
		var start, end taskdir.Event
		for _, ev := range evs {
			switch ev.Kind {
			case taskdir.EventTerminalTyping:
				start = ev
			case taskdir.EventTerminalTyped:
				end = ev
			}
		}
		return start.Seq > 0 && end.Seq > start.Seq && strings.Contains(end.Detail, "the task stopped") &&
			strings.Contains(end.Detail, "1 byte in 1 send") && (strings.Contains(end.Detail, "ended "+task.TypingLeft) || strings.Contains(end.Detail, "ended "+task.TypingIdle))
	}, "the stopped record to journal the last typing session's end")
	raw, err := os.ReadFile(rec.Dir().Events())
	noErr(t, err)
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "ended "+task.TypingLeft+": 1 byte in 1 send") {
		t.Errorf("the record's journal: %s", raw)
	}
	cancel()

	// A new run at the same seat address must never accept the old page or its queued keys.
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"term.t"}, "project": {"app"}, "brief": {"again"}, "layout": {"term"}}}); res.StatusCode != 201 {
		t.Fatalf("start again: %d %s", res.StatusCode, body)
	}
	newRun, err := task.Load(e, "term.t")
	noErr(t, err)
	before = r.host.typedInto(seat)
	if code, _ := input(browser, same, view, "queued"); code != 409 || r.host.typedInto(seat) != before {
		t.Fatalf("queued input from the old run: %d", code)
	}
	for _, tc := range []struct {
		uuid  string
		gen   int
		event string
	}{
		{tk.UUID, 1, "refused"},
		{"", 1, "refused"},
		{newRun.UUID, 0, "refused"},
		{newRun.UUID, 2, "refused"},
		{newRun.UUID, 1, "view"},
	} {
		rch, rcancel := follow(t, browser, r.srv, newRun.ID, "soldier-1", tc.uuid, tc.gen)
		next(t, rch, tc.event, "")
		rcancel()
	}
	ch, cancel = follow(t, browser, r.srv, newRun.ID, "soldier-1", newRun.UUID, 1)
	view = viewID(t, ch)
	lk, err := store.LockTasks(r.h, []string{newRun.ID})
	noErr(t, err)
	timer := time.AfterFunc(time.Second, lk.Unlock)
	start := time.Now()
	code, body := input(browser, same, view, "busy")
	if timer.Stop() {
		lk.Unlock()
	}
	t.Logf("input with flock held: %v", time.Since(start))
	if code != 409 || !strings.Contains(body, "nothing was typed") || held() {
		t.Errorf("busy: %d %s", code, body)
	}
	if code, body := input(browser, same, view, "k"); code != 204 || !held() {
		t.Fatalf("fresh input: %d %s", code, body)
	}
	// Restart while an input request holds the old view, just before Type. The session must
	// end and release its own hold, but its queued input must never reach the new process.
	e.Config, err = config.Load(r.h)
	noErr(t, err)
	e.Host = func(string) (pane.Host, error) { return r.host, nil }
	e.Environ = os.Environ()
	before = r.host.typedInto(seat)
	restartDone := make(chan error, 1)
	restart := func() { restartDone <- task.Restart(t.Context(), e, newRun.ID, "soldier-1", true, "", "") }
	r.beforeLoad.Store(&restart)
	code, body = input(browser, same, view, "late")
	noErr(t, <-restartDone)
	if code != 409 || r.host.typedInto(seat) != before {
		t.Errorf("stale generation: %d %s", code, body)
	}
	next(t, ch, "end", "restart")
	cancel()
	testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool {
		j := journal()
		return !held() && len(j) == 2 && j[1].Kind == taskdir.EventTerminalTyped
	}, "typing to end after restart")

	tm, err := task.OpenTerminal(e, seat)
	noErr(t, err)
	// With no stream polling for idle, remove each kind of hold mid-session. The next
	// key restores the workbench's own hold without opening a second session.
	for _, leadHold := range []bool{false, true} {
		if leadHold {
			noErr(t, task.Hold(e, seat, true))
		}
		n := len(journal())
		noErr(t, tm.Type(e, []byte("a")))
		if !held() || task.HeldByWorkbench(newRun.Dir(), "soldier-1") == leadHold {
			t.Fatalf("wrong initial hold, lead hold %v", leadHold)
		}
		noErr(t, task.Hold(e, seat, false))
		noErr(t, tm.Type(e, []byte("b")))
		before += "ab"
		if !task.HeldByWorkbench(newRun.Dir(), "soldier-1") || r.host.typedInto(seat) != before {
			t.Fatalf("input after hold --off, lead hold %v", leadHold)
		}
		ended, err := tm.EndIdle(e, 0)
		noErr(t, err)
		if !ended || held() || len(journal()) != n+2 {
			t.Fatalf("idle after hold --off, lead hold %v", leadHold)
		}
	}

	// Pause Restart while it owns the flock; Type cannot reach the pane during or after it.
	locked, resume := make(chan struct{}), make(chan struct{})
	re := e
	re.Host = func(string) (pane.Host, error) {
		select {
		case <-locked:
		default:
			close(locked)
			<-resume
		}
		return r.host, nil
	}
	go func() { restartDone <- task.Restart(t.Context(), re, newRun.ID, "soldier-1", true, "", "") }()
	select {
	case err := <-restartDone:
		t.Fatalf("restart did not reach the host: %v", err)
	case <-locked:
	}
	busy := tm.Type(e, []byte("during"))
	close(resume)
	noErr(t, <-restartDone)
	if err := tm.Type(e, []byte("after")); busy == nil || !errors.Is(err, task.ErrRestarted) || held() || r.host.typedInto(seat) != before {
		t.Fatalf("typing across restart: during %v, after %v, held %v", busy, err, held())
	}
}

// TestSeatTerminalViews: whichever view of a seat opened its terminal, and whichever views have
// left, any live view's stream ends an idle typing session, and ends it once: the hold comes off
// and one terminal.typed is journaled, though several streams poll the seat. A leave while
// config.yaml does not load still ends the session it typed in.
func TestSeatTerminalViews(t *testing.T) {
	const poll, idle = 20 * time.Millisecond, time.Second
	r := newRig(t, Config{TermPoll: poll, TermIdle: idle})
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, _ := do(t, browser, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"views.t"}, "project": {"app"}, "brief": {"b"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	base := "/tasks/views.t/seats/soldier-1/terminal"
	tk, err := task.Load(task.Env{Home: r.h, Sys: task.OS()}, "views.t")
	noErr(t, err)
	held := func() bool {
		_, err := os.Lstat(tk.SeatDir("soldier-1").Hold())
		return err == nil
	}
	ends := func() []string {
		evs, err := tk.Dir().ReadEvents(0)
		noErr(t, err)
		var out []string
		for _, ev := range evs {
			if ev.Kind == taskdir.EventTerminalTyped {
				out = append(out, ev.Detail)
			}
		}
		return out
	}
	post := func(route, view string) int {
		res, _ := do(t, browser, r.srv, call{"POST", base + "/" + route, same, url.Values{"view": {view}, "data": {"k"}}})
		return res.StatusCode
	}
	cfg, err := os.ReadFile(r.h.Config())
	noErr(t, err)

	// A view is its id and its stream; a page that goes posts leave and drops its stream.
	type page struct {
		id   string
		drop context.CancelFunc
	}
	typeIn := func(p page) {
		t.Helper()
		if code := post("input", p.id); code != 204 || !held() {
			t.Fatalf("input: %d, held %v", code, held())
		}
	}
	leave := func(p page) {
		t.Helper()
		if code := post("leave", p.id); code != 204 {
			t.Fatalf("leave: %d", code)
		}
		p.drop()
	}
	for _, c := range []struct {
		name  string
		views int
		end   string
		steps func(p []page)
	}{
		{"the first view leaves, then the second types", 2, task.TypingIdle, func(p []page) {
			leave(p[0])
			typeIn(p[1])
		}},
		{"the first view leaves while the second types", 2, task.TypingIdle, func(p []page) {
			typeIn(p[1])
			leave(p[0])
			if !held() {
				t.Error("a view that did not type ended the session as it left")
			}
		}},
		{"both views stream while the first types", 2, task.TypingIdle, func(p []page) { typeIn(p[0]) }},
		{"one view types", 1, task.TypingIdle, func(p []page) { typeIn(p[0]) }},
		{"the views of a seat share a read, however many they are", 8, task.TypingIdle, func(p []page) {
			// Held in a read, the seat is read by no other view.
			entered, resume := make(chan struct{}), make(chan struct{})
			gate := func() { close(entered); <-resume }
			r.host.beforeView.Store(&gate)
			<-entered
			before := r.host.views.Load()
			time.Sleep(5 * poll)
			during := r.host.views.Load() - before
			close(resume)
			time.Sleep(20 * poll)
			if n := r.host.views.Load() - before; during != 0 || n > 40 {
				t.Errorf("eight views read %d times during one read and %d in 20 ticks", during, n)
			}
			typeIn(p[0])
		}},
		{"a view leaves while config.yaml does not load", 2, task.TypingLeft, func(p []page) {
			typeIn(p[0])
			noErr(t, os.WriteFile(r.h.Config(), []byte("projects: [\n"), 0o600))
			defer func() { noErr(t, os.WriteFile(r.h.Config(), cfg, 0o600)) }()
			leave(p[0])
		}},
		{"one view leaves while another starts typing", 2, task.TypingIdle, func(p []page) {
			typeIn(p[0])
			// The input's config load follows its view's registration as a typer, so the first
			// view leaves at a known point: after the second typer registered, before it types.
			left := 0
			hook := func() { left = post("leave", p[0].id) }
			r.beforeLoad.Store(&hook)
			if code := post("input", p[1].id); code != 204 || left != 204 || !held() {
				t.Fatalf("input: %d, leave %d, held %v", code, left, held())
			}
			p[0].drop()
		}},
		{"a view that posted nothing does not keep the session of one that left", 2, task.TypingLeft, func(p []page) {
			typeIn(p[0])
			if res, _ := do(t, browser, r.srv, call{"POST", base + "/input", same, url.Values{"view": {p[1].id}, "data": {""}}}); res.StatusCode != 204 {
				t.Fatalf("empty input: %d", res.StatusCode)
			}
			leave(p[0])
		}},
		{"a view refused before it typed does not keep the session of one that left meanwhile", 2, task.TypingLeft, func(p []page) {
			typeIn(p[0])
			hook := func() {
				post("leave", p[0].id)
				noErr(t, os.WriteFile(r.h.Config(), []byte("projects: [\n"), 0o600))
			}
			r.beforeLoad.Store(&hook)
			code := post("input", p[1].id)
			noErr(t, os.WriteFile(r.h.Config(), cfg, 0o600))
			if code != 500 {
				t.Fatalf("input while config.yaml does not load: %d", code)
			}
			p[0].drop()
		}},
		{"a view that leaves with its input on the way types nothing, while another watches", 2, task.TypingIdle, func(p []page) {
			before, left := r.host.typedInto("views.t/soldier-1"), 0
			hook := func() { left = post("leave", p[0].id) }
			r.beforeLoad.Store(&hook)
			if code := post("input", p[0].id); code != 409 || left != 204 || held() || r.host.typedInto("views.t/soldier-1") != before {
				t.Fatalf("input that raced its view's leave: %d, leave %d, held %v", code, left, held())
			}
			p[0].drop()
			typeIn(p[1])
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := len(ends())
			var pages []page
			for range c.views {
				ch, cancel := follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
				p := page{viewID(t, ch), cancel}
				pages = append(pages, p)
				t.Cleanup(func() {
					post("leave", p.id)
					cancel()
				})
			}
			c.steps(pages)
			var got []string
			testwait.Until(t, 10*idle, poll, func() bool {
				got = ends()[before:]
				return len(got) > 0 && !held()
			}, "the session to end %s with the seat off hold; ends %q", c.end, &got)
			// The streams still open keep polling past the end; none ends the session again.
			time.Sleep(10 * poll)
			if got = ends()[before:]; len(got) != 1 || !strings.Contains(got[0], "ended "+c.end) || !strings.Contains(got[0], "hold taken off") {
				t.Errorf("terminal.typed %q, want one ending %s with the hold taken off", got, c.end)
			}
		})
	}
}

// TestSeatTerminalExited: a seat whose process ended shows its last screen, the one its kept
// pane holds or else the one munsu saved, says it is not running and takes no keys. A saved
// screen is read only as a file of the task dir and sent as text alone.
func TestSeatTerminalExited(t *testing.T) {
	r := newRig(t, Config{TermPoll: 10 * time.Millisecond})
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	do(t, browser, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}})
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"gone.t"}, "project": {"app"}, "brief": {"b"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	const seat = "gone.t/soldier-1"
	e := task.Env{Home: r.h, Sys: task.OS()}
	tk, err := task.Load(e, "gone.t")
	noErr(t, err)
	noErr(t, r.host.Kill(pane.SeatAddr(seat), proc.Ident{}))
	testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool {
		id, _ := tk.SeatDir("soldier-1").ReadIdent()
		return proc.Running(id, proc.Probe) != proc.Alive
	}, "the seat's process to end")
	file := tk.SeatDir("soldier-1").Screen()
	outside := filepath.Join(t.TempDir(), "outside")
	noErr(t, os.WriteFile(outside, []byte("not the seat's\n"), 0o600))
	for _, c := range []struct {
		name  string
		setup func()
		lines string
		// unread: the saved screen is there but cannot be read.
		unread bool
	}{
		{"the kept pane's screen", func() { r.host.show(seat, "\x1b[31mpanic\x1b[0m") }, `"lines":["\u001b[31mpanic\u001b[0m"]`, false},
		{"the saved screen, without its escapes", func() {
			r.host.show(seat)
			noErr(t, os.WriteFile(file, []byte("saved\x1b]0;title\x07\nlast line\n"), 0o600))
		}, `"lines":["saved","last line"]`, false},
		{"no saved screen", func() { noErr(t, os.Remove(file)) }, `"lines":[]`, false},
		{"a saved screen that links out of the task dir", func() { noErr(t, os.Symlink(outside, file)) }, `"lines":[]`, true},
	} {
		c.setup()
		ch, cancel := follow(t, browser, r.srv, tk.ID, "soldier-1", tk.UUID, 1)
		view := viewID(t, ch)
		if ev := next(t, ch, "last", "not running"); !strings.Contains(ev.data, c.lines) || !strings.Contains(ev.data, "munsu restart "+seat) {
			t.Errorf("%s: %s, want %s", c.name, ev.data, c.lines)
		} else if strings.Contains(ev.data, `"unread":true`) != c.unread || strings.Contains(ev.data, outside) || strings.Contains(ev.data, "screen.txt") {
			t.Errorf("%s: %s, want unread %v and no path", c.name, ev.data, c.unread)
		}
		// Several ticks read the same file; its failure is logged once, as the frame is sent.
		logged := strings.Count(r.logs.String(), "the saved screen")
		time.Sleep(20 * 10 * time.Millisecond)
		if more := strings.Count(r.logs.String(), "the saved screen") - logged; more != 0 {
			t.Errorf("%s: logged %d more times while the view stayed open", c.name, more)
		}
		res, body := do(t, browser, r.srv, call{"POST", "/tasks/gone.t/seats/soldier-1/terminal/input", same, url.Values{"view": {view}, "data": {"x"}}})
		if res.StatusCode != 409 || !strings.Contains(body, "not running") || r.host.typedInto(seat) != "" {
			t.Errorf("%s: input into an ended seat: %d %s", c.name, res.StatusCode, body)
		}
		cancel()
	}
}
