package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type attachHost struct {
	fakeHost
	got *string
}

func (h attachHost) Attach(a pane.Addr, _ proc.Ident) error { *h.got = a.String(); return nil }

// goneHost attaches only to the tags in live; any other tag has no pane.
type goneHost struct {
	fakeHost
	live map[string]bool
	got  *string
}

func (h goneHost) Attach(a pane.Addr, _ proc.Ident) error {
	if !h.live[a.String()] {
		return pane.ErrGone
	}
	*h.got = a.String()
	return nil
}

// herdrHost acts by ident as herdr does, so a seat with no ident has no pane to attach, and
// lists each live pane under a tag its ident does not prove.
type herdrHost struct{ goneHost }

func (h herdrHost) Attach(a pane.Addr, id proc.Ident) error {
	if id.PID == 0 {
		return pane.ErrGone
	}
	return h.goneHost.Attach(a, id)
}

func (h herdrHost) Can() pane.Caps {
	return pane.Caps{Husks: func(a pane.Addr, id proc.Ident) ([]string, error) {
		if !h.live[a.String()] || id.PID != 0 {
			return nil, nil
		}
		return []string{"herdr tab focus w1:t2"}, nil
	}}
}

// TestAttach: attach takes the lead by the tag the task recorded; a seat or lead with no pane
// gets what it is and the next command, the one Restart's own rules allow, and ls only for a
// seat that saved a screen. fix.login has
// soldier-1, soldier-2 and the reviewer-1.r1 of its ended round 1; live names the tags with a pane.
func TestAttach(t *testing.T) {
	const dead = " is dead: its process exited or its pane was closed; "
	for _, c := range []struct {
		name, target string
		// herdr acts by ident, as herdr does.
		herdr bool
		live  []string
		setup func(t *testing.T, dir string)
		want  string
	}{
		{"the lead by its recorded tag", "fix.login/lead", false, []string{"lead:%1"}, nil, "attached lead:%1"},
		{"a seat with a pane", "fix.login/soldier-1", false, []string{"fix.login/soldier-1"}, nil, "attached fix.login/soldier-1"},
		{"a lead with no pane", "fix.login/lead", false, nil, nil, "the lead pane of task fix.login is gone: its process exited or its pane was closed; see the task with munsu ls fix.login"},
		{"a task with no lead recorded", "fix.login/lead", false, nil, func(t *testing.T, dir string) {
			p := filepath.Join(dir, "task.yaml")
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			write(t, p, []byte(strings.Replace(string(b), "lead: lead:%1\n", "", 1)))
		}, "task fix.login has no lead pane recorded; see the task with munsu ls fix.login"},
		{"a dead seat that saved no screen", "fix.login/soldier-2", false, nil, nil, "seat fix.login/soldier-2" + dead + "revive it with munsu restart fix.login/soldier-2\""},
		{"a dead seat whose process runs another program", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			keepExit(t, dir, "soldier-2", taskdir.RunsOther)
		}, "dead: " + taskdir.RunsOther},
		{"a dead seat whose pid runs another program, no reason kept", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			id, err := proc.Probe(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			id.Program = "claude"
			write(t, filepath.Join(dir, "seats", "soldier-2", "ident"), id)
		}, "dead: " + taskdir.RunsOther},
		{"a dead seat with a saved screen", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "seats", "soldier-2", "last.txt"), []byte("cannot run ghostbin\n"))
		}, "seat fix.login/soldier-2" + dead + "revive it with munsu restart fix.login/soldier-2; or read its last screen with munsu ls fix.login/soldier-2"},
		{"a seat a start is still spawning", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			holdStart(t, store.Home{Root: filepath.Dir(filepath.Dir(dir))}, "fix.login")
		}, "seat fix.login/soldier-2 is starting: munsu start has not spawned it yet; attach once munsu ls fix.login/soldier-2 reads it alive"},
		{"a dead seat while another command holds the task's flock", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			lk, err := store.LockTasks(store.Home{Root: filepath.Dir(filepath.Dir(dir))}, []string{"fix.login"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lk.Unlock)
		}, "seat fix.login/soldier-2" + dead + "revive it with munsu restart fix.login/soldier-2\""},
		{"a dead seat whose state cannot be read", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "seats", "soldier-2", "seat.yaml"), []byte("{"))
		}, "); check it with munsu ls fix.login/soldier-2"},
		{"a dead reader of an ended round", "fix.login/reviewer-1.r1", false, nil, nil, "seat fix.login/reviewer-1.r1" + dead + "open a new round with munsu review fix.login\""},
		{"a herdr seat with no ident whose label holds a pane", "fix.login/soldier-2", true, []string{"fix.login/soldier-2"}, nil, "seat fix.login/soldier-2" + dead},
		{"a seat the task does not have", "fix.login/bogus", false, nil, nil, "fix.login/bogus is not a spawned seat; list the seats with munsu ls fix.login"},
		{"a dynamic seat that never finished spawning", "fix.login/soldier-2", false, nil, func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "seats", "soldier-2", "seat.yaml")); err != nil {
				t.Fatal(err)
			}
		}, "fix.login/soldier-2 never finished spawning; resume it with munsu start fix.login"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if c.setup != nil {
				c.setup(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login"))
			}
			var attached string
			live := map[string]bool{}
			for _, tag := range c.live {
				live[tag] = true
			}
			var h pane.Host = goneHost{fakeHost{}, live, &attached}
			if c.herdr {
				h = herdrHost{goneHost{fakeHost{}, live, &attached}}
			}
			r.a.host = func(string, store.Home) (pane.Host, error) { return h, nil }
			r.run("attach", c.target)
			got := r.out.String() + r.err.String()
			if attached != "" {
				got += "attached " + attached
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("want %q in:\n%s", c.want, got)
			}
			// Each pane under the label of a seat with no ident is named beside its dead error, never attached.
			if c.herdr && (attached != "" || !strings.Contains(got, c.target+" is left open") || !strings.Contains(got, "herdr tab focus w1:t2")) {
				t.Errorf("attached %q; want the labelled pane named in:\n%s", attached, got)
			}
			if ref := "munsu ls " + c.target; strings.Count(got, ref) > 1 {
				t.Errorf("%q named more than once in:\n%s", ref, got)
			}
		})
	}
}

// lookupHost is goneHost with a pane lookup; tmuxHost also hands the terminal over, as tmux does.
type lookupHost struct{ goneHost }

func (h lookupHost) AttachCmd(a pane.Addr, _ proc.Ident) (string, error) {
	if !h.live[a.String()] {
		return "", pane.ErrGone
	}
	return "attach " + a.String(), nil
}

type tmuxHost struct{ lookupHost }

func (tmuxHost) Can() pane.Caps { return pane.Caps{Terminal: true} }

// attachHosts builds the host of an attach test: soldier-1 has a pane whose seat reads as state,
// Dead for a seat that died with its pane kept as tmux does with remain-on-exit, and the lead's
// pane exists only when leadLive.
func attachHosts(attached *string, tmux bool, state proc.State, leadLive bool) func(string, store.Home) (pane.Host, error) {
	return func(string, store.Home) (pane.Host, error) {
		live := map[string]bool{"fix.login/soldier-1": true, "lead:%1": leadLive}
		h := lookupHost{goneHost{fakeHost{alive: map[string]proc.State{"fix.login/soldier-1": state}}, live, attached}}
		if tmux {
			return tmuxHost{h}, nil
		}
		return h, nil
	}
}

// TestAttachTerminal: a host whose attach hands the terminal over refuses an alive or unreadable
// seat, and a live lead pane, when stdin is no terminal, naming ls, send and an attach from a
// terminal; a host whose attach does not still attaches, a dead seat, with its pane kept or gone,
// keeps its own step, and a gone lead pane says so.
func TestAttachTerminal(t *testing.T) {
	const revive = " is dead: its process exited or its pane was closed; revive it with munsu restart "
	const lead = "munsu attach on tmux needs a terminal; run munsu attach fix.login/lead from one"
	for _, c := range []struct {
		name, target   string
		tmux, terminal bool
		state          proc.State
		leadLive       bool
		want           string
	}{
		{"tmux without a terminal", "fix.login/soldier-1", true, false, proc.Alive, false,
			"munsu attach on tmux needs a terminal; read the seat's screen with munsu ls fix.login/soldier-1, or talk to it with munsu send fix.login/soldier-1 TEXT, or run munsu attach fix.login/soldier-1 from a terminal"},
		{"tmux without a terminal, seat state unreadable", "fix.login/soldier-1", true, false, proc.Unknown, false,
			"munsu attach on tmux needs a terminal; read the seat's screen with munsu ls fix.login/soldier-1, or talk to it with munsu send fix.login/soldier-1 TEXT, or run munsu attach fix.login/soldier-1 from a terminal"},
		{"tmux with a terminal", "fix.login/soldier-1", true, true, proc.Alive, false, "attached fix.login/soldier-1"},
		{"herdr without a terminal", "fix.login/soldier-1", false, false, proc.Alive, false, "attached fix.login/soldier-1"},
		{"tmux without a terminal, dead seat whose pane is kept", "fix.login/soldier-1", true, false, proc.Dead, false, "seat fix.login/soldier-1" + revive + "fix.login/soldier-1"},
		{"tmux without a terminal, dead seat with no pane", "fix.login/soldier-2", true, false, proc.Alive, false, "seat fix.login/soldier-2" + revive + "fix.login/soldier-2"},
		{"tmux with a terminal, dead seat whose pane is kept", "fix.login/soldier-1", true, true, proc.Dead, false, "attached fix.login/soldier-1"},
		{"tmux without a terminal, live lead pane", "fix.login/lead", true, false, proc.Alive, true, lead},
		{"tmux without a terminal, gone lead pane", "fix.login/lead", true, false, proc.Alive, false, "the lead pane of task fix.login is gone"},
		{"tmux with a terminal, live lead pane", "fix.login/lead", true, true, proc.Alive, true, "attached lead:%1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			var attached string
			r.a.host = attachHosts(&attached, c.tmux, c.state, c.leadLive)
			r.a.terminal = c.terminal
			r.run("attach", c.target)
			got := r.out.String() + r.err.String()
			if attached != "" {
				got += "attached " + attached
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("want %q in:\n%s", c.want, got)
			}
		})
	}
}

// TestQuietKeepsTerminal: the dashboard runs attach through quiet, which turns tty and prompt
// off but must leave the terminal it was started on.
func TestQuietKeepsTerminal(t *testing.T) {
	r := newRig(t, true)
	r.fixture(t)
	var attached string
	r.a.host = attachHosts(&attached, true, proc.Alive, false)
	r.a.terminal = true
	if err := r.a.quiet("", "attach", "fix.login/soldier-1"); err != nil || attached != "fix.login/soldier-1" {
		t.Fatalf("quiet attach: %v, attached %q", err, attached)
	}
}

// TestPickers: on a TTY the lead may leave out a command's target and pick it; a seat, --json
// or no TTY keeps the usage refusal. Accessible huh reads the pick as an option number: tasks
// list fix.login only, and its seats reviewer-1.r1, soldier-1, soldier-2. A lone send argument
// that resolves as an address, or is a bare seat of several tasks, is the target, and the body
// is asked. other adds task fix.other with a soldier-1. The lead outboxes are appended to the
// output.
func TestPickers(t *testing.T) {
	for _, c := range []struct {
		name             string
		tty, seat, other bool
		args             []string
		in               string
		want             string
	}{
		{"attach picks a seat", true, false, false, []string{"attach"}, "2\n", "attached fix.login/soldier-1"},
		{"attach without a TTY", false, false, false, []string{"attach"}, "", "usage: munsu attach"},
		{"send picks the recipient of the text", true, false, false, []string{"send", "hi", "--dry-run"}, "2\n", "route to fix.login/soldier-1:"},
		{"send asks the body for a lone address", true, false, false, []string{"send", "fix.login/soldier-1"}, "hello\n", "to: fix.login/soldier-1\n\nhello"},
		{"send asks again for an empty body", true, false, false, []string{"send", "soldier-1"}, "\nhello\n", "to: fix.login/soldier-1\n\nhello"},
		{"send asks the body for a bare reader of an ended round", true, false, false, []string{"send", "reviewer-1.r1"}, "hello\n", "to: fix.login/reviewer-1.r1\n\nhello"},
		{"send sends a typed - as the body", true, false, false, []string{"send", "fix.login/soldier-1"}, "-\n", "to: fix.login/soldier-1\n\n-"},
		{"send --steer asks the body for a lone address", true, false, false, []string{"send", "fix.login/soldier-1", "--steer"}, "hello\n", "to: fix.login/soldier-1\nsteer: yes\n\nhello"},
		{"send --steer to a lone lead asks nothing", true, false, false, []string{"send", "fix.login/lead", "--steer"}, "", "munsu send fix.login/lead TEXT"},
		{"send to a lone address of no task asks nothing", true, false, false, []string{"send", "fix.nope/soldier-1"}, "", "no task fix.nope"},
		{"send dry-run of a lone address asks nothing", true, false, false, []string{"send", "fix.login/soldier-1", "--dry-run"}, "", "route to fix.login/soldier-1:"},
		{"send picks among the hits of an ambiguous seat", true, false, true, []string{"send", "soldier-1"}, "2\nhello\n", "\n1. fix.login/soldier-1\n2. fix.other/soldier-1\nEnter a number between 1 and 2"},
		{"send asks the body for an ambiguous seat", true, false, true, []string{"send", "soldier-1"}, "2\nhello\n", "to: fix.other/soldier-1\n\nhello"},
		{"send without a TTY", false, false, false, []string{"send", "fix.login/soldier-1"}, "", "usage: munsu send"},
		{"stop picks a task", true, false, false, []string{"stop", "--seat", "soldier-9"}, "1\n", "seat soldier-9 is the hand-in seat"},
		{"stop without a TTY", false, false, false, []string{"stop"}, "", "usage: munsu stop"},
		{"restart picks a seat", true, false, false, []string{"restart", "--harness", "nope"}, "2\n", "harness nope"},
		{"restart without a TTY", false, false, false, []string{"restart"}, "", "usage: munsu restart"},
		{"review picks a task", true, false, false, []string{"review"}, "1\n", "opening a round on fix.login"},
		{"review without a TTY", false, false, false, []string{"review"}, "", "usage: munsu review"},
		{"hold picks a seat", true, false, false, []string{"hold"}, "2\n", "fix.login/soldier-1 is on hold"},
		{"hold without a TTY", false, false, false, []string{"hold"}, "", "usage: munsu hold"},
		{"hold --off labels a seat on hold", true, false, false, []string{"hold", "--off"}, "3\n", "3. fix.login/soldier-2  (dead, soldier, on hold)"},
		{"release labels a seat's held messages", true, false, false, []string{"release"}, "2\n", "2. fix.login/soldier-1  (alive, soldier, 1 held)"},
		{"release picks a seat", true, false, false, []string{"release"}, "2\n", "fix.login/soldier-1 released 1 held message;"},
		{"release without a TTY", false, false, false, []string{"release"}, "", "usage: munsu release"},
		{"ls transcript picks a seat", true, false, false, []string{"ls", "--transcript"}, "2\n", "typed bold"},
		{"ls transcript picks a seat of the task", true, false, false, []string{"ls", "fix.login", "--transcript"}, "2\n", "typed bold"},
		{"ls transcript picks a seat of a stopped task", true, false, false, []string{"ls", "gone", "--transcript"}, "1\n", "kept in the record"},
		{"ls transcript without a TTY", false, false, false, []string{"ls", "fix.login", "--transcript"}, "", "--transcript reads one seat"},
		{"hold in a seat never picks", true, true, false, []string{"hold"}, "2\n", "usage: munsu hold"},
		{"hold with --json never picks", true, false, false, []string{"hold", "--json"}, "2\n", "usage: munsu hold"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// huh reads options[-1] when accessible input ends, which would take down the
			// binary and hide the rows after this one.
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("picker panicked, likely out of input %q: %v", c.in, p)
				}
			}()
			r := newRig(t, c.tty)
			r.fixture(t)
			gone := r.tasks(".done", "gone.100")
			taskDir(t, gone, "gone", "solo", nil)
			seatYAML(t, gone, "soldier-1", taskdir.Seat{}, false)
			write(t, filepath.Join(gone, "seats", "soldier-1", "transcript"), []byte("kept in the record\n"))
			var attached string
			r.a.host = func(string, store.Home) (pane.Host, error) {
				return attachHost{fakeHost{alive: map[string]proc.State{"fix.login/soldier-1": proc.Alive}}, &attached}, nil
			}
			r.a.prompt, r.a.accessible = c.tty, true
			if c.in != "" {
				r.a.in = iotest.OneByteReader(strings.NewReader(c.in))
			}
			if c.other {
				d := filepath.Join(r.home, ".munsu", "tasks")
				b, err := os.ReadFile(filepath.Join(d, "fix.login", "layout.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(d, "fix.other", "layout.yaml"), b)
				write(t, filepath.Join(d, "fix.other", "task.yaml"), task.Task{ID: "fix.other", UUID: "u2", Project: "app", Host: "tmux", BaseBranch: "main"})
				write(t, filepath.Join(d, "fix.other", "seats", "soldier-1", "seat.yaml"), taskdir.Seat{Role: "soldier", Harness: "claude"})
			}
			if c.seat {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", "soldier-2")
			}
			r.run(c.args...)
			got := r.out.String() + r.err.String()
			if attached != "" {
				got += "attached " + attached
			}
			msgs, _ := filepath.Glob(filepath.Join(r.home, ".munsu", "tasks", "*", "seats", "lead", "outbox", "*"))
			for _, m := range msgs {
				b, err := os.ReadFile(m)
				if err != nil {
					t.Fatal(err)
				}
				got += string(b)
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("want %q in:\n%s", c.want, got)
			}
		})
	}
}

// TestPickerRefusals: a picker run refuses when there is nothing to pick.
func TestPickerRefusals(t *testing.T) {
	for _, c := range []struct {
		name    string
		tasks   bool
		refusal string
	}{
		{"no live task", false, "nothing to pick: no live task has a seat; start one with munsu start <id> -m TEXT"},
		{"one live task", true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.fixture(t)
			if !c.tasks {
				if err := os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks")); err != nil {
					t.Fatal(err)
				}
			}
			r.a.prompt, r.a.accessible, r.a.in = true, true, strings.NewReader("2\n")
			code := r.run("hold")
			if c.refusal == "" && code != 0 || c.refusal != "" && !strings.Contains(r.err.String(), c.refusal) {
				t.Errorf("exit %d, want refusal %q, got %s%s", code, c.refusal, r.out.String(), r.err.String())
			}
		})
	}
}

// TestPickerGolden pins the seat picker as accessible huh prints it.
func TestPickerGolden(t *testing.T) {
	r := newRig(t, true)
	r.fixture(t)
	r.a.prompt, r.a.accessible, r.a.in = true, true, strings.NewReader("2\n")
	if code := r.run("hold"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	golden(t, "picker-hold.tty.golden", r.out.String())
}

// TestSpinner: a TTY run shows the spinner and holds warnings until it ends; --json and a
// non-TTY run show none.
func TestSpinner(t *testing.T) {
	for _, c := range []struct {
		name string
		tty  bool
		args []string
		spin bool
	}{
		{"tty", true, []string{"review", "fix.login"}, true},
		{"json", true, []string{"review", "fix.login", "--json"}, false},
		{"no tty", false, []string{"review", "fix.login"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			r.a.prompt, r.a.accessible = c.tty, true
			r.run(c.args...)
			if got := strings.Contains(r.out.String(), "opening a round on fix.login"); got != c.spin {
				t.Errorf("spinner shown %v, want %v: %q", got, c.spin, r.out.String())
			}
		})
	}
	r := newRig(t, true)
	r.a.accessible = true
	r.a.e.Warn = r.a.warn
	err := r.a.spin("working", func() error {
		r.a.e.Warn("late")
		if r.err.Len() != 0 {
			t.Errorf("warning printed under the spinner: %q", r.err.String())
		}
		return nil
	})
	if err != nil || !strings.Contains(r.err.String(), "warning: late") {
		t.Errorf("err %v, held warning not printed: %q", err, r.err.String())
	}
}
