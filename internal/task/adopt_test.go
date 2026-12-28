package task

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
)

const adoptSID = "5e551011-0000-4000-8000-00000000abcd"

// adoptRig is task t1 of layout crew with the Human's tmux server beside it: pane %1 runs the
// fake harness, idle, in session adoptSID, which claude's record of its process names; its
// clock moves only on Sys.sleep.
func adoptRig(t *testing.T) (*fixture, *humanHost) {
	f := newFixture(t)
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"session_store: claude\ncomposer: {border: \"─\", herdr_empty: [\"─\", \"❯\", \"─\"], busy: [esc to interrupt]}\n"), 0o600))
	f.crew("limits: {max_seats: 4, max_depth: 1}\n")
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	p := pane.Pane{Addr: pane.ForeignAddr("%1:/tmp/h"), ID: "%1", Where: "main:0.0", Cwd: "/src", Fg: proc.Ident{PID: 4242, Start: start, Program: "fakeagent --resume"}}
	h := &humanHost{fakeHost: f.host, panes: []pane.Pane{p}, fg: map[pane.Addr]proc.Ident{p.Addr: p.Fg}, procs: map[int]proc.Ident{p.Fg.PID: p.Fg}}
	probe := f.e.Sys.probe
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		if id, ok := h.procs[pid]; ok {
			return id, nil
		}
		if pid == p.Fg.PID {
			return proc.Ident{}, proc.ErrNoProcess
		}
		return probe(pid)
	}
	host := f.e.Host
	f.e.Host = func(name string) (pane.Host, error) {
		if name == pane.Tmux {
			return h, nil
		}
		return host(name)
	}
	home := filepath.Dir(f.e.Home.Root)
	rec := fmt.Sprintf(`{"pid":4242,"sessionId":%q,"procStart":%q,"kind":"interactive"}`, adoptSID, start.Format("Mon Jan _2 15:04:05 2006"))
	for p, body := range map[string]string{filepath.Join(home, ".claude", "sessions", "4242.json"): rec,
		filepath.Join(home, ".claude", "projects", "-src", adoptSID+".jsonl"): "{}\n"} {
		noErr(t, os.MkdirAll(filepath.Dir(p), 0o700))
		noErr(t, os.WriteFile(p, []byte(body), 0o600))
	}
	draft(f, "❯")
	clock := time.Now()
	f.e.Sys.now = func() time.Time { return clock }
	f.e.Sys.sleep = func(d time.Duration) { clock = clock.Add(d) }
	return f, h
}

// draft shows line in the composer of every pane the fixture's host reads.
func draft(f *fixture, line string) {
	f.host.screen = []string{"● ok", "──────────", line, "──────────"}
}

func (h *humanHost) close(a pane.Addr, fg proc.Ident) error {
	if got, ok := h.fg[a]; !ok || got.PID != fg.PID || !got.SameStart(fg) {
		return pane.ErrMismatch
	}
	h.closed = append(h.closed, a.String())
	delete(h.fg, a)
	if !h.deaf {
		delete(h.procs, fg.PID)
	}
	return nil
}

// TestAdopt: adopt takes a pane's conversation over through spawn's or restart's own path, each
// refusal beside its nearest valid row; a dry run changes nothing; --close closes the pane only
// while its process is the one checked, and without it adopt waits, bounded, for it to end; the
// seat resumes the session and a resume reports where it came from.
func TestAdopt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dead := func(f *fixture, _ *humanHost) { f.host.state["t1/soldier-1"] = proc.Dead }
	capped := func(f *fixture, h *humanHost) { dead(f, h); f.e.Config.Budgets.Workspace.MaxTokens = 100 }
	for _, tc := range []struct {
		name  string
		o     AdoptOpts
		setup func(*fixture, *humanHost)
		want  string
	}{
		{"capped role", AdoptOpts{Role: "worker"}, capped, "workspace budget"},
		{"capped seat", AdoptOpts{Seat: "soldier-1"}, capped, "workspace budget"},
		{"a new seat of a spawned role", AdoptOpts{Role: "worker"}, nil, ""},
		{"a hand-in role as a new seat", AdoptOpts{Role: "soldier"}, nil, "never spawned"},
		{"the hand-in seat, ended", AdoptOpts{Seat: "soldier-1"}, dead, ""},
		{"the hand-in seat, its old process left running", AdoptOpts{Seat: "soldier-1"}, func(f *fixture, _ *humanHost) { f.host.spawned = nil; leftRunning(f, 0) }, "now runs other…kill "},
		{"the hand-in seat, live", AdoptOpts{Seat: "soldier-1"}, nil, "is live…munsu attach t1/soldier-1"},
		{"a worker seat, live", AdoptOpts{Seat: "worker-1"}, nil, "is live…munsu stop t1 --seat worker-1"},
		{"a reader's role", AdoptOpts{Role: "reviewer"}, nil, "reads a round…munsu review t1"},
		{"both --role and --seat", AdoptOpts{Role: "worker", Seat: "soldier-1"}, nil, "one of --role and --seat"},
		{"a harness with no session_store", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) {
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness), 0o600)
		}, "names no session_store"},
		{"a process claude keeps no record of", AdoptOpts{Role: "worker"}, func(f *fixture, h *humanHost) { h.panes[0].Fg.PID = 4343; h.fg[h.panes[0].Addr] = h.panes[0].Fg }, "is unknown…--session"},
		{"a session named that no file holds", AdoptOpts{Role: "worker", Session: "5e551011-0000-4000-8000-0000000000ff"}, nil, "no file holds that session"},
		{"a session named that a file holds", AdoptOpts{Role: "worker", Session: adoptSID}, nil, ""},
		{"a pane mid-turn", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) { f.host.screen = []string{"esc to interrupt"} }, "mid-turn"},
		{"a munsu seat's pane", AdoptOpts{Role: "worker"}, func(_ *fixture, h *humanHost) { h.panes[0].Seat = true }, "munsu seat's"},
		{"no live pass", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) { os.WriteFile(f.e.Home.Verified(), nil, 0o600) }, "no live pass…munsu harness verify fake"},
		// A pass only at another version adopts, as start does, with the warning start gives.
		{"a pass only at another version", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) {
			v, _ := os.ReadFile(f.e.Home.Verified())
			noErr(f.t, os.WriteFile(f.e.Home.Verified(), []byte(strings.ReplaceAll(string(v), `"1.0"`, `"0.9"`)), 0o600))
		}, ""},
		{"a draft in its composer", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) { draft(f, "❯ keep me") }, "holds a draft"},
		{"its composer empty", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) { draft(f, "❯") }, ""},
		{"another process in its foreground by the second read", AdoptOpts{Role: "worker"}, func(f *fixture, h *humanHost) {
			sleep := f.e.Sys.sleep
			f.e.Sys.sleep = func(d time.Duration) {
				sleep(d)
				h.fg[h.panes[0].Addr] = proc.Ident{PID: 77, Start: time.Now(), Program: "-zsh"}
			}
		}, "runs another process…nothing changed"},
		{"its pane closed, its process deaf to the hangup", AdoptOpts{Role: "worker"}, func(_ *fixture, h *humanHost) { h.deaf = true }, "still runs…nothing spawned…kill 4242"},
		// The idle reads hold no lock; what changed then refuses before the pane is closed. The
		// nearest valid rows are "the hand-in seat, ended" and "a new seat of a spawned role".
		{"the seat live again by the end of the idle reads", AdoptOpts{Seat: "soldier-1"}, func(f *fixture, _ *humanHost) {
			dead(f, nil)
			sleep := f.e.Sys.sleep
			f.e.Sys.sleep = func(d time.Duration) {
				sleep(d)
				f.host.state["t1/soldier-1"] = proc.Alive
			}
		}, "is live…left as it was"},
		{"another adoption claiming a pane", AdoptOpts{Role: "worker"}, func(f *fixture, _ *humanHost) {
			fl, err := f.e.lockForeign()
			noErr(f.t, err)
			f.t.Cleanup(func() { fl.Close() })
		}, "another munsu observe or adopt…nothing changed"},
		{"an ended seat whose ident cannot be read", AdoptOpts{Seat: "soldier-1"}, func(f *fixture, _ *humanHost) {
			dead(f, nil)
			tk, _ := Load(f.e, "t1")
			os.WriteFile(tk.SeatDir("soldier-1").Ident(), []byte("{"), 0o600)
		}, "seat t1/soldier-1: …nothing changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, h := adoptRig(t)
			if tc.setup != nil {
				tc.setup(f, h)
			}
			tc.o.ID, tc.o.Pane, tc.o.Close = "t1", "%1", true
			if f.e.Config.Budgets.Workspace.Set() {
				dry := tc.o
				dry.DryRun = true
				_, err := Adopt(ctx, f.e, dry)
				want(t, err, tc.want)
			}
			ad, err := Adopt(ctx, f.e, tc.o)
			if tc.want != "" {
				rest := fmt.Sprint(err)
				for _, tok := range strings.Split(tc.want, "…") {
					i := strings.Index(rest, tok)
					if err == nil || i < 0 {
						t.Fatalf("Adopt = %v, want %q", err, tc.want)
					}
					rest = rest[i:]
				}
				if tk, _ := Load(f.e, "t1"); len(h.closed) != 0 && !h.deaf || len(tk.Dynamic) != 0 {
					t.Fatalf("a refused adopt closed %v, spawned %v", h.closed, tk.Dynamic)
				}
				if f.e.Config.Budgets.Workspace.Set() {
					tk, err := Load(f.e, "t1")
					noErr(t, err)
					s, err := tk.seat("soldier-1")
					noErr(t, err)
					if s.Gen != 1 || len(tk.Admitted) > 0 {
						t.Fatalf("changed generation %d or admission %v", s.Gen, tk.Admitted)
					}
				}
				return
			}
			tk, _ := Load(f.e, "t1")
			s, serr := tk.seat(ad.Seat)
			if err != nil || serr != nil || s.Session != adoptSID || !s.Resume || s.Adopted == nil || s.Adopted.Pane != "main:0.0" || len(h.closed) != 1 {
				t.Fatalf("Adopt = %+v, %v; seat %+v, %v; closed %v", ad, err, s, serr, h.closed)
			}
			if stale := strings.Contains(tc.name, "another version"); stale != slices.ContainsFunc(f.warns, func(w string) bool { return strings.Contains(w, "passed at another version") }) {
				t.Fatalf("warned %q", f.warns)
			}
		})
	}

	// A harness that resumes only in the session's dir takes a conversation over only as a writer
	// in the primary of a direct project: a role with no tree runs in a dir of its own.
	cwdScoped := &harness.Adapter{Name: "pi", SessionStore: "pi"}
	for _, tc := range []struct {
		name, role string
		access     layout.Access
		want       string
	}{
		{"a direct writer in the session's dir", "worker", layout.AccessWrite, ""},
		{"a role with no tree, in a direct project", "worker", layout.AccessNone, "resumes a session only in the dir it ran in"},
	} {
		f, _ := adoptRig(t)
		f.e.Config.Defaults.Worktree = ""
		tk, _ := Load(f.e, "t1")
		r := tk.Layout.Roles[tc.role]
		r.Access = tc.access
		tk.Layout.Roles[tc.role] = r
		ad := &Adoption{Seat: "worker-2", paneCwd: f.primary}
		err := tk.adoptCwd(f.e, cwdScoped, tc.role, ad)
		if tc.want == "" && (err != nil || ad.Cwd != f.primary) || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: adoptCwd = %v, cwd %q", tc.name, err, ad.Cwd)
		}
	}

	// A dry run names what it would do and changes nothing.
	f, h := adoptRig(t)
	ad, err := Adopt(ctx, f.e, AdoptOpts{ID: "t1", Pane: "main:0.0", Role: "worker", Close: true, DryRun: true})
	tk, _ := Load(f.e, "t1")
	if err != nil || ad.Seat != "worker-2" || ad.Session != adoptSID || len(h.closed) != 0 || len(tk.Dynamic) != 0 || len(h.fg) != 1 {
		t.Fatalf("dry run = %+v, %v; closed %v, dynamic %v", ad, err, h.closed, tk.Dynamic)
	}

	// Another process in the pane between the check and the close: nothing is closed or spawned.
	f.host.spawning = func(string) { t.Error("adopt spawned past a pid change") }
	h.fg[h.panes[0].Addr] = proc.Ident{PID: 4242, Start: time.Now(), Program: "fakeagent"}
	if _, err := Adopt(ctx, f.e, AdoptOpts{ID: "t1", Pane: "%1", Role: "worker", Close: true}); err == nil || !strings.Contains(err.Error(), "nothing changed") || len(h.closed) != 0 {
		t.Fatalf("adopt past a pid change = %v, closed %v", err, h.closed)
	}

	// Without --close it waits for the pane's process itself to end: a pane whose foreground went
	// to the shell, as a suspended job leaves it, still runs it, and adopt refuses once the wait is
	// up; once the Human ends it, adopt goes on.
	f, h = adoptRig(t)
	sleep, sleeps := f.e.Sys.sleep, 0
	f.e.Sys.sleep = func(d time.Duration) {
		// The first sleep parts the idle reads; the process leaves the foreground after them.
		if sleep(d); sleeps > 0 {
			h.fg[h.panes[0].Addr] = proc.Ident{PID: 77, Start: time.Now(), Program: "-zsh"}
		}
		sleeps++
	}
	if _, err := Adopt(ctx, f.e, AdoptOpts{ID: "t1", Pane: "%1", Role: "worker", Wait: time.Minute}); err == nil || !strings.Contains(err.Error(), "still runs pid 4242") {
		t.Fatalf("adopt past its wait, its process suspended = %v", err)
	}
	if tk, _ := Load(f.e, "t1"); len(tk.Dynamic) != 0 {
		t.Fatalf("adopt past its wait spawned %v", tk.Dynamic)
	}
	h.fg[h.panes[0].Addr] = h.panes[0].Fg
	_, _, err = Observe(f.e, "t1", "%1", "mine")
	noErr(t, err)
	sleeps = 0
	f.e.Sys.sleep = func(d time.Duration) {
		if sleep(d); sleeps > 0 {
			delete(h.fg, h.panes[0].Addr)
			delete(h.procs, 4242)
		}
		sleeps++
	}
	if ad, err := Adopt(ctx, f.e, AdoptOpts{ID: "t1", Pane: "%1", Role: "worker", Wait: time.Minute}); err != nil || ad.Seat != "worker-2" || len(h.closed) != 0 {
		t.Fatalf("adopt once the Human ended it = %+v, %v; closed %v", ad, err, h.closed)
	}
	tk, _ = Load(f.e, "t1")
	if names, _ := tk.ObservedNames(); len(names) != 0 {
		t.Fatalf("adopt kept observed entries %v", names)
	}

	// A resume reports where the seat's session came from.
	f.host.state["t1/worker-2"] = proc.Dead
	got, err := Start(ctx, f.e, StartOpts{ID: "t1"})
	noErr(t, err)
	i := slices.IndexFunc(got.Resumed, func(r SeatResume) bool { return r.Seat == "worker-2" })
	if i < 0 || got.Resumed[i].Outcome != "resumed" || !strings.HasPrefix(got.Resumed[i].Note, "adopted from main:0.0 at ") {
		t.Fatalf("resume of the adopted seat: %+v", got.Resumed)
	}
}
