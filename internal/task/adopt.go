package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// AdoptOpts is munsu adopt: the pane, of the Human's tmux server, whose conversation a seat of
// task ID takes over, either a new seat of Role, spawned as munsu spawn spawns one, or the seat
// Seat, restarted as munsu restart restarts one. Session names the conversation; for claude it is
// read from the pane's process when empty. Close closes the pane once its process is still the
// one checked; without it adopt waits up to Wait for the Human to end it.
type AdoptOpts struct {
	ID, Pane, Role, Seat, Session string
	Close, DryRun                 bool
	Wait                          time.Duration
}

// Adoption is what munsu adopt found and did: the seat, the harness and the session it resumes,
// the dir it runs in, and the pane it took them from.
type Adoption struct {
	Seat, Harness, Session, Cwd string
	Pane                        string
	Where                       string
	Fg                          proc.Ident
	Closes                      bool
	At                          time.Time
	paneCwd                     string
}

func (ad *Adoption) provenance() *taskdir.Adopted { return &taskdir.Adopted{Pane: ad.Where, At: ad.At} }

// Adopt takes over the conversation an agent pane munsu did not launch runs, through spawn's or
// restart's own path: the seat resumes its session in its own tree, as any seat does.
func Adopt(ctx context.Context, e Env, o AdoptOpts) (*Adoption, error) {
	if e.Seat != "" {
		return nil, &refusal.Refusal{Why: "only the lead adopts a pane", Step: Step(e.Up(), "ask %s")}
	}
	if err := ValidateID(o.ID); err != nil {
		return nil, err
	}
	if (o.Role == "") == (o.Seat == "") {
		return nil, &refusal.Refusal{Why: "adopt takes one of --role and --seat", Step: "pass --role <role> for a new seat, or --seat <seat> to take over that seat"}
	}
	// One claim at a time: no other adoption or observe takes this pane between the checks.
	if !o.DryRun {
		fl, err := e.lockForeign()
		if err != nil {
			return nil, err
		}
		defer store.Unflock(fl)
	}
	// The checks run under the task's flock twice: before the idle reads and the pane's end,
	// which take seconds and hold no lock, and again as the seat is spawned.
	var f Found
	var a *harness.Adapter
	ad, err := e.underTask(o.ID, func(t *Task) (*Adoption, error) {
		var err error
		if f, err = t.adoptPane(e, o.Pane); err != nil {
			return nil, err
		}
		ad, ha, err := e.adoptCheck(t, o, f)
		a = ha
		return ad, err
	})
	if err != nil {
		return nil, err
	}
	if err := e.adoptIdle(a, f); err != nil {
		return nil, err
	}
	if o.DryRun {
		return ad, nil
	}
	// The idle reads held no lock: what refuses the seat now refuses it before the pane ends.
	if _, err := e.underTask(o.ID, func(t *Task) (*Adoption, error) {
		ad, _, err := e.adoptCheck(t, o, f)
		return ad, err
	}); err != nil {
		return nil, fmt.Errorf("%w; pane %s is left as it was", err, f.ID)
	}
	if err := e.endPane(f, o, ad.Session); err != nil {
		return nil, err
	}
	// The process is gone, and claude's record of its session with it: the second check takes
	// the session the first found. A failure from here leaves the conversation on disk.
	at := ad.At
	o.Session = ad.Session
	ad, err = e.underTask(o.ID, func(t *Task) (*Adoption, error) {
		ad, a, err := e.adoptCheck(t, o, f)
		if err != nil {
			return nil, err
		}
		ad.At = at
		if o.Role != "" {
			host, err := e.PaneHost(t, true)
			if err != nil {
				return ad, err
			}
			release, err := t.markSpawning(ad.Seat)
			if err != nil {
				return ad, err
			}
			defer release()
			if err := t.dir.Mkdir(string(t.SeatDir(ad.Seat))); err != nil {
				return ad, err
			}
			if err := t.dir.Remove(t.SeatDir(ad.Seat).Brief()); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return ad, err
			}
			if _, err := t.addSeat(ctx, e, host, ad.Seat, 1, &taskdir.Seat{Role: o.Role, Harness: a.Name, Session: ad.Session, Ran: true, Adopted: ad.provenance()}); err != nil {
				return ad, err
			}
		} else if err := t.restart(ctx, e, ad.Seat, false, a.Name, ad, nil, nil); err != nil {
			return ad, err
		}
		t.dropObserved(f)
		return ad, nil
	})
	if err != nil {
		return ad, fmt.Errorf("%w; pane %s is closed, and its conversation %s stays on disk for munsu adopt --session %[3]s or a seat's restart", err, f.ID, o.Session)
	}
	store.WakeWatch(e.Home)
	return ad, nil
}

// underTask runs fn on task id under its flock.
func (e Env) underTask(id string, fn func(*Task) (*Adoption, error)) (*Adoption, error) {
	lk, err := lockFor(e, id, "", "")
	if err != nil {
		return nil, stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return nil, err
	}
	return fn(t)
}

// adoptCheck refuses o on t for pane f, or names the seat it would spawn and how.
func (e Env) adoptCheck(t *Task, o AdoptOpts, f Found) (*Adoption, *harness.Adapter, error) {
	a, err := harness.Load(f.Adapter, e.Home.Harnesses())
	if err != nil {
		return nil, nil, err
	}
	role := o.Role
	if o.Seat != "" {
		if role, _, err = t.role(o.Seat); err != nil {
			return nil, nil, err
		}
	}
	r, ok := t.Layout.Roles[role]
	switch {
	case ok && r.Access == layout.AccessRead:
		return nil, nil, &refusal.Refusal{Why: "role " + role + " reads a round, whose readers start fresh", Step: "open a round with munsu review " + t.ID}
	case ok && r.Headless:
		return nil, nil, &refusal.Refusal{Why: "role " + role + " runs headless, a turn at a time with no pane to resume in", Step: "adopt into a pane role"}
	case ok && !slices.Contains(r.Harness, a.Name):
		return nil, nil, &refusal.Refusal{Why: fmt.Sprintf("role %s runs %v, not %s, the harness of pane %s", role, []string(r.Harness), a.Name, f.ID), Step: "adopt into a role that runs " + a.Name}
	}
	ad := &Adoption{Harness: a.Name, Pane: f.Addr.String(), Where: f.Where, Fg: f.Fg, Closes: o.Close, At: e.Sys.now().UTC().Truncate(time.Second), paneCwd: f.Cwd}
	if err := t.adoptSession(e, a, f, o.Session, ad); err != nil {
		return nil, nil, err
	}
	if o.Role != "" {
		ad.Seat, _, _, err = t.spawnPlan(e, role, taskdir.Lead, "munsu adopt "+o.Pane+" --task "+t.ID+" --role "+role)
	} else {
		ad.Seat = o.Seat
		err = t.adoptSeat(e, o.Seat)
		if err == nil {
			err = t.admit(e, []string{o.Seat}, "pane is not adopted", nil)
		}
	}
	if err == nil {
		err = t.adoptVerified(e, a, role)
	}
	if err == nil {
		err = t.adoptCwd(e, a, role, ad)
	}
	if err != nil {
		return nil, nil, err
	}
	return ad, a, nil
}

// adoptPane is pane p of the Human's tmux server as discover lists it, an agent pane that is no
// seat's or lead's.
func (t *Task) adoptPane(e Env, p string) (Found, error) {
	fs, err := e.panes()
	if err != nil {
		return Found{}, err
	}
	i := slices.IndexFunc(fs, func(f Found) bool { return f.ID == p || f.Where == p || f.Addr.String() == p })
	if i < 0 {
		return Found{}, &refusal.Refusal{Why: fmt.Sprintf("no live pane %s on your tmux server", p), Step: "list the agent panes with munsu discover"}
	}
	f := fs[i]
	switch {
	case f.Seat:
		return f, &refusal.Refusal{Why: "pane " + f.ID + " is a munsu seat's", Step: "restart it with munsu restart <id>/<seat>"}
	case !f.Lead.IsZero():
		return f, &refusal.Refusal{Why: "pane " + f.ID + " is a munsu lead's", Step: "adopt an agent pane munsu did not launch"}
	case f.Adapter == "":
		return f, &refusal.Refusal{Why: fmt.Sprintf("pane %s runs %s, which no harness adapter runs", f.ID, firstWord(f.Fg.Program)), Step: "adopt an agent pane; munsu discover lists them"}
	case f.Owner != "" && !strings.HasPrefix(f.Owner, t.ID+"/"):
		return f, &refusal.Refusal{Why: "pane " + f.ID + " is observed by " + f.Owner, Step: "adopt it into that task, or drop it there with munsu observe --off " + f.Owner}
	}
	return f, nil
}

// adoptSession fills ad's session: given, or read from the pane's process, and held by a file.
func (t *Task) adoptSession(e Env, a *harness.Adapter, f Found, sid string, ad *Adoption) error {
	if !a.Resumes() {
		return &refusal.Refusal{Why: "harness " + a.Name + " has no session_resume, so no seat takes its conversation over", Step: "start a seat fresh with munsu spawn or munsu restart --fresh"}
	}
	ss, ok := harness.SessionsOf(a)
	if !ok {
		return &refusal.Refusal{Why: "harness " + a.Name + " names no session_store, so munsu cannot find the conversation a pane runs", Step: "start a seat fresh with munsu spawn or munsu restart --fresh"}
	}
	home := e.getenv("HOME")
	if sid == "" {
		var err error
		if sid, err = ss.Running(home, f.Fg); err != nil {
			return &refusal.Refusal{Why: fmt.Sprintf("the session pane %s runs is unknown: %v", f.ID, err), Step: "name it with --session <id>"}
		}
	}
	if _, err := ss.File(home, f.Cwd, sid); err != nil {
		return &refusal.Refusal{Why: fmt.Sprintf("session %s of pane %s: %v", sid, f.ID, err), Step: "a conversation with no turn yet has nothing to take over; check the id given to --session"}
	}
	ad.Session = sid
	return nil
}

// adoptSeat refuses seat name while it is live: a process or a launch of its generation.
func (t *Task) adoptSeat(e Env, name string) error {
	if err := t.restartable(name); err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	live := s.Launch != nil && s.Launch.Gen == s.Gen
	id, err := t.ident(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return refusal.Lead("seat "+t.tag(name)+": ", err, "nothing changed")
	}
	if err == nil && !live {
		host, herr := e.PaneHost(t, t.InPane(name))
		if herr != nil {
			return herr
		}
		live = t.SeatAlive(e, host, name, id) != proc.Dead
	}
	if live {
		step := fmt.Sprintf("retire it with munsu stop %s --seat %s, or wait for it to end, then adopt again", t.ID, name)
		if _, r, _ := t.role(name); r.HandIn {
			step = fmt.Sprintf("end it in its pane (munsu attach %s/%s, then exit its harness), or wait for it to end, then adopt again", t.ID, name)
		}
		return &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s is live, and adopt never drops a seat's own conversation", t.ID, name), Step: step}
	}
	return nil
}

// adoptVerified refuses a harness with no live pass for role, as start refuses one.
func (t *Task) adoptVerified(e Env, a *harness.Adapter, role string) error {
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return err
	}
	ver, err := a.Version()
	if err != nil {
		return refusal.Lead("harness "+a.Name+": ", err, "")
	}
	warn, fail := a.Check(v, ver, t.passKey(e, a, role), VerifyCmd(a.Name, t.Layout.Name, t.Project, false))
	if fail != nil {
		return &refusal.Refusal{Why: "harness " + a.Name + ": " + fail.Note, Step: fail.Next(), Cause: fail}
	}
	if warn != nil {
		e.warn(warn.Error())
	}
	return nil
}

// adoptCwd fills the dir ad's seat runs in: a writer's tree, by the provider its seat records or
// its role's default, the primary for a direct one, or a seat's own dir for a role with no tree. A
// harness that resumes only in the session's own dir takes over a conversation only as a writer
// in the primary of a direct project that is that dir.
func (t *Task) adoptCwd(e Env, a *harness.Adapter, role string, ad *Adoption) error {
	ss, _ := harness.SessionsOf(a)
	prov := t.defaultProvider(e, role)
	if st, err := t.seat(ad.Seat); err == nil && st.Provider != "" {
		prov = st.Provider
	}
	write := t.Layout.Roles[role].Access == layout.AccessWrite
	direct := write && worktree.CapsOf(prov).InPrimary
	primary := e.Config.Projects[t.Project].Path
	switch {
	case direct:
		ad.Cwd = primary
	case write:
		ad.Cwd = "its own " + prov + " tree"
	default:
		ad.Cwd = "its seat's own dir"
	}
	if !ss.CwdScoped {
		return nil
	}
	if !direct || !sameDir(primary, ad.cwdOf()) {
		return &refusal.Refusal{Why: fmt.Sprintf("harness %s resumes a session only in the dir it ran in, %s, and this seat would run in %s", a.Name, ad.cwdOf(), ad.Cwd),
			Step: "adopt it into a task of a direct project whose primary is that dir"}
	}
	return nil
}

// cwdOf is the dir the adopted pane's process ran in, as its pane reports it.
func (ad *Adoption) cwdOf() string { return ad.paneCwd }

// sameDir is a and b naming one dir, through any link.
func sameDir(a, b string) bool {
	ra, aerr := filepath.EvalSymlinks(a)
	rb, berr := filepath.EvalSymlinks(b)
	return aerr == nil && berr == nil && ra == rb
}

// adoptIdle refuses a pane that is not idle by screen, on two reads adoptGap apart, each followed
// by a read that its foreground is still the process checked: no attention marker, and its
// composer proven empty where the adapter can prove it, else no busy marker and its ready marker.
// A draft or a screen of another program is not idle.
func (e Env) adoptIdle(a *harness.Adapter, f Found) error {
	h, err := e.Host(pane.Tmux)
	if err != nil {
		return err
	}
	for i := range 2 {
		if i > 0 {
			e.Sys.sleep(e.Sys.adoptGap)
		}
		sc, err := h.Read(f.Addr, f.Fg, 0)
		if err != nil {
			return err
		}
		if err := e.stillFg(h, f); err != nil {
			return err
		}
		shown := sc.Shown()
		if code, ok := a.Attention(shown, harness.Window{}); ok {
			return &refusal.Refusal{Why: fmt.Sprintf("pane %s shows %s", f.ID, code), Step: "answer it in the pane, then adopt again"}
		}
		idle := !harness.ShowsAny(shown, a.Composer.Busy) && (len(a.ReadyMarkers) == 0 || a.Ready(shown))
		if len(a.Composer.HerdrEmpty) > 0 {
			idle = a.EmptyComposer(shown)
		}
		if !idle {
			return &refusal.Refusal{Why: "pane " + f.ID + " is mid-turn or holds a draft", Step: "wait for its turn to end and clear its prompt, then adopt again"}
		}
	}
	return nil
}

// stillFg refuses pane f once its foreground is not the process checked.
func (e Env) stillFg(h pane.Host, f Found) error {
	fg := h.Can().Foreground
	if fg == nil {
		return &refusal.Refusal{Why: "pane host tmux cannot read a pane's foreground process; nothing changed", Step: "check tmux"}
	}
	got, err := fg(f.Addr)
	if err == nil && got.PID == f.Fg.PID && got.SameStart(f.Fg) {
		return nil
	}
	return &refusal.Refusal{Why: "pane " + f.ID + " runs another process than the one adopt checked; nothing changed", Step: "list it again with munsu discover"}
}

// endPane ends the adopted pane's process: closes its pane with --close, after reading it still
// runs the process checked, or waits up to o.Wait for the Human to end it. Either way it returns
// only once that process itself is gone: a closed pane or another foreground, as a suspended job
// leaves, proves nothing of it, and a second process on session sid would write one conversation
// twice.
func (e Env) endPane(f Found, o AdoptOpts, sid string) error {
	h, err := e.Host(pane.Tmux)
	if err != nil {
		return err
	}
	wait, tick := o.Wait, panePoll
	if o.Close {
		closePane := h.Can().Close
		if closePane == nil {
			return &refusal.Refusal{Why: "pane host tmux cannot close a foreign pane; nothing changed", Step: "end it in its pane (/exit), then adopt without --close"}
		}
		if err := closePane(f.Addr, f.Fg); errors.Is(err, pane.ErrMismatch) {
			return &refusal.Refusal{Why: "pane " + f.ID + " runs another process than the one adopt checked; nothing changed", Step: "list it again with munsu discover"}
		} else if err != nil && !errors.Is(err, pane.ErrGone) {
			return err
		}
		wait, tick = e.Sys.hangupWait, hangupTick
	}
	err = e.Sys.waitFor(wait, tick, func() (bool, error) {
		got, err := e.Sys.probe(f.Fg.PID)
		if errors.Is(err, proc.ErrNoProcess) {
			return true, nil
		}
		return err == nil && (!got.SameStart(f.Fg) || got.Defunct), err
	})
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, errNotWithin):
		return refusal.Lead(fmt.Sprintf("pid %d of pane %s: ", f.Fg.PID, f.ID), err, "nothing spawned")
	case o.Close:
		return &refusal.Refusal{Why: fmt.Sprintf("pane %s is closed, and its pid %d still runs %s after; nothing spawned", f.ID, f.Fg.PID, wait),
			Step: fmt.Sprintf("end it with kill %d, then adopt its conversation with munsu adopt --session %s", f.Fg.PID, sid)}
	}
	return &refusal.Refusal{Why: fmt.Sprintf("pane %s still runs pid %d after %s; nothing changed", f.ID, f.Fg.PID, wait),
		Step: "end it in its pane (/exit), then adopt again, or pass --close"}
}

// dropObserved removes the observed entries of t that watched f's process.
func (t *Task) dropObserved(f Found) {
	names, _ := t.ObservedNames()
	for _, n := range names {
		if o, err := t.Observed(n); err == nil && o.Pane == f.Addr {
			t.dir.Remove(t.dir.ObservedYAML(n))
		}
	}
}
