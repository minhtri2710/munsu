package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type hubEvent struct {
	event string
	data  string
}

// window opens a workspace window's stream as c and gives its events, closed when it ends.
func window(t *testing.T, c *http.Client, base string, hdr map[string]string) (<-chan hubEvent, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/ui/events", nil)
	noErr(t, err)
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	noErr(t, err)
	if res.StatusCode != 200 {
		t.Fatalf("stream: %d", res.StatusCode)
	}
	out := make(chan hubEvent, 256)
	go func() {
		defer close(out)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(nil, 1<<20)
		var ev hubEvent
		for sc.Scan() {
			switch k, v, _ := strings.Cut(sc.Text(), ": "); k {
			case "event":
				ev.event = v
			case "data":
				ev.data = v
			case "":
				if ev.event != "" {
					out <- ev
				}
				ev = hubEvent{}
			}
		}
	}()
	return out, cancel
}

// nextEvent is the window's next event whose text holds every one of want, within 5 seconds.
func nextEvent(t *testing.T, in <-chan hubEvent, want ...string) hubEvent {
	t.Helper()
	after := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-in:
			if !ok {
				t.Fatalf("the stream ended before %q", want)
			}
			hit := true
			for _, w := range want {
				hit = hit && strings.Contains(ev.event+" "+ev.data, w)
			}
			if hit {
				return ev
			}
		case <-after:
			t.Fatalf("no event with %q", want)
		}
	}
}

func connOf(t *testing.T, ev hubEvent) string {
	t.Helper()
	var v struct{ Conn string }
	noErr(t, json.Unmarshal([]byte(ev.data), &v))
	return v.Conn
}

// TestHub: one stream carries a window's tree and channels. Only the principal that opened it
// sets its channels, a late list changes nothing, a kept channel stays open, a removed one has
// cleaned up before its seat opens again, a stuck one stalls no other, and a lost permission or
// sign-in ends what it covered.
func TestHub(t *testing.T) {
	home := store.Home{Root: t.TempDir()}
	devices := device.NewStore(home)
	s, h, err := newServer(Config{Home: home, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		LAN: &LAN{Devices: devices, Pairing: device.NewPairing(device.PairTTL), URL: lanURL}, Log: log.New(io.Discard, "", 0), TermPoll: 10 * time.Millisecond})
	noErr(t, err)
	var opened, open atomic.Int32
	var permitted atomic.Bool
	permitted.Store(true)
	s.channels["view"] = func(_ context.Context, _ who, c channel) (feed, *notice) {
		if c.Seat == "none" {
			return feed{}, &notice{Why: "no such seat", Step: "choose another"}
		}
		return feed{allowed: permitted.Load, lost: notice{Why: "not allowed now"}, run: func(ctx context.Context, send func(string, any) bool) {
			n := opened.Add(1)
			if now := open.Add(1); now > 1 && c.Seat == "one" {
				t.Errorf("%d views of one seat at once", now)
			}
			defer open.Add(-1)
			send("page", fmt.Sprintf("open-%d", n))
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
		}}, nil
	}
	s.channels["stuck"] = func(context.Context, who, channel) (feed, *notice) {
		return feed{run: func(ctx context.Context, _ func(string, any) bool) { <-ctx.Done() }}, nil
	}
	s.channels["panics"] = func(context.Context, who, channel) (feed, *notice) {
		return feed{run: func(context.Context, func(string, any) bool) { panic("boom") }}, nil
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	same := map[string]string{"Origin": srv.URL, "Sec-Fetch-Site": "same-origin"}
	browser, id := phone(t, srv.URL, devices)
	set := func(c *http.Client, conn string, hdr map[string]string, rev int, channels ...channel) int {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"rev": rev, "channels": channels})
		req, _ := http.NewRequest("POST", srv.URL+"/ui/events/"+conn, strings.NewReader(string(b)))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		noErr(t, err)
		res.Body.Close()
		return res.StatusCode
	}

	in, stop := window(t, browser, srv.URL, nil)
	defer stop()
	conn := connOf(t, nextEvent(t, in, "conn"))
	nextEvent(t, in, "tree", `"runs"`)
	one := channel{Key: "1", Kind: "view", Task: "t", Seat: "one"}
	for _, c := range []struct {
		name string
		c    *http.Client
		conn string
		hdr  map[string]string
		code int
	}{
		{"another principal", client(t), conn, same, 404},
		{"another origin", browser, conn, map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, 403},
		{"no such stream", browser, "guess", same, 404},
		{"its own window", browser, conn, same, 204},
	} {
		if got := set(c.c, c.conn, c.hdr, 2, one); got != c.code {
			t.Errorf("%s: %d, want %d", c.name, got, c.code)
		}
	}
	nextEvent(t, in, `"key":"1"`, "open-1")
	if got := set(browser, conn, same, 2); got != 409 {
		t.Errorf("a late list: %d, want 409", got)
	}
	if got := set(browser, conn, same, 3, one, channel{Key: "2", Kind: "stuck"}, channel{Key: "3", Kind: "panics"}, channel{Key: "4", Kind: "view", Seat: "none"}, channel{Key: "5", Kind: "nothing"}); got != 204 {
		t.Fatalf("add channels: %d", got)
	}
	// Channels run at once, so their events come in any order.
	refused := map[string]string{"3": "hit an error", "4": "no such seat", "5": "no live view"}
	for len(refused) > 0 {
		ev := nextEvent(t, in, "ch", `"event":"refused"`)
		var v struct {
			Key  string
			Data notice
		}
		noErr(t, json.Unmarshal([]byte(ev.data), &v))
		if want, ok := refused[v.Key]; !ok || !strings.Contains(v.Data.Why, want) {
			t.Errorf("channel %s refused with %q, want %q", v.Key, v.Data.Why, want)
		}
		delete(refused, v.Key)
	}
	if n := opened.Load(); n != 1 {
		t.Errorf("a kept channel opened %d times", n)
	}
	// The same seat under a new key opens only after the old view is gone, which run checks.
	set(browser, conn, same, 4, channel{Key: "6", Kind: "view", Task: "t", Seat: "one"})
	nextEvent(t, in, `"key":"6"`, "open-2")
	permitted.Store(false)
	nextEvent(t, in, `"key":"6"`, "refused", "not allowed now")

	// A view that never closes holds its own seat, not another's.
	permitted.Store(true)
	hold := make(chan struct{})
	s.channels["deaf"] = func(context.Context, who, channel) (feed, *notice) {
		return feed{run: func(_ context.Context, send func(string, any) bool) { send("page", "deaf"); <-hold }}, nil
	}
	w2, end2 := window(t, browser, srv.URL, nil)
	defer end2()
	conn2 := connOf(t, nextEvent(t, w2, "conn"))
	s.hub.of(conn2, who{device: id}).wait = 50 * time.Millisecond
	set(browser, conn2, same, 1, channel{Key: "a", Kind: "deaf", Task: "d", Seat: "x"})
	nextEvent(t, w2, `"key":"a"`, "deaf")
	set(browser, conn2, same, 2, channel{Key: "b", Kind: "view", Task: "d", Seat: "x"}, channel{Key: "c", Kind: "view", Task: "d", Seat: "y"})
	nextEvent(t, w2, `"key":"c"`, "open-")
	nextEvent(t, w2, `"key":"b"`, "refused", "not closed yet")
	close(hold)
	end2()
	for range w2 {
	}

	// One channel past the cap is refused, the last within it is not.
	var many []channel
	for i := range hubChannels + 1 {
		many = append(many, channel{Key: fmt.Sprint("m", i), Kind: "view", Task: "t", Seat: fmt.Sprint("s", i)})
	}
	set(browser, conn, same, 5, many...)
	nextEvent(t, in, fmt.Sprintf(`"key":"m%d"`, hubChannels), "refused", "live views")

	// The cap counts what runs, not a channel's place in the list: a new one ahead of twelve that
	// are kept is refused, and one in the place of a dropped one opens.
	set(browser, conn, same, 6, append([]channel{{Key: "extra", Kind: "view", Task: "t", Seat: "extra"}}, many[:hubChannels]...)...)
	nextEvent(t, in, `"key":"extra"`, "refused", "live views")
	set(browser, conn, same, 7, append([]channel{{Key: "swap", Kind: "view", Task: "t", Seat: "swap"}}, many[1:hubChannels]...)...)
	nextEvent(t, in, `"key":"swap"`, "open-")

	// A HEAD answers at once, and a window over the cap is told so.
	if res, _ := do(t, browser, srv.URL, call{"HEAD", "/ui/events", nil, nil}); res.StatusCode != 200 {
		t.Errorf("HEAD: %d", res.StatusCode)
	}
	for i := range hubWindows + 1 {
		w, end := window(t, client(t), srv.URL, nil)
		defer end()
		if i < hubWindows {
			nextEvent(t, w, "conn")
		} else {
			nextEvent(t, w, "end", "already live")
		}
	}

	if res, _ := do(t, browser, srv.URL, call{"POST", "/logout", same, nil}); res.StatusCode != 303 {
		t.Fatalf("sign-out: %d", res.StatusCode)
	}
	nextEvent(t, in, "end", "signedOut")
	for range in {
	}
	// The first window's views closed before its stream did; the second's end by themselves.
	for end := time.Now().Add(5 * time.Second); open.Load() != 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Errorf("%d views left open after the stream ended", n)
	}
	if s.hub.of(conn, who{}) != nil {
		t.Error("the ended stream is still registered")
	}
}

// TestTurnState: a seat shows only what its records prove, and unknown otherwise.
func TestTurnState(t *testing.T) {
	alive := func(turn string) snapshot.Seat {
		return snapshot.Seat{State: snapshot.SeatAlive, Harness: "claude", Turn: turn}
	}
	codex := alive(snapshot.TurnDone)
	codex.Harness = "codex"
	flagged := alive(snapshot.TurnBusy)
	flagged.Attention = "needs_input"
	for _, c := range []struct {
		name     string
		seat     snapshot.Seat
		headless bool
		want     string
	}{
		{"a turn began", alive(snapshot.TurnBusy), false, seatRunning},
		{"a turn ended", alive(snapshot.TurnDone), false, seatIdle},
		{"a turn ended, of a harness that reports no start", codex, false, seatUnknown},
		{"no turn yet", alive(snapshot.TurnIdle), false, seatIdle},
		{"nothing reported", alive(""), false, seatUnknown},
		{"its turn failed", alive(snapshot.TurnFailed), false, seatUnknown},
		{"a dialog", alive(snapshot.TurnInput), false, seatWaiting},
		{"flagged", flagged, false, seatWaiting},
		{"a headless run", alive(""), true, seatRunning},
		{"its host cannot be read", snapshot.Seat{State: snapshot.SeatUnknown, Turn: snapshot.TurnBusy}, false, seatUnknown},
		{"its process is gone", snapshot.Seat{State: snapshot.SeatDead, Turn: snapshot.TurnBusy}, false, seatExited},
	} {
		if got, _ := turnState(c.seat, c.headless, func(h string) bool { return task.ReportsTurns(task.Env{Home: store.Home{Root: t.TempDir()}}, h) }); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	reader := snapshot.Task{Rounds: []snapshot.Round{{N: 1, Reasons: []snapshot.Reason{{Seat: "r", Verdict: taskdir.VerdictFail}, {Seat: "gone", Verdict: taskdir.VerdictAbsent}}}}}
	if v, _ := verdictOf(reader, "r"); v != "FAIL" {
		t.Errorf("a seat's verdict: %q", v)
	}
	gone, _ := verdictOf(reader, "gone")
	if none, _ := verdictOf(reader, "w"); gone != "" || none != "" {
		t.Error("a seat's verdict is its own, and an absent reader gave none")
	}
	// Only a PASS reads as done: any other verdict is shown as bad, under the same label, but a
	// dismissed FAIL leaves the seat's own state.
	for _, c := range []struct {
		verdict         taskdir.Verdict
		dismissed, want string
		label           string
	}{
		{taskdir.VerdictPass, "", seatDone, "verdict: PASS"},
		{taskdir.VerdictFail, "", seatBad, "verdict: FAIL"},
		{taskdir.VerdictFail, "the router strips it", seatIdle, "verdict: FAIL, dismissed"},
		{taskdir.VerdictBlocked, "", seatBad, "verdict: BLOCKED"},
	} {
		reader.Rounds[0].Reasons[0].Verdict, reader.Rounds[0].Reasons[0].Dismissed = c.verdict, c.dismissed
		sv := alive(snapshot.TurnDone)
		sv.Name = "r"
		if got := treeSeatOf(reader, sv, func(string) bool { return true }); got.State != c.want || got.Label != c.label {
			t.Errorf("%s: %s %q", c.verdict, got.State, got.Label)
		}
	}
}

// TestUndone: a seat that exited waits on the lead unless its work is in.
func TestUndone(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	d := taskdir.Dir(h.Tasks("t"))
	noErr(t, os.MkdirAll(d.Seat("auto-1").AnsweredHandin(), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "t", UUID: "u"}))
	noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: l\nroles:\n  soldier: {count: 1, access: write, hand_in: true}\n  auto: {count: 1, access: write, headless: true}\n  reviewer: {count: 1, access: read}\n"), 0o600))
	noErr(t, store.WriteYAML(filepath.Join(d.Seat("auto-1").AnsweredHandin(), "a"), taskdir.Answer{Gen: 2, Result: "ok"}))
	tk, err := task.Load(task.Env{Home: h}, "t")
	noErr(t, err)
	run := snapshot.Task{Run: tk, Rounds: []snapshot.Round{{N: 1, Reasons: []snapshot.Reason{{Seat: "reviewer-1.r1", Verdict: taskdir.VerdictPass}}}}}
	for _, c := range []struct {
		name string
		seat snapshot.Seat
		want bool
	}{
		{"a pane seat", snapshot.Seat{Name: "soldier-1", State: snapshot.SeatDead, Attention: "trust_gate"}, true},
		{"one that lives", snapshot.Seat{Name: "soldier-1", State: snapshot.SeatAlive}, false},
		{"one retired", snapshot.Seat{Name: "soldier-1", State: snapshot.SeatRetired}, false},
		{"a reader that did not vote", snapshot.Seat{Name: "reviewer-2.r1", State: snapshot.SeatDead}, true},
		{"one that voted", snapshot.Seat{Name: "reviewer-1.r1", State: snapshot.SeatDead}, false},
		{"one of an ended round", snapshot.Seat{Name: "reviewer-2.r1", State: snapshot.SeatEnded}, false},
		{"a headless run with no hand-in", snapshot.Seat{Name: "auto-1", State: snapshot.SeatDead, Gen: 3, Exit: taskdir.ExitedOwn}, true},
		{"one that handed in", snapshot.Seat{Name: "auto-1", State: snapshot.SeatDead, Gen: 2, Exit: taskdir.ExitedOwn}, false},
		{"one whose end is not recorded yet", snapshot.Seat{Name: "auto-1", State: snapshot.SeatDead, Gen: 3}, false},
	} {
		run.Seats = []snapshot.Seat{c.seat}
		got := (&server{}).treeRunOf(card{run: &run}, func(string) bool { return true })
		if want := (map[bool]string{true: c.seat.Name + " exited"})[c.want]; strings.Join(got.Needs, "|") != want || (got.Lead == c.seat.Name) != c.want {
			t.Errorf("%s: needs %q, lead %q, want exited %v", c.name, got.Needs, got.Lead, c.want)
		}
		for _, seat := range got.Seats {
			if seat.Undone != c.want || seat.Attention != "" {
				t.Errorf("%s: %+v", c.name, seat)
			}
		}
	}
	// A seat whose work passed left none, until something of that work waits, which leads.
	run.Seats = []snapshot.Seat{{Name: "soldier-1", State: snapshot.SeatDead}}
	for _, c := range []struct {
		card        card
		needs, lead string
	}{
		{card{Lane: laneReady}, "", ""},
		{card{Lane: laneReady, Decide: "a decision"}, "a decision|soldier-1 exited", ""},
		{card{Lane: laneReady, Blocked: "blocked"}, "blocked|soldier-1 exited", ""},
		{card{Lane: laneChanges, State: "failed"}, "failed|soldier-1 exited", ""},
		{card{Lane: laneReview}, "soldier-1 exited", "soldier-1"},
	} {
		c.card.run = &run
		if got := (&server{}).treeRunOf(c.card, func(string) bool { return true }); strings.Join(got.Needs, "|") != c.needs || got.Lead != c.lead || got.Seats[0].Undone != (c.needs != "") {
			t.Errorf("%s: %+v", c.needs, got)
		}
	}
	// The send form starts with the one writer, and with no one when there are two, or may be: a seat
	// with no role here is one whose record does not read.
	for _, c := range []struct{ seat, role, want string }{{"reviewer-1.r1", "reviewer", ""}, {"soldier-1", "soldier", "t/soldier-1"}, {"auto-1", "", ""}, {"auto-1", "auto", ""}} {
		noErr(t, os.MkdirAll(string(d.Seat(c.seat)), 0o700))
		noErr(t, store.WriteYAML(d.Seat(c.seat).SeatYAML(), taskdir.Seat{Role: c.role, Gen: 1}))
		if c.role == "" {
			noErr(t, os.WriteFile(d.Seat(c.seat).SeatYAML(), []byte("role: ["), 0o600))
		}
		if got := soleWriter(tk); got != c.want {
			t.Errorf("with %s: %q, want %q", c.seat, got, c.want)
		}
	}
	const exited = "soldier-1 exited: restart it under Inspect, below."
	for _, c := range []struct {
		v          detailView
		start, end string
	}{
		{detailView{}, exited, exited},
		{detailView{Unreviewed: "abcdef0123"}, exited, "open a review round."},
		{detailView{Unreviewed: "abcdef0123", Decide: "go"}, "Step go of a workflow", exited},
		{detailView{Unreviewed: "abcdef0123", Decide: "go", Asked: true}, exited, exited},
		{detailView{Rounds: []roundRow{{N: 1, Outcome: string(taskdir.RoundFail)}}, Failed: true}, "Round 1 failed", exited},
		{detailView{Rounds: []roundRow{{N: 1, Outcome: string(taskdir.RoundFail)}}, Failed: true, Repair: "0 of 2 used, due"}, exited, "munsu repairs it, 0 of 2 used, due."},
	} {
		c.v.Live, c.v.Undone = true, []string{"soldier-1"}
		if got := c.v.Next(); !strings.HasPrefix(got, c.start) || !strings.HasSuffix(got, c.end) {
			t.Errorf("next: %q", got)
		}
	}
}

// TestRelay: a followed journal says it is open before its first event, passes each event on whole
// however it was written, and ends; one its handler refuses says so and passes nothing on.
func TestRelay(t *testing.T) {
	for _, c := range []struct {
		name  string
		serve http.HandlerFunc
		want  string
	}{
		{"a quiet journal", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }, "open end"},
		{"events, one in two writes", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			for _, p := range []string{"id: 1\nevent: a\nda", "ta: {\"seq\":1}\n\n: keep-alive\n\n", "event: b\ndata: {\"seq\":2}\n\n"} {
				_, _ = io.WriteString(w, p)
			}
		}, `open event{"event":"a","data":{"seq":1}} event{"event":"b","data":{"seq":2}} end`},
		{"a refusal", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "event: a\ndata: {}\n\n", http.StatusNotFound)
		}, "refused"},
	} {
		f, no := relay(c.serve, activityPath)(t.Context(), who{}, channel{})
		if no != nil {
			t.Fatalf("%s: %v", c.name, no)
		}
		var got []string
		f.run(t.Context(), func(event string, data any) bool {
			if event == "event" {
				b, _ := json.Marshal(data)
				event += string(b)
			}
			got = append(got, event)
			return true
		})
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: %s, want %s", c.name, s, c.want)
		}
	}
	if _, no := relay(nil, journalPath)(t.Context(), who{}, channel{Task: "../x", UUID: "u"}); no == nil {
		t.Error("a journal of no valid task was opened")
	}
}

// TestEmptyTree: a home with no project and one whose tasks cannot be read both give every list of
// the tree, so the browser never meets null.
func TestEmptyTree(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	handler, err := New(Config{Home: h, Load: func() (task.Env, error) { return task.Env{Home: h, Sys: task.OS(), Config: &config.Config{}}, nil },
		Log: log.New(io.Discard, "", 0)})
	noErr(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	for _, c := range []struct {
		name   string
		before func()
		failed bool
	}{
		{"no project", func() {}, false},
		{"tasks that cannot be read", func() { noErr(t, os.WriteFile(h.Tasks(), nil, 0o600)) }, true},
	} {
		c.before()
		res, body := do(t, client(t), srv.URL, call{"GET", "/ui/tree", nil, nil})
		var v map[string]any
		noErr(t, json.Unmarshal([]byte(body), &v))
		for _, k := range []string{"notes", "projects", "runs", "stopped"} {
			if _, ok := v[k].([]any); !ok {
				t.Errorf("%s: %s is %v, want a list", c.name, k, v[k])
			}
		}
		if _, failed := v["error"]; res.StatusCode != 200 || failed != c.failed {
			t.Errorf("%s: %d %s", c.name, res.StatusCode, body)
		}
	}
}

// TestWorkspacePage: the page loads every module from one build under the page policy, the tree
// reads while config.yaml does not load, and an action answers a component in JSON.
func TestWorkspacePage(t *testing.T) {
	srv, _ := workbench(t)
	res, body := do(t, client(t), srv.URL, call{"GET", "/tasks/fix.login", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil})
	if res.StatusCode != 200 || res.Header.Get("Content-Security-Policy") != csp || strings.Contains(body, "style=") {
		t.Fatalf("workspace: %d %v", res.StatusCode, res.Header)
	}
	mark := res.Header.Get(principalHeader)
	if mark == "" || !strings.Contains(body, `content="`+mark+`"`) {
		t.Errorf("the page does not carry its principal's marker %q", mark)
	}
	for _, a := range append(uiAssets(".js"), uiAssets(".css")...) {
		if !strings.Contains(body, `href="`+assetURL(a)+`"`) {
			t.Errorf("the page does not name %s", a)
		}
	}
	_, body = do(t, client(t), srv.URL, call{"GET", "/ui/tree", nil, nil})
	// The marker stays the same for every browser of this machine; TestAdmission has a device's.
	if again, _ := do(t, client(t), srv.URL, call{"GET", "/ui/tree", nil, nil}); again.Header.Get(principalHeader) != mark {
		t.Errorf("marker of another browser: %q, want %q", again.Header.Get(principalHeader), mark)
	}
	var v treeView
	noErr(t, json.Unmarshal([]byte(body), &v))
	if len(v.Runs) != 1 || v.Runs[0].ID != "fix.login" || v.Runs[0].UUID != "u-1" || !v.Runs[0].Live || len(v.Runs[0].Observed) != 1 || len(v.Notes) == 0 {
		t.Errorf("tree: %s", body)
	}
	res, body = do(t, client(t), srv.URL, call{"POST", "/tasks/fix.login/review", map[string]string{"Accept": "application/json"}, url.Values{"uuid": {"u-1"}}})
	var o outcome
	noErr(t, json.Unmarshal([]byte(body), &o))
	if res.StatusCode != 500 || o.Kind != kindError || o.Step == "" {
		t.Errorf("an action in JSON: %d %s", res.StatusCode, body)
	}
}
