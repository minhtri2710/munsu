package task

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestPins: hold, release and restart act on the seat their pin names, and on a stale run or
// generation change nothing.
func TestPins(t *testing.T) {
	t.Parallel()
	const seat = "t1/soldier-1"
	for name, act := range map[string]func(e Env, p Pin) error{
		"hold":     func(e Env, p Pin) error { return HoldAt(e, seat, p, true) },
		"hold off": func(e Env, p Pin) error { return HoldAt(e, seat, p, false) },
		"release":  func(e Env, p Pin) error { _, err := ReleaseAt(e, seat, p); return err },
		"restart": func(e Env, p Pin) error {
			return RestartAt(context.Background(), e, "t1", "soldier-1", p, false, "", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			sd := tk.SeatDir("soldier-1")
			if name == "hold off" {
				noErr(t, Hold(f.e, seat, true))
			}
			noErr(t, os.MkdirAll(sd.Held(), 0o700))
			noErr(t, os.WriteFile(filepath.Join(sd.Held(), "m1"), taskdir.Message(seat, "t1/lead", false, []byte("hi\n")), 0o600))
			// now is the seat's generation, whether it is held, its held mail, and the panes ended and made.
			now := func() [5]int {
				s, err := tk.seat("soldier-1")
				noErr(t, err)
				st := sd.Read()
				return [5]int{s.Gen, map[bool]int{true: 1}[st.Hold], st.Held, len(f.host.killed), len(f.host.spawned)}
			}
			before := now()
			at := Pin{tk.UUID, before[0]}
			for _, stale := range []struct {
				pin Pin
				err string
			}{
				{Pin{"another-run", at.Gen}, "task t1 is run " + tk.UUID + " now, not run another-run; read the seat again"},
				{Pin{"another-run", 0}, "not run another-run"},
				{Pin{at.UUID, at.Gen + 1}, "seat t1/soldier-1 is at generation 1 now, not 2; read the seat again"},
			} {
				want(t, act(f.e, stale.pin), stale.err)
				if got := now(); got != before {
					t.Fatalf("refused %+v left %v, want %v", stale.pin, got, before)
				}
			}
			noErr(t, act(f.e, at))
			after := now()
			if after == before {
				t.Fatalf("the seat's own pin changed nothing: %v", after)
			}
			// The run alone pins every generation of it.
			noErr(t, act(f.e, Pin{UUID: at.UUID}))
			if name == "restart" {
				want(t, act(f.e, at), "is at generation 3 now, not 1")
			}
		})
	}
}

func TestInspect(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	const seat = "t1/soldier-1"
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
	sd := tk.SeatDir("soldier-1")
	put := func(change func(s *taskdir.Seat)) {
		t.Helper()
		s, err := tk.seat("soldier-1")
		noErr(t, err)
		change(s)
		noErr(t, store.WriteYAML(sd.SeatYAML(), s))
	}
	read := func(uuid string) Inspection {
		t.Helper()
		in, err := Inspect(f.e, seat, uuid)
		noErr(t, err)
		return in
	}
	in := read("")
	if in.UUID != tk.UUID || in.State != "live" || in.Mode != "pane" || in.Harness != "fake" || in.Gen != 2 || len(in.Sessions) != 2 || len(in.Capabilities) == 0 || in.CapabilitiesUnknown != "" {
		t.Fatalf("inspection %+v", in)
	}
	for i, w := range []struct {
		gen     int
		resumed bool
		out     SessionOutcome
	}{{2, true, SessionOpen}, {1, false, SessionReplaced}} {
		s := in.Sessions[i]
		if s.Gen != w.gen || s.LaunchUnknown || s.Launched.IsZero() || s.Policy == nil || *s.Policy != (taskdir.Policy{Mode: "pane", Access: "write", Isolated: true, Resumed: w.resumed}) ||
			s.Outcome != w.out || s.Usage != nil || s.Denied != nil {
			t.Errorf("session %+v, want %+v", s, w)
		}
	}

	// It holds no conversation id, argument or path.
	s, err := tk.seat("soldier-1")
	noErr(t, err)
	b, err := json.Marshal(in)
	noErr(t, err)
	for _, secret := range []string{s.Session, restartLine, "fakeagent", filepath.Dir(f.primary)} {
		if secret == "" || strings.Contains(string(b), secret) {
			t.Errorf("%q in %s", secret, b)
		}
	}

	// A crash after seat.yaml and before the event leaves a generation whose launch is unknown, shown
	// as that; a counted run ends its own generation alone.
	denied := 2
	_, err = tk.dir.AppendEvent(taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: "soldier-1", Gen: 2, Harness: "fake", Detail: "failed", Usage: &taskdir.Usage{InputTokens: 7, Runs: 1}, Denied: &denied})
	noErr(t, err)
	_, err = tk.dir.AppendEvent(taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: "reviewer-1.r1", Gen: 1, Harness: "fake"})
	noErr(t, err)
	put(func(s *taskdir.Seat) { s.Gen = 3 })
	ss := read("").Sessions
	if s := ss[0]; len(ss) != 3 || s.Gen != 3 || !s.LaunchUnknown || !s.Launched.IsZero() || s.Policy != nil || s.PolicyText() != "unknown" || s.Outcome != SessionOpen {
		t.Errorf("a generation with no launch event: %+v", ss)
	}
	if s := ss[1]; s.Outcome != SessionFailed || s.Usage == nil || s.Usage.InputTokens != 7 || s.Denied == nil || *s.Denied != 2 || s.LaunchUnknown {
		t.Errorf("a counted run: %+v", s)
	}
	if s := ss[2]; s.Outcome != SessionReplaced || s.Usage != nil {
		t.Errorf("another seat's run counted for this one: %+v", s)
	}

	for _, c := range []struct {
		out    SessionOutcome
		change func(s *taskdir.Seat)
	}{
		{SessionUncertain, func(s *taskdir.Seat) { s.Launch = &taskdir.Launch{Gen: 3, State: taskdir.LaunchUncertain} }},
		// An earlier generation's uncertain launch says nothing of this one.
		{SessionOpen, func(s *taskdir.Seat) { s.Launch.Gen = 2 }},
		{SessionRetired, func(s *taskdir.Seat) { s.Launch, s.Retired = nil, true }},
		{SessionExited, func(*taskdir.Seat) { noErr(t, os.WriteFile(sd.Exit(), []byte("3 "+taskdir.PaneGone+"\n"), 0o600)) }},
		{SessionOpen, func(s *taskdir.Seat) {
			s.Retired = false
			noErr(t, os.WriteFile(sd.Exit(), []byte("2 "+taskdir.PaneGone+"\n"), 0o600))
		}},
	} {
		put(c.change)
		if got := read("").Sessions[0].Outcome; got != c.out {
			t.Errorf("outcome %q, want %q", got, c.out)
		}
	}
	ident, err := os.ReadFile(sd.Ident())
	noErr(t, err)
	noErr(t, os.Remove(sd.Ident()))
	if got := read("").Sessions[0].Outcome; got != SessionWaiting {
		t.Errorf("outcome %q of a seat with no process yet", got)
	}
	noErr(t, os.WriteFile(sd.Ident(), ident, 0o600))

	put(func(s *taskdir.Seat) { s.Gen = sessionsMax + 3 })
	if in := read(""); len(in.Sessions) != sessionsMax || in.Omitted != 3 || in.Sessions[sessionsMax-1].Gen != 4 {
		t.Errorf("%d sessions, %d omitted", len(in.Sessions), in.Omitted)
	}
	put(func(s *taskdir.Seat) { s.Gen = 3 })

	// An adapter that no longer loads leaves the history readable and the capabilities unknown.
	fake, err := os.ReadFile(f.e.Home.Harnesses("fake.yaml"))
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte("name: fake\ncolour: red\n"), 0o600))
	if in := read(""); len(in.Sessions) != 3 || in.Capabilities != nil || in.CapabilitiesUnknown == "" {
		t.Errorf("with a broken adapter: %+v", in)
	}
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), fake, 0o600))

	for _, c := range []struct{ addr, uuid, err string }{
		{"t1/nobody", "", "task t1 has no seat nobody"},
		{"t1/lead", "", "task t1 has no seat lead"},
		{"t1/reviewer-1.r1", "", "seat t1/reviewer-1.r1 was never spawned"},
		{seat, "another-run", "task t1 has no run another-run"},
		{"t2/soldier-1", "", "no task t2"},
	} {
		_, err := Inspect(f.e, c.addr, c.uuid)
		want(t, err, c.err)
	}

	// Once the task stopped its record answers, and its uuid still does when the id is in use again.
	_, err = Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
	noErr(t, err)
	if in := read(""); in.State != "stopped" || in.UUID != tk.UUID || in.Sessions[0].Outcome != SessionStopped {
		t.Errorf("stopped: %+v", in)
	}
	again := f.mustStart("t1")
	if old, cur := read(tk.UUID), read(""); old.State != "stopped" || old.Gen != 3 || cur.State != "live" || cur.UUID != again.UUID || cur.Gen != 1 ||
		!slices.EqualFunc(cur.Sessions, []int{1}, func(s Session, g int) bool { return s.Gen == g }) {
		t.Errorf("old run %+v, new run %+v", old, cur)
	}
}
