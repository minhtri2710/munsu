package web

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// Stop turn types the harness's interrupt key only into the live seat of the run, generation and
// turn the page showed, says stopped only when the session file records it, leaves no hold and
// journals both. Each refusal types nothing and has the valid stop beside it.
func TestComposerStop(t *testing.T) {
	r := newActionRig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	noErr(t, os.MkdirAll(filepath.Join(home, ".claude", "projects", "-x"), 0o700))
	adapter := func(more string) {
		t.Helper()
		noErr(t, os.WriteFile(r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [sh, -c, \"echo fake 1.2.3\"]\ncommand: [fakeagent]\nisolate:\n  argv: [--isolated]\nsession_new: [--session-id, \"{session}\"]\nsession_store: claude\n"+more), 0o600))
	}
	const key = "interrupt: \"\\e\"\n"
	adapter("")
	a, err := harness.Load("fake", r.h.Harnesses())
	noErr(t, err)
	v := &harness.Verified{}
	for _, p := range []string{"direct", "clone"} {
		noErr(t, v.Record(r.h, harness.VerifiedRow{Harness: "fake", Version: "1.2.3", Provider: p, Args: a.ArgsKey("", "", nil), Date: "2026-12-18"}))
	}
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, _ := do(t, browser, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"st.t"}, "project": {"app"}, "brief": {"b"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	tk, err := task.Load(task.Env{Home: r.h, Sys: task.OS()}, "st.t")
	noErr(t, err)
	seat, err := tk.SeatDir("soldier-1").Seat()
	noErr(t, err)
	const tag, base = "st.t/soldier-1", "/tasks/st.t/seats/soldier-1/"
	file := filepath.Join(home, ".claude", "projects", "-x", seat.Session+".jsonl")
	said := func(entries ...string) {
		t.Helper()
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		noErr(t, err)
		_, err = f.WriteString(strings.Join(entries, "\n") + "\n")
		noErr(t, errors.Join(err, f.Close()))
	}
	prompt := func(id, parent string) string {
		return `{"type":"user","uuid":"` + id + `","parentUuid":"` + parent + `","message":{"content":"go"}}`
	}
	said(prompt("u1", ""))

	stop := func(uuid string, gen int, turn string) (int, string) {
		t.Helper()
		body := `{"uuid":"` + uuid + `","gen":` + strconv.Itoa(gen) + `,"turn":"` + turn + `"}`
		req, err := http.NewRequest("POST", r.srv+base+"interrupt", strings.NewReader(body))
		noErr(t, err)
		req.Header.Set("Origin", r.srv)
		req.Header.Set("Content-Type", "application/json")
		res, err := browser.Do(req)
		noErr(t, err)
		defer res.Body.Close()
		var v map[string]any
		noErr(t, json.NewDecoder(res.Body).Decode(&v))
		out, err := json.Marshal(v)
		noErr(t, err)
		return res.StatusCode, string(out)
	}
	state := func() string {
		t.Helper()
		res, body := do(t, browser, r.srv, call{"GET", base + "composer?uuid=" + tk.UUID, nil, nil})
		if res.StatusCode != 200 {
			t.Fatalf("composer: %d %s", res.StatusCode, body)
		}
		return body
	}
	refused := func(why string, code int, body string) {
		t.Helper()
		if code != 409 || !strings.Contains(body, why) || r.host.typedInto(tag) != "" {
			t.Errorf("want a refusal %q: %d %s, typed %q", why, code, body, r.host.typedInto(tag))
		}
	}

	if got := state(); !strings.Contains(got, `"stop":{"ok":false,"why":"munsu cannot stop a turn of fake from here; press its own key in the terminal"}`) {
		t.Errorf("state with no key: %s", got)
	}
	code, body := stop(tk.UUID, seat.Gen, "u1")
	refused("cannot stop a turn of fake", code, body)
	adapter(key)
	if got := state(); !strings.Contains(got, `"stop":{"ok":true},"turn":{"id":"u1","state":"running"}`) {
		t.Errorf("state: %s", got)
	}
	code, body = stop("0000", seat.Gen, "u1")
	refused("stopped", code, body)
	code, body = stop(tk.UUID, seat.Gen+1, "u1")
	refused("restarted", code, body)
	code, body = stop(tk.UUID, seat.Gen, "u0")
	refused("not the one running", code, body)
	r.host.setUnknown(true)
	code, body = stop(tk.UUID, seat.Gen, "u1")
	refused("unknown", code, body)
	r.host.setUnknown(false)
	r.host.mu.Lock()
	r.host.noType = true
	r.host.mu.Unlock()
	code, body = stop(tk.UUID, seat.Gen, "u1")
	refused("cannot type", code, body)
	r.host.mu.Lock()
	r.host.noType = false
	r.host.mu.Unlock()

	// The hook reads busy and runs no hook on the interrupt.
	sd := tk.SeatDir("soldier-1")
	// hooked writes rw/busy as of age ago.
	aged := func(line string, age time.Duration) {
		t.Helper()
		at := time.Now().Add(-age)
		noErr(t, errors.Join(os.WriteFile(sd.Busy(), []byte(line), 0o600), os.Chtimes(sd.Busy(), at, at)))
	}
	hooked := func(line string) { t.Helper(); aged(line, time.Minute) }
	reads := func() string {
		t.Helper()
		b, err := sd.ReadBusy()
		noErr(t, err)
		return strings.TrimSpace(string(b))
	}
	busy := "gen=" + strconv.Itoa(seat.Gen) + " state=busy"
	hooked(busy + "\n")
	// Proven: the harness records the interrupt once the key arrives.
	done := make(chan struct{})
	go func() {
		defer close(done)
		testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { return r.host.typedInto(tag) != "" }, "the key")
		said(`{"type":"user","uuid":"i1","parentUuid":"u1","message":{"content":"[Request interrupted by user]"}}`)
	}()
	if code, body := stop(tk.UUID, seat.Gen, "u1"); code != 200 || !strings.Contains(body, `"stopped":true`) {
		t.Fatalf("stop: %d %s", code, body)
	}
	<-done
	if got := r.host.typedInto(tag); got != "\x1b" {
		t.Fatalf("typed %q", got)
	}
	if raw, _, err := sd.HookLine(); err != nil || strings.TrimSpace(string(raw)) != busy || reads() != strings.Replace(busy, "busy", "idle", 1) {
		t.Fatalf("after a proven stop: rw/busy %q %v, read %q", raw, err, reads())
	}
	// An ended turn takes no key; the next one, which records nothing, is sent and not proven.
	if code, body := stop(tk.UUID, seat.Gen, "u1"); code != 409 {
		t.Errorf("stop an interrupted turn: %d %s", code, body)
	}
	said(prompt("u2", "i1"))
	// The next turn's hook writes the same line again, and it reads busy.
	aged(busy+"\n", 0)
	if got := reads(); got != busy {
		t.Fatalf("a new turn reads %q", got)
	}
	if code, body := stop(tk.UUID, seat.Gen, "u2"); code != 200 || !strings.Contains(body, `"stopped":false`) || !strings.Contains(body, "does not show") {
		t.Fatalf("unproven stop: %d %s", code, body)
	}
	if got := r.host.typedInto(tag); got != "\x1b\x1b" {
		t.Fatalf("typed %q", got)
	}
	if got := reads(); got != busy {
		t.Errorf("an unproven stop left %q", got)
	}
	// The unproven turn still reads running, and takes no second key: not from this serve, nor
	// from another process over the same home.
	if code, body := stop(tk.UUID, seat.Gen, "u2"); code != 409 || !strings.Contains(body, "already sent") || !strings.Contains(body, "terminal") {
		t.Errorf("a second key into one turn: %d %s", code, body)
	}
	if got := state(); !strings.Contains(got, `"stop":{"ok":false,"why":"the interrupt key was already sent`) {
		t.Errorf("state after the key: %s", got)
	}
	fresh := task.Env{Home: r.h, Sys: task.OS(), Environ: os.Environ(), Host: func(string) (pane.Host, error) { return r.host, nil }}
	if _, err := task.Interrupt(context.Background(), fresh, "st.t", "soldier-1", tk.UUID, seat.Gen, "u2"); err == nil || !strings.Contains(err.Error(), "already sent") {
		t.Errorf("a second key after a restart of serve: %v", err)
	}
	if got := r.host.typedInto(tag); got != "\x1b\x1b" {
		t.Fatalf("a refused repeat typed %q", got)
	}
	// A line written just before the key is not marked, as the next write could share its time;
	// the page then says a queued message waits.
	said(prompt("u2b", "u2"))
	aged(busy+"\n", 0)
	go func() {
		testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { return r.host.typedInto(tag) == "\x1b\x1b\x1b" }, "the key")
		said(`{"type":"user","uuid":"i2b","parentUuid":"u2b","message":{"content":"[Request interrupted by user]"}}`)
	}()
	if code, body := stop(tk.UUID, seat.Gen, "u2b"); code != 200 || !strings.Contains(body, `"stopped":true`) {
		t.Fatalf("stop of a fresh line: %d %s", code, body)
	}
	if got := state(); reads() != busy || !strings.Contains(got, `"stale":true`) || !strings.Contains(got, "send it with Steer") {
		t.Errorf("after it: read %q, state %s", reads(), got)
	}
	aged(busy+"\n", time.Minute)
	// Two requests at once for the next turn send one key.
	said(prompt("u3", "i2b"))
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			_, err := task.Interrupt(context.Background(), fresh, "st.t", "soldier-1", tk.UUID, seat.Gen, "u3")
			if err != nil {
				codes <- 409
				return
			}
			codes <- 200
		}()
	}
	if a, b := <-codes, <-codes; a+b != 609 {
		t.Errorf("two requests at once: %d %d", a, b)
	}
	if got := r.host.typedInto(tag); got != "\x1b\x1b\x1b\x1b" {
		t.Fatalf("two requests at once typed %q", got)
	}
	if _, err := os.Lstat(tk.SeatDir("soldier-1").Hold()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a stop left a hold: %v", err)
	}
	evs, err := tk.Dir().ReadEvents(0)
	noErr(t, err)
	var journal []string
	for _, ev := range evs {
		if ev.Kind == taskdir.EventSeatInterrupted {
			journal = append(journal, ev.Detail)
		}
	}
	if len(journal) != 8 || !strings.Contains(journal[1], "shows the turn stopped") || !strings.Contains(journal[3], "did not show") {
		t.Errorf("journal: %q", journal)
	}

	// While serve waits for the proof the seat restarts, or another run takes the id: neither's
	// session proves the stop, and another run's journal gets no outcome.
	during := func(turn, parent string, change func()) int {
		t.Helper()
		said(prompt(turn, parent))
		before := r.host.typedInto(tag)
		changed := make(chan struct{})
		go func() {
			defer close(changed)
			testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { return r.host.typedInto(tag) != before }, "the key")
			// Under the flock, which the press holds through the key.
			lk, err := store.LockTasks(r.h, []string{"st.t"})
			if err != nil {
				t.Error(err)
				return
			}
			defer lk.Unlock()
			change()
			said(`{"type":"user","uuid":"i-` + turn + `","parentUuid":"` + turn + `","message":{"content":"[Request interrupted by user]"}}`)
		}()
		now, err := tk.SeatDir("soldier-1").Seat()
		noErr(t, err)
		hooked("gen=" + strconv.Itoa(now.Gen) + " state=busy\n")
		proven, err := task.Interrupt(context.Background(), fresh, "st.t", "soldier-1", tk.UUID, now.Gen, turn)
		noErr(t, err)
		<-changed
		if got := reads(); !strings.HasSuffix(got, "state=busy") {
			t.Errorf("turn %s: a stop of another run or generation left %q", turn, got)
		}
		if proven {
			t.Errorf("turn %s: a later run or generation proved the stop", turn)
		}
		evs, err := tk.Dir().ReadEvents(0)
		noErr(t, err)
		n := 0
		for _, ev := range evs {
			if ev.Turn == turn {
				n++
			}
		}
		return n
	}
	if n := during("u4", "u3", func() {
		s, err := tk.SeatDir("soldier-1").Seat()
		noErr(t, err)
		s.Gen++
		noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s))
	}); n != 2 {
		t.Errorf("after a restart the run has %d events of the turn, want the key and its outcome", n)
	}
	if n := during("u5", "i-u4", func() {
		b, err := os.ReadFile(tk.Dir().TaskYAML())
		noErr(t, err)
		noErr(t, store.WriteFile(tk.Dir().TaskYAML(), []byte(strings.Replace(string(b), tk.UUID, task.NewUUID(), 1)), 0o600))
	}); n != 1 {
		t.Errorf("another run under the id has %d events of the turn, want the key alone", n)
	}
}
