package task

import (
	"cmp"
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// humanHost is the fixture's host as the Human's tmux server too: its panes, the process in each
// one's foreground, and, for adopt, the processes alive by pid, of which deaf keeps one its
// pane's close hung up.
type humanHost struct {
	*fakeHost
	panes  []pane.Pane
	fg     map[pane.Addr]proc.Ident
	procs  map[int]proc.Ident
	deaf   bool
	closed []string
}

func (h *humanHost) Can() pane.Caps {
	c := h.fakeHost.Can()
	c.Panes = func() ([]pane.Pane, error) { return h.panes, nil }
	c.Foreground = func(a pane.Addr) (proc.Ident, error) {
		if id, ok := h.fg[a]; ok {
			return id, nil
		}
		return proc.Ident{}, pane.ErrGone
	}
	c.Close = h.close
	return c
}

// TestObserve: observe claims an agent pane of the Human's server for a live task, and every
// refusal has its nearest valid row. A claimed entry reads observed while its process holds the
// pane's foreground and gone once another does, and is never bound again; every seat command
// refuses it as munsu did not launch it; stop drops it with the task.
func TestObserve(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	claude := func(id string, pid int) pane.Pane {
		return pane.Pane{Addr: pane.ForeignAddr(id + ":/tmp/tmux-501/default"), ID: id, Where: "main:" + id[1:] + ".0", Cwd: "/src",
			Fg: proc.Ident{PID: pid, Start: at, Program: "claude --resume"}}
	}
	shell := claude("%4", 44)
	shell.Fg.Program = "vim /tmp/claude"
	seat, lead := claude("%5", 55), claude("%6", 66)
	seat.Seat, lead.Lead = true, pane.LeadAddr("%6:/tmp/tmux-501/default")
	setup := func(t *testing.T) (*fixture, *humanHost) {
		f := newFixture(t)
		f.mustStart("t1")
		// %3 runs a user adapter named as a seat is, soldier-1.
		odd := claude("%3", 33)
		odd.Fg.Program = "localagent"
		noErr(t, os.WriteFile(f.e.Home.Harnesses("soldier-1.yaml"), []byte("name: soldier-1\nversion_cmd: [echo, \"1.0\"]\ncommand: [localagent]\n"), 0o600))
		h := &humanHost{fakeHost: f.host, panes: []pane.Pane{claude("%1", 11), claude("%2", 22), odd, shell, seat, lead}, fg: map[pane.Addr]proc.Ident{}}
		for _, p := range h.panes {
			h.fg[p.Addr] = p.Fg
		}
		host := f.e.Host
		f.e.Host = func(name string) (pane.Host, error) {
			if name == pane.Tmux {
				return h, nil
			}
			return host(name)
		}
		return f, h
	}
	for _, tc := range []struct {
		name, id, pane, as, want string
	}{
		{"agent pane by id", "t1", "%1", "", ""},
		{"agent pane by session:window.pane, named", "t1", "main:1.0", "mine", ""},
		{"a shell", "t1", "%4", "", "no harness adapter"},
		{"a munsu seat", "t1", "%5", "", "munsu seat"},
		{"a munsu lead", "t1", "%6", "", "munsu lead"},
		{"no such pane", "t1", "%9", "", "no live pane"},
		{"unknown task", "t2", "%1", "", "t2"},
		{"bad name", "t1", "%1", "Bad-1", "not a valid name"},
		{"a seat's name", "t1", "%1", "lead", "not a valid name"},
		{"an adapter named as a seat, no --as", "t1", "%3", "", "no valid name…--as"},
		{"an adapter named as a seat, named", "t1", "%3", "mine", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, _ := setup(t)
			name, o, err := Observe(f.e, tc.id, tc.pane, tc.as)
			if tc.want != "" {
				want(t, err, tc.want)
				return
			}
			if err != nil || name != cmp.Or(tc.as, "claude") || o.Ident.PID != map[string]int{"%3": 33}[tc.pane]+map[bool]int{true: 11}[tc.pane != "%3"] {
				t.Fatalf("Observe = %q %+v, %v", name, o, err)
			}
		})
	}

	f, h := setup(t)
	noErr(t, func() error { _, _, err := Observe(f.e, "t1", "%1", ""); return err }())
	if _, _, err := Observe(f.e, "t1", "%1", "again"); err == nil || !strings.Contains(err.Error(), "observed already") {
		t.Fatalf("second claim of one pane = %v", err)
	}
	if n, _, err := Observe(f.e, "t1", "%2", ""); err != nil || n != "claude2" {
		t.Fatalf("second claude pane = %q, %v; want claude2", n, err)
	}
	f.e.Seat = "soldier-1"
	if _, _, err := Observe(f.e, "t1", "%2", "x"); err == nil {
		t.Fatal("a seat observed a pane")
	}
	f.e.Seat = ""
	tk, _ := Load(f.e, "t1")
	o, err := tk.Observed("claude")
	if st, serr := f.e.Watched(o); err != nil || st != ObsLive || serr != nil {
		t.Fatalf("observed entry reads %q, %v, %v", st, err, serr)
	}
	fs, _ := Discover(f.e)
	if len(fs) != 5 || fs[0].Owner != "t1/claude" || fs[3].Owner != "a munsu seat" {
		t.Fatalf("Discover = %+v", fs)
	}

	// Nothing that types, rings, restarts or closes reaches it.
	for name, err := range map[string]error{
		"send":    func() error { _, err := Send(f.e, "t1/claude", []byte("hi"), false, false); return err }(),
		"steer":   func() error { _, err := Send(f.e, "t1/claude", []byte("hi"), false, true); return err }(),
		"restart": Restart(context.Background(), f.e, "t1", "claude", false, "", ""),
		"hold":    Hold(f.e, "t1/claude", true),
		"stop":    func() error { _, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "claude"}); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "not a seat: munsu did not launch it") || !strings.Contains(err.Error(), "munsu attach t1/claude") {
			t.Errorf("%s on an observed entry = %v", name, err)
		}
	}
	if _, err := Send(f.e, "t1/soldier-1", []byte("hi"), true, false); err != nil {
		t.Fatalf("send to a seat beside it = %v", err)
	}

	// Another process in the pane, even with its pid, reads gone and is never bound again.
	h.fg[o.Pane] = proc.Ident{PID: 11, Start: at.Add(time.Second), Program: "claude"}
	if st, _ := f.e.Watched(o); st != ObsGone {
		t.Fatalf("pid reused: %q, want gone", st)
	}
	delete(h.fg, o.Pane)
	if st, _ := f.e.Watched(o); st != ObsGone {
		t.Fatalf("pane closed: %q, want gone", st)
	}
	// An entry that cannot be read fails Discover and Observe closed, never reads its pane unowned.
	noErr(t, os.WriteFile(tk.dir.ObservedYAML("bad"), []byte("pane: [\n"), 0o600))
	h.fg[o.Pane] = o.Ident
	if _, err := Discover(f.e); err == nil || !strings.Contains(err.Error(), "entry bad unreadable") || !strings.Contains(err.Error(), "t1") {
		t.Fatalf("Discover past a corrupt entry = %v", err)
	}
	if _, _, err := Observe(f.e, "t1", "%2", "x"); err == nil || !strings.Contains(err.Error(), "entry bad unreadable") {
		t.Fatalf("Observe past a corrupt entry = %v", err)
	}
	noErr(t, os.Remove(tk.dir.ObservedYAML("bad")))
	if fs, err := Discover(f.e); err != nil || len(fs) != 5 {
		t.Fatalf("Discover once it is removed = %d, %v", len(fs), err)
	}
	// A fifo a seat planted as an entry reads as unreadable, without a writer to unblock it.
	noErr(t, syscall.Mkfifo(tk.dir.ObservedYAML("fifo"), 0o600))
	if _, err := tk.Observed("fifo"); err == nil {
		t.Fatal("a fifo read as an observed entry")
	}
	noErr(t, os.Remove(tk.dir.ObservedYAML("fifo")))
	if err := Unobserve(f.e, "t1/nope"); err == nil {
		t.Fatal("dropped a missing entry")
	}
	noErr(t, Unobserve(f.e, "t1/claude"))
	if _, err := tk.Observed("claude"); err == nil {
		t.Fatal("dropped entry still reads")
	}

	if _, err := Stop(context.Background(), f.e, "t1", StopOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Observe(f.e, "t1", "%1", ""); err == nil || !strings.Contains(err.Error(), "is stopped") {
		t.Fatalf("observe on a stopped task = %v, want it stopped", err)
	}
	recs, _ := os.ReadDir(f.e.Home.Tasks(".done"))
	for _, r := range recs {
		if _, err := os.Lstat(taskdir.Dir(f.e.Home.Tasks(".done", r.Name())).Observed()); err == nil {
			t.Fatalf("stopped record %s keeps its observed panes", r.Name())
		}
	}
	if len(recs) == 0 {
		t.Fatal("no stopped record")
	}
}
