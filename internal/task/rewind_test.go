package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

const (
	// cutCommand rewinds as claude.yaml does, by a command run first; cutFile as pi.yaml does,
	// from a file munsu cuts.
	cutCommand = fakeHarness + "session_store: claude\nsession_rewind: [cut, \"{source}\", \"{point}\", \"{session}\"]\n"
	cutFile    = fakeHarness + "session_store: pi\nsession_rewind: [--from, \"{source}\", --session, \"{session}\"]\n"
	// The point of each made-up turn.
	turn1, turn2 = "bbbbbbb1", "bbbbbbb2"
)

type rewindRig struct {
	f    *fixture
	tk   *Task
	pi   bool
	full string
}

// turns is a made-up conversation of two finished turns, in claude's or pi's format.
func turns(pi bool) string {
	var b strings.Builder
	parent := "00000000"
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	if pi {
		line(`{"type":"session","version":3,"id":"x"}`)
	}
	for i, word := range []string{"first", "second --token=abc123def456"} {
		u, a := fmt.Sprintf("aaaaaaa%d", i+1), fmt.Sprintf("bbbbbbb%d", i+1)
		if pi {
			line(`{"type":"message","id":%q,"parentId":%q,"message":{"role":"user","content":%q}}`, u, parent, word)
			line(`{"type":"message","id":%q,"parentId":%q,"timestamp":"2000-01-01T00:00:00Z","message":{"role":"assistant","content":[],"stopReason":"stop"}}`, a, u)
		} else {
			line(`{"type":"user","uuid":%q,"parentUuid":%q,"message":{"content":%q}}`, u, parent, word)
			line(`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":"2000-01-01T00:00:00Z","message":{"content":[],"stop_reason":"end_turn"}}`, a, u)
		}
		parent = a
	}
	return b.String()
}

// store is the file rig's harness keeps session sid of the soldier in.
func (r *rewindRig) store(sid string) string {
	home := filepath.Dir(r.f.e.Home.Root)
	if !r.pi {
		return filepath.Join(home, ".claude", "projects", "-x", sid+".jsonl")
	}
	cwd := seatOf(r.f, r.tk, "soldier-1").Tree.Path
	return filepath.Join(home, ".pi", "agent", "sessions", "--"+strings.ReplaceAll(strings.Trim(cwd, "/"), "/", "-")+"--", "t_"+sid+".jsonl")
}

func write(t *testing.T, path, body string) {
	t.Helper()
	noErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	noErr(t, os.WriteFile(path, []byte(body), 0o600))
}

// newRewindRig is task t1 whose soldier has taken two turns and ended them, on a harness that
// cuts by a command (claude) or from a file (pi). The fake cut command writes what script says.
func newRewindRig(t *testing.T, pi bool) *rewindRig {
	t.Helper()
	f := newFixture(t)
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(map[bool]string{false: cutCommand, true: cutFile}[pi]), 0o600))
	r := &rewindRig{f: f, tk: f.mustStart("t1"), pi: pi, full: turns(pi)}
	write(t, r.store(r.session()), r.full)
	says(f, r.tk, "soldier-1", "done")
	// cut SOURCE POINT SESSION: the lines up to the point, then claude's two local-command
	// entries.
	r.script(t, `sed "/\"uuid\":\"$point\"/q" "$dir/$source.jsonl" > "$dir/$session.jsonl"
printf '%s\n' '{"type":"user","uuid":"ccccccc1","parentUuid":"'"$point"'","isMeta":true,"message":{"content":"<local-command-caveat>"}}' \
  '{"type":"system","subtype":"local_command","uuid":"ccccccc2","parentUuid":"ccccccc1"}' >> "$dir/$session.jsonl"`)
	// A launch from munsu's cut file writes the new conversation, as pi does.
	exec := f.e.Sys.execve
	f.e.Sys.execve = func(bin string, argv, env []string) error {
		if i := slices.Index(argv, "--from"); i >= 0 {
			data, err := os.ReadFile(argv[i+1])
			if err != nil {
				return err
			}
			write(t, r.store(argv[i+3]), string(data))
		}
		return exec(bin, argv, env)
	}
	f.host.spawned, f.host.killed = nil, nil
	return r
}

// script makes the fake harness's cut command run body with source, point, session and the
// store's dir set.
func (r *rewindRig) script(t *testing.T, body string) {
	t.Helper()
	dir := filepath.Dir(r.store("x"))
	bin := filepath.Join(filepath.Dir(r.f.e.Home.Root), "bin", "fakeagent")
	noErr(t, os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = --isolate ] && shift\nsource=$2 point=$3 session=$4 dir='"+dir+"'\n"+body+"\n"), 0o700))
}

func (r *rewindRig) session() string { return seatOf(r.f, r.tk, "soldier-1").Session }

func (r *rewindRig) rewind(to string, dry bool) (*Rewinding, error) {
	return Rewind(context.Background(), r.f.e, "t1", "soldier-1", to, Pin{}, dry)
}

// records is what a refused rewind leaves as it was.
func (r *rewindRig) records(t *testing.T) string {
	t.Helper()
	var out string
	for _, p := range []string{r.tk.dir.TaskYAML(), r.tk.SeatDir("soldier-1").SeatYAML(), r.tk.SeatDir("soldier-1").Busy()} {
		b, err := os.ReadFile(p)
		if !errors.Is(err, os.ErrNotExist) {
			noErr(t, err)
		}
		out += string(b)
	}
	ents, err := os.ReadDir(filepath.Dir(r.store("x")))
	noErr(t, err)
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(r.store("x")), e.Name()))
		noErr(t, err)
		out += e.Name() + string(b)
	}
	return out
}

func TestRewind(t *testing.T) {
	t.Parallel()
	for _, pi := range []bool{false, true} {
		t.Run(map[bool]string{false: "cut by the harness", true: "cut by munsu"}[pi], func(t *testing.T) {
			t.Parallel()
			r := newRewindRig(t, pi)
			f, tk := r.f, r.tk
			from := r.session()
			tree := seatOf(f, tk, "soldier-1").Tree.Path
			write(t, filepath.Join(tree, "b.txt"), "b\n")
			git(t, tree, "add", "b.txt")
			git(t, tree, "commit", "-q", "-m", "b")
			write(t, filepath.Join(tree, "c.txt"), "c\n")
			head := git(t, tree, "rev-parse", "HEAD")

			l, err := RewindPoints(context.Background(), f.e, "t1", "soldier-1", Pin{})
			noErr(t, err)
			if len(l.Points) != 2 || l.Points[0].ID != turn1 || l.Points[0].End || !l.Points[1].End || strings.Contains(l.Points[1].Prompt, "abc123def456") || l.Points[0].Prompt != "first" || l.Points[0].Since == nil || *l.Points[0].Since != (SinceRewind{Commits: 1, Uncommitted: 1}) {
				t.Fatalf("points %+v", l.Points)
			}
			before := r.records(t)
			dry, err := r.rewind(turn1, true)
			noErr(t, err)
			if !dry.DryRun || dry.Point.Since == nil || *dry.Point.Since != (SinceRewind{Commits: 1, Uncommitted: 1}) || r.records(t) != before || len(f.host.killed) != 0 {
				t.Fatalf("dry run %+v, killed %v", dry, f.host.killed)
			}
			got, err := r.rewind(turn1, false)
			noErr(t, err)
			s := seatOf(f, tk, "soldier-1")
			rw := s.LastRewind()
			if s.Session == from || rw == nil || rw.From != from || rw.Session != s.Session || rw.Point != turn1 || rw.Conversation != taskdir.ForkCopied || rw.Gen != s.Gen || s.Gen != 2 || got.Point.ID != turn1 ||
				!slices.Equal(f.host.killed, []string{"t1/soldier-1"}) || !slices.Equal(f.host.spawned, []string{"t1/soldier-1"}) {
				t.Fatalf("seat %+v rewind %+v, killed %v spawned %v", s, rw, f.host.killed, f.host.spawned)
			}
			// The old conversation, the commit and the uncommitted file stay.
			if old, err := os.ReadFile(r.store(from)); err != nil || string(old) != r.full {
				t.Fatalf("old conversation %v", err)
			}
			if git(t, tree, "rev-parse", "HEAD") != head || git(t, tree, "status", "--porcelain") != "?? c.txt" {
				t.Fatal("the tree changed")
			}
			if _, err := os.Lstat(tk.SeatDir("soldier-1").Cut()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cut file left: %v", err)
			}
			argv := f.execs["soldier-1"].argv
			want := []string{"fakeagent", "--resume", s.Session, "--isolate", rewindLine}
			if pi {
				want = []string{"fakeagent", "--from", tk.SeatDir("soldier-1").Cut(), "--session", s.Session, "--isolate", rewindLine}
			}
			if !slices.Equal(argv, want) {
				t.Fatalf("argv %q, want %q", argv, want)
			}
			kept, err := os.ReadFile(r.store(s.Session))
			noErr(t, err)
			if !strings.Contains(string(kept), turn1) || strings.Contains(string(kept), turn2) {
				t.Fatalf("copy %s", kept)
			}
			in, err := Inspect(f.e, "t1/soldier-1", "")
			noErr(t, err)
			evs, err := tk.dir.ReadEvents(0)
			noErr(t, err)
			ev := evs[len(evs)-1]
			if len(in.Rewinds) != 1 || in.Rewinds[0].From != from || in.Rewinds[0].Point != turn1 || in.Rewinds[0].At.IsZero() ||
				ev.Kind != taskdir.EventSeatLaunched || ev.Policy.RewoundFrom != from || ev.Policy.RewoundTo != turn1 || !strings.Contains(ev.Detail, "rewound to "+turn1) || ev.Policy.ForkedFrom != "" || !strings.Contains(in.Sessions[0].PolicyText(), "rewound to "+turn1) || strings.Contains(in.Sessions[0].PolicyText(), "new conversation") {
				b, _ := json.Marshal(ev)
				t.Fatalf("inspect %+v, event %s", in.Rewinds, b)
			}
			// A restart keeps the rewound conversation, and says so no more.
			noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
			if x := f.execs["soldier-1"].argv; !slices.Equal(x, []string{"fakeagent", "--resume", s.Session, "--isolate", restartLine}) {
				t.Fatalf("restart argv %q", x)
			}
		})
	}
}

// TestRewindRefusals: each refusal leaves the seat, its process and its conversation as they
// were, beside the nearest rewind that runs.
func TestRewindRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		pi   bool
		set  func(*testing.T, *rewindRig)
		to   string
		want string
	}{
		{"an earlier turn", false, nil, turn1, ""},
		// The cut runs isolated on files munsu writes anew, not on what the seat left there.
		{"a changed isolation file", false, func(t *testing.T, r *rewindRig) {
			noErr(t, os.WriteFile(r.f.e.Home.Harnesses("fake.yaml"), []byte(strings.Replace(cutCommand, "[--isolate]", `[--isolate, "{asset:empty-mcp.json}"]`, 1)), 0o600))
			path := filepath.Join(r.tk.SeatDir("soldier-1").Cfg(), "empty-mcp.json")
			write(t, path, "changed")
			r.script(t, `shift; source=$2 point=$3 session=$4; [ "$(cat '`+path+`')" != changed ] || exit 1
sed "/\"uuid\":\"$point\"/q" "$dir/$source.jsonl" > "$dir/$session.jsonl"`)
		}, turn1, ""},
		{"between turns after an API error", false, func(_ *testing.T, r *rewindRig) { says(r.f, r.tk, "soldier-1", "failed") }, turn1, ""},
		{"in a turn", false, func(_ *testing.T, r *rewindRig) { says(r.f, r.tk, "soldier-1", "busy") }, turn1, "is in a turn"},
		{"waiting for an answer", false, func(_ *testing.T, r *rewindRig) { says(r.f, r.tk, "soldier-1", "input") }, turn1, "waits for a person"},
		{"state unknown", false, func(t *testing.T, r *rewindRig) { noErr(t, os.Remove(r.tk.SeatDir("soldier-1").Busy())) }, turn1, "has not said"},
		{"an agent that exited", false, func(t *testing.T, r *rewindRig) {
			noErr(t, os.Remove(r.tk.SeatDir("soldier-1").Busy()))
			r.f.host.state["t1/soldier-1"] = proc.Dead
			probe := r.f.e.Sys.probe
			r.f.e.Sys.probe = func(pid int) (proc.Ident, error) {
				if len(r.f.host.spawned) == 0 {
					return proc.Ident{}, proc.ErrNoProcess
				}
				return probe(pid)
			}
		}, turn1, ""},
		{"an old process left running", false, func(t *testing.T, r *rewindRig) {
			noErr(t, os.Remove(r.tk.SeatDir("soldier-1").Busy()))
			leftRunning(r.f, 0)
		}, turn1, "now runs other…kill "},
		{"no conversation that has run", false, func(t *testing.T, r *rewindRig) { noErr(t, os.Remove(r.store(r.session()))) }, turn1, "no conversation that has run"},
		{"not a turn's end", false, nil, "aaaaaaa1", "not the end of a finished turn"},
		{"where the conversation ends", false, nil, turn2, "ends at " + turn2 + " already"},
		{"a harness with no session_rewind", false, func(t *testing.T, r *rewindRig) {
			noErr(t, os.WriteFile(r.f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"session_store: claude\n"), 0o600))
		}, turn1, "has no session_rewind"},
		{"a pending rewind", true, func(t *testing.T, r *rewindRig) {
			s := seatOf(r.f, r.tk, "soldier-1")
			s.Rewinds = []taskdir.Rewind{{From: "x", Session: s.Session, Point: turn1, Conversation: taskdir.ForkPending}}
			noErr(t, os.Remove(r.store(s.Session)))
			noErr(t, r.tk.dir.WriteYAML(r.tk.SeatDir("soldier-1").SeatYAML(), s))
		}, turn1, "has not been made yet"},
		{"a seat that writes nothing", false, role("access: none"), turn1, ""},
		{"a headless writer", false, role("access: write, headless: true"), turn1, "runs headless"},
		{"a pending fork", false, func(t *testing.T, r *rewindRig) {
			s := seatOf(r.f, r.tk, "soldier-1")
			s.Fork = &taskdir.Fork{Task: "t0", Seat: "soldier-1", Harness: "fake", Session: "x", Conversation: taskdir.ForkPending}
			noErr(t, os.Remove(r.store(s.Session)))
			noErr(t, r.tk.dir.WriteYAML(r.tk.SeatDir("soldier-1").SeatYAML(), s))
		}, turn1, "has not been made yet"},
		{"a budget a pane seat cannot be metered under", false, func(_ *testing.T, r *rewindRig) { r.f.e.Config.Budgets.Task.MaxTokens = 100 }, turn1, "unknown spend"},
		{"a session file it cannot read", true, func(t *testing.T, r *rewindRig) {
			write(t, r.store(r.session()), strings.Replace(r.full, `"version":3`, `"version":9`, 1))
		}, turn1, "cannot read the turns"},
		{"a cut command that fails", false, func(t *testing.T, r *rewindRig) { r.script(t, "echo no such message >&2; exit 1") }, turn1, "did not make the cut copy…no such message"},
		{"a cut command that does not return", false, func(t *testing.T, r *rewindRig) {
			r.f.e.Sys.rewindWait = 200e6
			r.script(t, "exec sleep 30")
		}, turn1, "did not make the cut copy…deadline exceeded"},
		{"a cut command that writes nothing", false, func(t *testing.T, r *rewindRig) { r.script(t, "exit 0") }, turn1, "it wrote no conversation"},
		{"a harness that ignores the point", false, func(t *testing.T, r *rewindRig) { r.script(t, `cp "$dir/$source.jsonl" "$dir/$session.jsonl"`) }, turn1, "does not end at " + turn1},
		{"a copy that stops short", false, func(t *testing.T, r *rewindRig) {
			r.script(t, `sed '/aaaaaaa1/q' "$dir/$source.jsonl" > "$dir/$session.jsonl"`)
		}, turn1, "does not end at " + turn1},
		{"a turn that starts while it copies", false, func(t *testing.T, r *rewindRig) {
			busy := r.tk.SeatDir("soldier-1").Busy()
			r.script(t, `sed "/\"uuid\":\"$point\"/q" "$dir/$source.jsonl" > "$dir/$session.jsonl"; printf 'gen=1 state=busy\n' > '`+busy+"'")
		}, turn1, "is in a turn"},
		{"a turn that ran while it copied", false, func(t *testing.T, r *rewindRig) {
			r.script(t, `sed "/\"uuid\":\"$point\"/q" "$dir/$source.jsonl" > "$dir/$session.jsonl"
printf '%s\n' '{"type":"user","uuid":"aaaaaaa9","parentUuid":"bbbbbbb2","message":{"content":"late"}}' >> "$dir/$source.jsonl"`)
		}, turn1, "went on while munsu copied it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRewindRig(t, tc.pi)
			if tc.set != nil {
				tc.set(t, r)
			}
			busy, _ := os.ReadFile(r.tk.SeatDir("soldier-1").Busy())
			var before string
			if tc.want != "" {
				before = r.records(t)
			}
			_, err := r.rewind(tc.to, false)
			if tc.want == "" {
				noErr(t, err)
				if len(r.f.host.spawned) != 1 {
					t.Fatalf("spawned %v", r.f.host.spawned)
				}
				return
			}
			rest := fmt.Sprint(err)
			for _, part := range strings.Split(tc.want, "…") {
				i := strings.Index(rest, part)
				if i < 0 {
					t.Fatalf("err %v, want %q", err, tc.want)
				}
				rest = rest[i:]
			}
			if len(r.f.host.killed)+len(r.f.host.spawned) != 0 {
				t.Fatalf("killed %v spawned %v", r.f.host.killed, r.f.host.spawned)
			}
			// A turn that began while munsu copied changed the hook state or the conversation
			// itself; nothing else did.
			if after := r.records(t); !strings.Contains(tc.name, "while") && after != before {
				t.Fatalf("changed:\n%s\nwas %q:\n%s", after, busy, before)
			}
			if s := seatOf(r.f, r.tk, "soldier-1"); s.LastRewind() != nil && s.LastRewind().Conversation != taskdir.ForkPending {
				t.Fatalf("recorded %+v", s.LastRewind())
			}
		})
	}
}

// role rewrites the soldier's role in the rig's task.
func role(fields string) func(*testing.T, *rewindRig) {
	return func(t *testing.T, r *rewindRig) {
		noErr(t, os.WriteFile(r.tk.dir.LayoutYAML(), []byte(strings.Replace(duo, "access: write", fields, 1)), 0o600))
	}
}

// TestRewindScope: who rewinds which seat.
func TestRewindScope(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t, false)
	noErr(t, r.tk.dir.Mkdir(string(r.tk.SeatDir("reviewer-2.r1"))))
	noErr(t, r.tk.dir.WriteYAML(r.tk.SeatDir("reviewer-2.r1").SeatYAML(), &taskdir.Seat{Role: "reviewer", Harness: "fake", Gen: 1}))
	for _, tc := range []struct {
		name, seat, want string
		e                func(Env) Env
		pin              Pin
	}{
		{"the lead", "soldier-1", "", nil, Pin{UUID: r.tk.UUID, Gen: 1}},
		{"a seat", "soldier-1", "only the lead", func(e Env) Env { e.Seat, e.Task = "soldier-1", "t1"; return e }, Pin{}},
		{"another run", "soldier-1", "is run", nil, Pin{UUID: "gone"}},
		{"a reader never spawned", "reviewer-1.r1", "never spawned", nil, Pin{}},
		{"a reader", "reviewer-2.r1", "is a reader", nil, Pin{}},
	} {
		e := r.f.e
		if tc.e != nil {
			e = tc.e(e)
		}
		_, err := RewindPoints(context.Background(), e, "t1", tc.seat, tc.pin)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	_, err := Stop(context.Background(), r.f.e, "t1", StopOpts{Discard: true})
	noErr(t, err)
	if _, err := RewindPoints(context.Background(), r.f.e, "t1", "soldier-1", Pin{}); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("a stopped task: %v", err)
	}
}

// TestRewindUnlaunched: the same crash where the harness made the copy before the kill: the next
// start resumes the copy and is told of the rewind, never the conversation the seat left.
func TestRewindUnlaunched(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t, false)
	f := r.f
	from := r.session()
	f.host.silent, f.e.Sys.identWait = true, 100e6
	got, err := r.rewind(turn1, false)
	s := seatOf(f, r.tk, "soldier-1")
	if err == nil || got == nil || s.Session == from || s.LastRewind().From != from || s.LastRewind().Gen != 0 {
		t.Fatalf("rewind %v: %+v %+v", err, got, s)
	}
	f.host.silent, f.e.Sys.identWait = false, OS().identWait
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
	if x := f.execs["soldier-1"].argv; !slices.Equal(x, []string{"fakeagent", "--resume", s.Session, "--isolate", rewindLine}) {
		t.Fatalf("argv %q", x)
	}
}

// TestRewindPending: a rewind whose intent is recorded and whose harness has not written the
// copy, as after a crash before the launch ran: every launch starts from the same cut, never a
// blank or the whole conversation.
func TestRewindPending(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t, true)
	f, tk := r.f, r.tk
	from := r.session()
	ok := f.e.Sys.execve
	f.e.Sys.execve = func(string, []string, []string) error { return errors.New("died before the harness ran") }
	f.host.silent, f.e.Sys.identWait, f.e.Sys.rewindWait = true, 100e6, 100e6
	got, err := r.rewind(turn1, false)
	s := seatOf(f, tk, "soldier-1")
	rw := s.Rewinding()
	if err == nil || got == nil || s.Session == from || rw == nil || rw.From != from || rw.Session != s.Session {
		t.Fatalf("rewind %v: %+v %+v", err, got, s)
	}
	cut := tk.SeatDir("soldier-1").Cut()
	kept, err := os.ReadFile(cut)
	noErr(t, err)
	if strings.Contains(string(kept), turn2) {
		t.Fatalf("cut %s", kept)
	}
	f.e.Sys.execve, f.host.silent, f.e.Sys.identWait = ok, false, OS().identWait

	// With the cut gone nothing is launched; --fresh takes a blank one, which is asked for.
	noErr(t, os.Rename(cut, cut+".away"))
	if err := Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""); err == nil || !strings.Contains(err.Error(), "--fresh") {
		t.Fatalf("restart with no cut: %v", err)
	}
	noErr(t, os.Rename(cut+".away", cut))
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
	if x := f.execs["soldier-1"].argv; !slices.Equal(x, []string{"fakeagent", "--from", cut, "--session", s.Session, "--isolate", rewindLine}) {
		t.Fatalf("argv %q", x)
	}
	if now := seatOf(f, tk, "soldier-1"); now.Session != s.Session || now.LastRewind().Gen != now.Gen {
		t.Fatalf("seat %+v", now)
	}
	// A copy the harness left short of the point is launched by no restart but a fresh one.
	stuck := seatOf(f, tk, "soldier-1")
	stuck.LastRewind().Conversation = taskdir.ForkPending
	copied, err := os.ReadFile(r.store(s.Session))
	noErr(t, err)
	write(t, r.store(s.Session), `{"type":"session","version":3,"id":"x"}`+"\n")
	noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), stuck))
	if err := Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""); err == nil || !strings.Contains(err.Error(), "does not reach") {
		t.Fatalf("restart on a short copy: %v", err)
	}
	write(t, r.store(s.Session), string(copied))
	// Once the harness holds the copy it is resumed, and the cut goes.
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
	if x := f.execs["soldier-1"].argv; !slices.Equal(x, []string{"fakeagent", "--resume", s.Session, "--isolate", restartLine}) {
		t.Fatalf("argv %q", x)
	}
	if _, err := os.Lstat(cut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cut file left: %v", err)
	}
	// A rewind left pending gives way to --fresh.
	w := seatOf(f, tk, "soldier-1")
	w.LastRewind().Conversation = taskdir.ForkPending
	write(t, r.store(w.Session), `{"type":"session","version":3,"id":"x"}`+"\n")
	noErr(t, os.WriteFile(cut, kept, 0o600))
	noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w))
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", true, "", ""))
	if now := seatOf(f, tk, "soldier-1"); now.LastRewind().Conversation != taskdir.ForkDropped || !slices.Contains(f.execs["soldier-1"].argv, "--session") || slices.Contains(f.execs["soldier-1"].argv, "--from") {
		t.Fatalf("fresh: %+v %q", now.LastRewind(), f.execs["soldier-1"].argv)
	}
}
