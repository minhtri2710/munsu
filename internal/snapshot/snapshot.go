// Package snapshot builds the ls --json snapshot: ls --json has one owner, this package, and
// golden tests pin it. There is no stability promise before launch; a breaking change updates
// the goldens and every caller in the same commit.
package snapshot

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

// Snapshot is the ls --json contract.
type Snapshot struct {
	Tasks []Task `json:"tasks"`
	// Watcher is ready, starting, stale, stopped or unknown, by doctor's rule.
	Watcher string `json:"watcher"`
	// WatcherNote and WatcherStep are set by Build, with a live task and a watcher that is
	// stopped or stale; the step is the caller's In.ServiceStep. ls and the dashboard print
	// both, and ls --json carries only the step.
	WatcherNote string   `json:"-"`
	WatcherStep string   `json:"watcher_next,omitempty"`
	Capture     []string `json:"capture,omitzero"`
	// CaptureNote says why a seat that is not alive has no capture.
	CaptureNote string `json:"capture_note,omitempty"`
	// Transcript is ls --transcript's; TranscriptNote says a live seat's transcript lags.
	Transcript     []string `json:"transcript,omitempty"`
	TranscriptNote string   `json:"transcript_note,omitempty"`
	// ConfigError is why config.yaml did not load (absent when it loads); ConfigStep is the
	// caller's step, which ls prints and the JSON leaves out.
	ConfigError string `json:"config_error,omitempty"`
	ConfigStep  string `json:"-"`
}

type Task struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Layout  string `json:"layout"`
	Lead    string `json:"lead"`
	Parent  string `json:"parent,omitempty"`
	State   string `json:"state"` // live, or stopped for a tasks/.done record
	// Done: the task has a seat, none alive, unknown or unreadable, no live child task, and its
	// latest round has an outcome.
	Done    bool `json:"done"`
	Unacked int  `json:"unacked"`
	// UnackedNext is where the lead's unacked mail is, which a lead with no pane is never rung
	// for: munsu inbox <id>, or a stopped task's record lead inbox.
	UnackedNext string   `json:"unacked_next,omitempty"`
	Seats       []Seat   `json:"seats"`
	Rounds      []Round  `json:"rounds"`
	Plugins     []Plugin `json:"plugins"`
	Stopped     *Stopped `json:"stopped,omitempty"`
	// Older are the tasks/.done records of the same id stopped earlier, newest first: set, empty
	// or not, by ls <id> only.
	Older []Older `json:"older,omitzero"`
	// AllDead is set when two or more seats were asked and every one reads dead at once, as
	// when the pane server is gone; the host cannot tell the two apart. AllDeadNext is the
	// lead's step then.
	AllDead     bool   `json:"all_dead,omitempty"`
	AllDeadNext string `json:"all_dead_next,omitempty"`
	// NoticeUnacked is not in ls --json: a council's notice sits unread, and reading it makes the
	// watcher stop the task.
	NoticeUnacked bool `json:"-"`
	// Notices are not in ls --json: the line of each unacked notice in the lead's inbox, in send
	// order, read only when In.Notices asks.
	Notices []string `json:"-"`
}

// Stopped is the tasks/.done record that ls <id> shows for a task that is no longer live.
type Stopped struct {
	At      string          `json:"at"`
	Why     string          `json:"why,omitempty"`
	Outcome taskdir.Outcome `json:"outcome,omitempty"`
	Path    string          `json:"path"`
	// PendingApply are the plugins whose stop apply the record holds pending.
	PendingApply []string `json:"pending_apply,omitempty"`
}

// Older is an earlier tasks/.done record of a task id.
type Older struct {
	At   string `json:"at"`
	Path string `json:"path"`
}

// SeatState is a seat's state in the snapshot.
type SeatState string

const (
	SeatAlive      SeatState = "alive"
	SeatDead       SeatState = "dead"
	SeatUnknown    SeatState = "unknown"
	SeatUnreadable SeatState = "unreadable"
	SeatRetired    SeatState = "retired"
	SeatStarting   SeatState = "starting"
	SeatEnded      SeatState = "ended"
	// SeatStopped is every seat of a tasks/.done record.
	SeatStopped SeatState = "stopped"
)

// The plugin states the snapshot adds to plugin's: a plugin of a task whose config.yaml does
// not load, and one config.yaml no longer names.
const (
	PluginUnknown     plugin.State = "unknown"
	PluginNotInConfig plugin.State = "not in config"
)

// SeatKind is how ui shows seat state s.
func SeatKind(s SeatState) ui.Kind {
	switch s {
	case SeatAlive:
		return ui.OK
	case SeatDead:
		return ui.Failed
	case SeatUnknown, SeatUnreadable:
		return ui.Warning
	case SeatRetired, SeatStarting, SeatEnded, SeatStopped:
	}
	return ui.Unset
}

// OutcomeKind is how ui shows round outcome o.
func OutcomeKind(o taskdir.Outcome) ui.Kind {
	switch o {
	case taskdir.RoundPass:
		return ui.OK
	case taskdir.RoundFail, taskdir.RoundStalled:
		return ui.Failed
	case taskdir.RoundOpen:
		return ui.Held
	}
	return ui.Warning
}

// VerdictKind is how ui shows reader verdict v.
func VerdictKind(v taskdir.Verdict) ui.Kind {
	switch v {
	case taskdir.VerdictPass:
		return ui.OK
	case taskdir.VerdictFail:
		return ui.Failed
	case taskdir.VerdictBlocked, taskdir.VerdictAbsent:
	}
	return ui.Warning
}

// PluginKind is how ui shows plugin state s.
func PluginKind(s plugin.State) ui.Kind {
	switch s {
	case plugin.Enabled:
		return ui.OK
	case plugin.Disabled, plugin.Installed:
		return ui.Unset
	case plugin.Quarantined, plugin.Broken:
		return ui.Failed
	case PluginUnknown, PluginNotInConfig:
	}
	return ui.Warning
}

type Seat struct {
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	Harness   string    `json:"harness"`
	State     SeatState `json:"state"`
	Attention string    `json:"attention,omitempty"`
	Unacked   int       `json:"unacked"`
	Dynamic   bool      `json:"dynamic"`
	Hold      bool      `json:"hold"`
	// Tree is a seat's checkout and Branch a writer's branch; a reader and direct have no branch.
	Tree   string `json:"tree,omitempty"`
	Branch string `json:"branch,omitempty"`
	Held   int    `json:"held"` // its messages the mail cap holds
	// Exit is why the seat's process is gone, as the watcher kept it for its generation.
	Exit string `json:"exit,omitempty"`
	// DeadStep is the runnable next step for a dead or retired seat.
	DeadStep string `json:"dead_step,omitempty"`
	// EndStep is the runnable next step for a reader of an ended round, which never runs again.
	EndStep string `json:"-"`
	// The seat's own munsu status; Next is the `## Next` lines of its latest body.
	Status  string   `json:"status,omitempty"`
	Percent *int     `json:"percent,omitempty"`
	Next    []string `json:"next,omitempty"`
	// Unreadable is an unreadable seat's seat.yaml error and the fix step.
	Unreadable string `json:"unreadable,omitempty"`
	// HandinWaits are the done hooks that hold the seat's pending hand-ins.
	HandinWaits []taskdir.HandinWait `json:"handin_waits,omitempty"`
	// HandinQueued is a writer's munsu done that the watcher has not taken yet.
	HandinQueued bool `json:"handin_queued,omitempty"`
	// The dashboard's spinner and silent timer, not in ls --json: Busy is the hook state busy,
	// and a seat the watcher can call silent has been Quiet for so long out of SilentAfter.
	Busy        bool          `json:"-"`
	Revives     bool          `json:"-"` // DeadStep brings the seat back, so a message to it is read
	Quiet       time.Duration `json:"-"`
	SilentAfter time.Duration `json:"-"`
}

type Round struct {
	N       int             `json:"n"`
	Sha     string          `json:"sha"`
	Outcome taskdir.Outcome `json:"outcome"`
	Reasons []Reason        `json:"reasons"`
	// An open round's timer, not in ls --json: open for Age out of review_timeout.
	Age     time.Duration `json:"-"`
	Timeout time.Duration `json:"-"`
}

type Reason struct {
	Seat    string          `json:"seat"`
	Verdict taskdir.Verdict `json:"verdict"`
	Text    string          `json:"text"`
	Path    string          `json:"path,omitempty"`
}

type Plugin struct {
	Name   string       `json:"name"`
	State  plugin.State `json:"state"`
	Cause  string       `json:"cause,omitempty"`
	Drift  string       `json:"drift,omitempty"`
	Status string       `json:"status,omitempty"`
}

const ConfigDoesNotLoad = "config.yaml does not load"

// In is what only the caller knows: why config.yaml did not load, the step for it then, the
// step for a watcher that is stopped or stale, and whether to read each live task's Notices.
type In struct {
	CfgErr      error
	ConfigStep  string
	ServiceStep func(state string, b beat.Beat) string
	Notices     bool
}

// Build reads every live task, or one, and with seat that seat's capture. A stopped id is
// read from its newest record, its seats included.
func Build(e task.Env, in In, id, seat string) (Snapshot, error) {
	s := Snapshot{Tasks: []Task{}}
	var b beat.Beat
	s.Watcher, b = beat.Readiness(e.Home, proc.Probe, time.Now())
	ts, err := task.List(e)
	if err != nil {
		return s, err
	}
	// Whether id is live comes from ts, the list the views below are read from.
	var rec *task.Record
	if id != "" && !slices.ContainsFunc(ts, func(t *task.Task) bool { return t.ID == id }) {
		if _, err := task.Load(e, id); err != nil {
			var serr error
			if rec, serr = task.Stopped(e, id); serr != nil || rec == nil {
				return s, cmp.Or(serr, err)
			}
		}
	}
	// one keeps only the asked seat of v, whose dir is d, and reads its capture.
	one := func(v *Task, d taskdir.SeatDir, host pane.Host) error {
		i := slices.IndexFunc(v.Seats, func(sv Seat) bool { return sv.Name == seat })
		if i < 0 {
			return noSeat(id, seat)
		}
		v.Seats = v.Seats[i : i+1]
		tag, state := id+"/"+seat, v.Seats[0].State
		var kept bool
		s.Capture, kept = Screen(d, pane.SeatAddr(tag), state, host)
		switch {
		case state == SeatAlive || state == SeatUnknown || len(s.Capture) > 0:
		case state == SeatStarting:
			s.CaptureNote = fmt.Sprintf("%s is starting: munsu start has not spawned it yet, so it has no capture", tag)
		case v.Seats[0].Exit != "":
			s.CaptureNote = fmt.Sprintf("%s has no saved capture; it ran and stopped: %s", tag, v.Seats[0].Exit)
		case kept:
			s.CaptureNote = fmt.Sprintf("%s has no saved capture: its pane is still open but shows nothing", tag)
		default:
			s.CaptureNote = fmt.Sprintf("%s has no saved capture: its pane never opened, or closed before munsu read it; when a seat does not start, the munsu command that spawned it prints why, or the watcher tells its lead", tag)
		}
		return nil
	}
	var statuses []plugin.Status
	if in.CfgErr != nil {
		s.ConfigError, s.ConfigStep = esc.Strip(in.CfgErr.Error()), in.ConfigStep
	} else {
		statuses = e.Plugins.List()
	}
	parents := map[string]bool{}
	for _, t := range ts {
		if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
			parents[pid] = true
		}
	}
	for _, t := range ts {
		if id != "" && t.ID != id {
			continue
		}
		v, host := taskView(e, in, t, statuses)
		v.Done = v.Done && !parents[t.ID]
		if id != "" && seat == "" {
			old, _ := task.Records(e, id)
			v.Older = olderList(old)
		}
		if seat != "" {
			if err := one(&v, t.SeatDir(seat), host); err != nil {
				return s, err
			}
		}
		s.Tasks = append(s.Tasks, v)
	}
	if rec != nil {
		v := stoppedView(rec)
		if seat != "" {
			v.Older = nil
			if err := one(&v, rec.SeatDir(seat), nil); err != nil {
				return s, err
			}
		}
		s.Tasks = append(s.Tasks, v)
	}
	switch {
	case len(liveIDs(s.Tasks)) == 0:
	case s.Watcher == beat.WatcherStopped:
		s.WatcherNote = "no watcher runs, so hand-ins and mail wait"
	case s.Watcher == beat.WatcherStale:
		s.WatcherNote = "the watcher has not beaten for " + ui.Dur(beat.StaleAfter) + ", so hand-ins and mail wait"
	}
	if s.WatcherNote != "" {
		s.WatcherStep = in.ServiceStep(s.Watcher, b)
	}
	return s, nil
}

// liveIDs are the ids of the live tasks.
func liveIDs(ts []Task) []string {
	var ids []string
	for _, t := range ts {
		if t.State == "live" {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

func noSeat(id, seat string) error {
	return fmt.Errorf("task %s has no seat %s; list its seats with munsu ls %s", id, seat, id)
}

// olderList is rs as the older records ls shows: never nil, so an empty list still prints.
func olderList(rs []task.DoneRecord) []Older {
	out := []Older{}
	for _, r := range rs {
		out = append(out, Older{At: r.At.Format(time.RFC3339), Path: r.Dir})
	}
	return out
}

// stoppedView is a task that is no longer live, from its newest tasks/.done record: the lead's
// unacked mail, and each seat that ran, stopped, with its last status, its unacked mail and why
// it exited.
func stoppedView(r *task.Record) Task {
	v := Task{ID: r.ID, Project: r.Project, Layout: r.Layout.Name, Lead: r.Lead.String(), Parent: r.Parent, State: "stopped",
		Unacked: len(r.UnackedMail("lead")), Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{},
		Stopped: &Stopped{At: r.At.Format(time.RFC3339), Why: r.Why, Path: r.Dir, PendingApply: r.PendingApply()},
		Older:   olderList(r.Older)}
	if v.Unacked > 0 {
		v.UnackedNext = "its lead mail is in " + r.SeatDir("lead").Inbox() + "/"
	}
	v.Seats = seats(r.Task, taskdir.Dir(r.Dir), SeatStopped, func(*Seat, taskdir.SeatState, taskdir.SeatDir) {})
	rs, _ := r.Task.Dir().Rounds()
	for _, rd := range rs {
		v.Rounds = append(v.Rounds, Round{N: rd.N, Sha: rd.Sha, Outcome: rd.Outcome, Reasons: reasons(r.Task, rd.N)})
		v.Stopped.Outcome = v.Rounds[len(v.Rounds)-1].Outcome
	}
	v.Done = seatsDone(v)
	return v
}

// seatsDone is Task.Done but for its child tasks: v has a seat, none alive, unknown or
// unreadable, and its latest round has an outcome.
func seatsDone(v Task) bool {
	return len(v.Seats) > 0 && len(v.Rounds) > 0 && v.Rounds[len(v.Rounds)-1].Outcome != taskdir.RoundOpen &&
		!slices.ContainsFunc(v.Seats, func(sv Seat) bool {
			return slices.Contains([]SeatState{SeatAlive, SeatUnknown, SeatUnreadable}, sv.State)
		})
}

// seats is a row per seat of t but its lead, from the seat dirs under dir: none for a seat dir
// not written yet, an unreadable row for a seat.yaml that does not read, else what a live and a
// stopped seat share, in state, which more completes.
func seats(t *task.Task, dir taskdir.Dir, state SeatState, more func(sv *Seat, ss taskdir.SeatState, sd taskdir.SeatDir)) []Seat {
	out := []Seat{}
	for _, name := range dir.SeatNames() {
		sd := t.SeatDir(name)
		ss := sd.Read()
		if ss.SeatErr != nil {
			if !errors.Is(ss.SeatErr, fs.ErrNotExist) {
				out = append(out, unreadable(t.ID, name, sd, ss.SeatErr))
			}
			continue
		}
		st := ss.Seat
		sv := Seat{Name: name, Role: st.Role, Harness: st.Harness, State: state,
			Unacked: len(t.UnackedMail(name)), Exit: t.SeatDir(name).ExitWhy(st.Gen)}
		_, sv.Dynamic = t.Dynamic[name]
		sv.Status, sv.Percent = ss.Status.Text, ss.Status.Percent
		more(&sv, ss, sd)
		out = append(out, sv)
	}
	return out
}

// unreadable is the row of seat id/name, whose seat.yaml in d exists but does not read.
func unreadable(id, name string, d taskdir.SeatDir, err error) Seat {
	return Seat{Name: name, State: SeatUnreadable,
		Unreadable: esc.Strip(fmt.Sprintf("seat.yaml of %s/%s: %s; fix or remove %s", id, name, esc.OneLine(err.Error()), d.SeatYAML()))}
}

func taskView(e task.Env, in In, t *task.Task, statuses []plugin.Status) (Task, pane.Host) {
	dir := taskdir.Dir(e.Home.Tasks(t.ID))
	mail := t.UnackedMail("lead")
	v := Task{ID: t.ID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead.String(), Parent: t.Parent, State: "live", NoticeUnacked: t.CouncilNoticeUnacked(e),
		Unacked: len(mail), Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{}}
	if in.Notices {
		v.Notices = t.LeadNotices(mail)
	}
	if v.Unacked > 0 {
		v.UnackedNext = "munsu inbox " + t.ID
	}
	// From inside a seat Host refuses, so a seat with a pane reads unknown.
	inSeat := e.Seat != ""
	host, herr := e.Host(t.Host)
	asked := map[string]bool{}
	v.Seats = seats(t, dir, SeatDead, func(sv *Seat, ss taskdir.SeatState, sd taskdir.SeatDir) {
		st := ss.Seat
		sv.Attention, sv.Tree, sv.Branch = st.Attention, esc.Strip(st.Tree.Path), esc.Strip(st.Branch)
		sv.Hold, sv.Held = ss.Hold, ss.Held
		sv.Next = task.NextLines(task.LatestBody(sd))
		sv.HandinWaits = t.HandinWaits(sv.Name)
		sv.HandinQueued = ss.Done && t.Layout.Roles[st.Role].Access != "read"
		switch {
		case st.Retired:
			sv.State = SeatRetired
		case ss.IdentErr != nil:
			if task.Spawning(e.Home, t.ID) {
				sv.State = SeatStarting
			}
		case herr != nil:
			sv.State = SeatUnknown
		default:
			sv.State = map[proc.State]SeatState{proc.Alive: SeatAlive, proc.Dead: SeatDead, proc.Unknown: SeatUnknown}[host.Alive(pane.SeatAddr(t.ID+"/"+sv.Name), ss.Ident)]
			asked[sv.Name] = true
		}
		// The watcher's silent rule: a seat with access that is not idle and whose capture,
		// saved to last.txt on each change outside its adapter's quiet_ignore lines, has not
		// changed for silent_after. The watcher skips a seat with attention, a reader that is
		// done, and a seat whose turn failed, which gets failed instead.
		bz := harness.ParseBusy(ss.Busy, st.Gen)
		sv.Busy = bz == harness.Working
		access := t.Layout.Roles[st.Role].Access
		skipped := st.Attention != "" || access == "read" && t.ReaderDone(sv.Name) || harness.Failed(ss.Busy, st.Gen)
		if ss.LastErr == nil && sv.State == SeatAlive && bz != harness.Idle && access != "none" && !skipped {
			sv.Quiet, sv.SilentAfter = time.Since(ss.Last).Truncate(time.Second), t.Layout.Watch.SilentAfter
		}
		if (sv.State == SeatDead || inSeat && sv.State == SeatUnknown) && t.ReaderEnded(sv.Name) {
			sv.State = SeatEnded
			sv.EndStep, _ = e.DeadStep(t, sv.Name)
		}
		if sv.State == SeatDead || sv.State == SeatRetired {
			sv.DeadStep, sv.Revives = e.DeadStep(t, sv.Name)
		}
	})
	// The host cannot tell a lost pane server from seats that all exited, so every seat asked
	// reading dead at once is what it reports.
	var dead []string
	for _, sv := range v.Seats {
		if asked[sv.Name] && sv.State != SeatEnded && sv.State != SeatRetired {
			if sv.State != SeatDead {
				dead = nil
				break
			}
			dead = append(dead, sv.Name)
		}
	}
	if len(dead) >= 2 {
		v.AllDead, v.AllDeadNext = true, t.AllDeadStep(dead)
	}
	rs, _ := t.Dir().Rounds()
	for _, r := range rs {
		rv := Round{N: r.N, Sha: r.Sha, Outcome: r.Outcome, Reasons: []Reason{}}
		if at, err := dir.RoundOpened(); err == nil && r.Outcome == taskdir.RoundOpen {
			rv.Age, rv.Timeout = time.Since(at).Truncate(time.Second), t.Layout.Watch.ReviewTimeout
		}
		rv.Reasons = reasons(t, r.N)
		v.Rounds = append(v.Rounds, rv)
	}
	v.Done = seatsDone(v)
	if in.CfgErr != nil {
		for _, n := range slices.Sorted(slices.Values(t.Plugins)) {
			b, _ := store.ReadNoFollow(dir.Status(n), 1<<10)
			v.Plugins = append(v.Plugins, Plugin{Name: n, State: PluginUnknown, Cause: ConfigDoesNotLoad, Status: strings.TrimSpace(esc.Strip(string(b)))})
		}
		return v, host
	}
	active := e.Plugins.Active(t.Project)
	for _, n := range slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(t.Plugins), active...)))) {
		pv := Plugin{Name: n, State: PluginNotInConfig}
		for _, st := range statuses {
			if st.Name == n && st.State != plugin.Installed && st.State != plugin.Broken && (st.Project == "" || st.Project == t.Project) {
				pv.State, pv.Cause = st.State, st.Cause
			}
		}
		switch {
		case !slices.Contains(t.Plugins, n):
			pv.Drift = "enabled after start"
		case !slices.Contains(active, n):
			pv.Drift = "not active now; the snapshot still runs it"
		}
		b, _ := store.ReadNoFollow(dir.Status(n), 1<<10)
		pv.Status = strings.TrimSpace(esc.Strip(string(b)))
		v.Plugins = append(v.Plugins, pv)
	}
	return v, host
}

// reasons are the verdicts of round n's readers of t, live or a stopped record.
func reasons(t *task.Task, n int) []Reason {
	out := []Reason{}
	for _, rd := range t.Readers(n) {
		m, _ := t.SeatDir(rd).ReadMark()
		if m.Verdict == "" {
			continue
		}
		rsn := Reason{Seat: rd, Verdict: m.Verdict, Text: m.Rest}
		if rsn.Verdict != taskdir.VerdictAbsent && m.Rest != "" {
			rsn.Path = t.SeatDir(rd).Body(m.Rest)
			body, _ := store.ReadNoFollow(rsn.Path, taskdir.MaxBody)
			rsn.Text = reason(esc.Strip(string(body)))
		}
		out = append(out, rsn)
	}
	return out
}

// reason is a verdict body's first line that is neither blank nor a heading, its Remember
// sections left out.
func reason(body string) string {
	for _, l := range strings.Split(task.Without(body, "Remember"), "\n") {
		l = strings.TrimSpace(l)
		if h := strings.TrimLeft(l, "#"); l != "" && (h == l || h != "" && h[0] != ' ') {
			return l
		}
	}
	return ""
}

// Screen reads the pane at at while its seat is alive, else the last.txt saved in its seat dir,
// else the pane a dead seat left open, which the watcher has yet to save; stripped of control
// bytes, and empty when nothing is shown. kept reports that a dead seat's open pane was read. The
// seat's ident in d picks its pane.
func Screen(d taskdir.SeatDir, at pane.Addr, state SeatState, host pane.Host) (lines []string, kept bool) {
	var id proc.Ident
	if host != nil {
		id, _ = d.ReadIdent()
	}
	if state == SeatAlive {
		s, _ := host.Read(at, id, 200)
		lines = s.Lines
	}
	if lines == nil {
		b, _ := store.ReadNoFollow(d.Last(), 1<<20)
		if saved := strings.TrimRight(string(b), "\n"); saved != "" {
			lines = strings.Split(saved, "\n")
		}
	}
	if lines == nil && state == SeatDead && host != nil {
		s, err := host.Read(at, id, 200)
		lines, kept = s.Lines, err == nil
	}
	if !shown(lines) {
		return []string{}, kept
	}
	lines = slices.Clone(lines)
	for i := range lines {
		lines[i] = esc.Strip(lines[i])
	}
	return lines, kept
}

// shown reports whether a screen has a line that is not blank.
func shown(lines []string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.TrimSpace(l) != "" })
}
