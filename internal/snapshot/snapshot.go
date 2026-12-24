// Package snapshot builds the ls --json snapshot: ls --json has one owner, this package, and
// golden tests pin it. There is no stability promise before launch; a breaking change updates
// the goldens and every caller in the same commit.
package snapshot

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

type Snapshot struct {
	Tasks []Task `json:"tasks"`
	// StoppedMail is each tasks/.done record that holds unacked lead mail, of any age and whether
	// or not its id is live again; only a snapshot of no id has it.
	StoppedMail []task.Gone `json:"stopped_mail,omitempty"`
	// Skipped is the tasks/ dirs whose task does not load, which Tasks leaves out, and a
	// tasks/.done StoppedMail cannot read; only a snapshot of no id has it.
	Skipped []Skipped `json:"skipped,omitempty"`
	// Stuck is the queued tasks and schedules that need the Human before they start; only the
	// CLI's ls of no id has it.
	Stuck []task.Finding `json:"stuck,omitempty"`
	// Watcher is ready, starting, stale, stopped or unknown, by doctor's rule.
	Watcher        string   `json:"watcher"`
	WatcherNote    string   `json:"-"`
	WatcherStep    string   `json:"watcher_next,omitempty"`
	Capture        []string `json:"capture,omitzero"`
	CaptureNote    string   `json:"capture_note,omitempty"`
	Transcript     []string `json:"transcript,omitempty"`
	TranscriptNote string   `json:"transcript_note,omitempty"`
	// Activity is what In.Feed read of a headless seat's runs, as harness.Activity shows them;
	// ActivityNote says what it cannot show.
	Activity     []string `json:"activity,omitempty"`
	ActivityNote string   `json:"activity_note,omitempty"`
	ConfigError  string   `json:"config_error,omitempty"`
	ConfigStep   string   `json:"-"`
}

// Skipped is a tasks/ dir munsu skips, why, and the step.
type Skipped struct {
	Dir  string `json:"dir"`
	Why  string `json:"why"`
	Next string `json:"next"`
}

// Line is the one line that names the dir.
func (k Skipped) Line() string {
	return "munsu skips " + ui.Tilde(k.Dir) + ": " + k.Why + "; " + k.Next
}

type Task struct {
	ID      string `json:"id"`
	UUID    string `json:"uuid,omitempty"`
	Project string `json:"project"`
	Layout  string `json:"layout"`
	Lead    string `json:"lead"`
	Parent  string `json:"parent,omitempty"`
	// Children is the ids of the live tasks whose parent is a seat of this one.
	Children []string `json:"children,omitempty"`
	State    string   `json:"state"` // live, or stopped for a tasks/.done record
	Done     bool     `json:"done"`
	Unacked  int      `json:"unacked"`
	// Newest is the file name of the newest unacked message to the lead of a live task.
	Newest string `json:"-"`
	// UnackedNext is where the lead's unacked mail is, which a lead with no pane is never rung
	// for: munsu inbox <id>, or a stopped task's record lead inbox.
	UnackedNext string `json:"unacked_next,omitempty"`
	// InboxError is why the lead's inbox cannot be read, which may hold more than Unacked.
	InboxError string `json:"inbox_error,omitempty"`
	// Queued counts the messages sent but not yet routed to an inbox, which a stopped or stale
	// watcher leaves in the outboxes; the seats' unacked counts leave them out.
	Queued int `json:"queued,omitempty"`
	// Exchanges are the task's open exchanges, oldest first.
	Exchanges []Exchange `json:"exchanges,omitempty"`
	// ExchangesUnreadable is why its exchanges cannot be read.
	ExchangesUnreadable string `json:"exchanges_unreadable,omitempty"`
	// Usage sums what the seats' headless runs spent.
	Usage *taskdir.Usage `json:"usage,omitempty"`
	Seats []Seat         `json:"seats"`
	// Observed are the panes munsu reads and did not launch; ObservedUnreadable is why they
	// cannot be read.
	Observed           []Observed `json:"observed,omitempty"`
	ObservedUnreadable string     `json:"observed_unreadable,omitempty"`
	Rounds             []Round    `json:"rounds"`
	// Unreviewed is the sha of the latest hand-in of a review_on_demand task when no round
	// reviews it: handed in, not PASS; UnreviewedUnreadable is why that cannot be read.
	Unreviewed           string `json:"unreviewed,omitempty"`
	UnreviewedUnreadable string `json:"unreviewed_unreadable,omitempty"`
	// RoundsUnreadable is why the round file cannot be read, which leaves Rounds empty.
	RoundsUnreadable string `json:"rounds_unreadable,omitempty"`
	// SeatsUnreadable is why the seats dir cannot be read, which leaves Seats empty.
	SeatsUnreadable string            `json:"seats_unreadable,omitempty"`
	Plugins         []Plugin          `json:"plugins"`
	Stopped         *Stopped          `json:"stopped,omitempty"`
	Older           []Older           `json:"older,omitzero"`
	Delivery        map[string]string `json:"delivery,omitempty"`
	// AllDead is set when two or more seats were asked and every one reads dead at once, as
	// when the pane server is gone; the host cannot tell the two apart. AllDeadNext is the
	// lead's step then.
	AllDead     bool   `json:"all_dead,omitempty"`
	AllDeadNext string `json:"all_dead_next,omitempty"`
	// NoticeUnacked: a council's notice sits unread, and reading it makes the watcher stop the
	// task.
	NoticeUnacked bool     `json:"-"`
	Notices       []string `json:"-"`
	// Run is the task this view was read from, live or its record, so a reader of more of its
	// state reads the same run.
	Run *task.Task `json:"-"`
}

// Exchange is an open exchange: who asked whom, by when, and the seats whose legs are open.
// munsu exchange trace shows its question and replies.
type Exchange struct {
	ID       string         `json:"id"`
	From     string         `json:"from"`
	Return   taskdir.Return `json:"return"`
	Subject  string         `json:"subject"`
	Deadline time.Time      `json:"deadline,omitzero"`
	Legs     int            `json:"legs"`
	Pending  []string       `json:"pending"`
}

// exchanges are dir's open exchanges, and why they cannot be read.
func exchanges(dir taskdir.Dir) ([]Exchange, string) {
	ids, err := dir.ExchangeIDs(false)
	var xs []task.ExchangeTrace
	if err == nil {
		xs, err = task.Traces(dir, ids)
	}
	var out []Exchange
	for _, x := range xs {
		out = append(out, Exchange{ID: x.ID, From: x.From, Return: x.Return, Subject: esc.OneLine(taskdir.Exchange{Text: x.Text}.Subject()),
			Deadline: x.Deadline, Legs: len(x.Legs), Pending: append([]string{}, x.Pending()...)})
	}
	if err != nil {
		return out, esc.Strip(fmt.Sprintf("exchanges in %s: %s", dir.Exchanges(), esc.OneLine(err.Error())))
	}
	return out, ""
}

type Stopped struct {
	At           string          `json:"at"`
	Why          string          `json:"why,omitempty"`
	Outcome      taskdir.Outcome `json:"outcome,omitempty"`
	Path         string          `json:"path"`
	PendingApply []string        `json:"pending_apply,omitempty"`
}

type Older struct {
	At   string `json:"at"`
	Path string `json:"path"`
}

type SeatState string

const (
	SeatAlive      SeatState = "alive"
	SeatDead       SeatState = "dead"
	SeatUnknown    SeatState = "unknown"
	SeatUnreadable SeatState = "unreadable"
	SeatRetired    SeatState = "retired"
	SeatStarting   SeatState = "starting"
	SeatEnded      SeatState = "ended"
	SeatStopped    SeatState = "stopped"
)

// The plugin states the snapshot adds to plugin's: a plugin of a task whose config.yaml does
// not load, and one config.yaml no longer names.
const (
	PluginUnknown     plugin.State = "unknown"
	PluginNotInConfig plugin.State = "not in config"
)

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
	// InboxError is why the seat's inbox cannot be read, which may hold more than Unacked.
	InboxError string `json:"inbox_error,omitempty"`
	Dynamic    bool   `json:"dynamic"`
	Hold       bool   `json:"hold"`
	// Tree is a seat's checkout and Branch a writer's branch; a reader and direct have no branch.
	Tree   string `json:"tree,omitempty"`
	Branch string `json:"branch,omitempty"`
	Held   int    `json:"held"` // its messages the mail cap holds
	Exit   string `json:"exit,omitempty"`
	// ExitUnreadable is why the seat's kept exit reason cannot be read, which leaves Exit empty.
	ExitUnreadable string               `json:"exit_unreadable,omitempty"`
	DeadStep       string               `json:"dead_step,omitempty"`
	EndStep        string               `json:"-"`
	Status         string               `json:"status,omitempty"`
	Percent        *int                 `json:"percent,omitempty"`
	Next           []string             `json:"next,omitempty"`
	Unreadable     string               `json:"unreadable,omitempty"`
	HandinWaits    []taskdir.HandinWait `json:"handin_waits,omitempty"`
	// HandinWaitsUnreadable is why the seat's hand-ins or their waits cannot be read, which may
	// leave HandinWaits short.
	HandinWaitsUnreadable string `json:"handin_waits_unreadable,omitempty"`
	HandinQueued          bool   `json:"handin_queued,omitempty"`
	// NextUnreadable is why the seat's latest body cannot be read, which leaves Next empty.
	NextUnreadable string `json:"next_unreadable,omitempty"`
	// Usage is what a headless seat's runs spent, as taskdir.Seat.Spent reads it.
	Usage *taskdir.Usage `json:"usage,omitempty"`
	// Gen is the seat's generation, and Turn what its harness last reported of it: one of the Turn
	// constants, "" for nothing.
	Gen  int    `json:"-"`
	Turn string `json:"-"`
	// Busy: the seat is alive and its hook state reads busy.
	Busy bool `json:"-"`
	// Revives: DeadStep brings the seat back, so a message to it is read.
	Revives     bool          `json:"-"`
	Quiet       time.Duration `json:"-"`
	SilentAfter time.Duration `json:"-"`
}

// What a harness reports of a seat's turn. TurnDone is a turn that ended: a harness that reports
// no turn's start leaves it through the next one.
const (
	TurnBusy   = "busy"
	TurnInput  = "input"
	TurnIdle   = "idle"
	TurnDone   = "done"
	TurnFailed = "failed"
)

func turnOf(h harness.HookState) string {
	switch {
	case h.Input:
		return TurnInput
	case h.Failed:
		return TurnFailed
	case h.Ended:
		return TurnDone
	case h.Busy == harness.Working:
		return TurnBusy
	case h.Busy == harness.Idle:
		return TurnIdle
	}
	return ""
}

// Observed is an observed entry: a pane munsu did not launch, its state task.ObsLive while the
// process it claimed runs in it, task.ObsGone once not, task.ObsUnknown when the host cannot say.
type Observed struct {
	Name    string `json:"name"`
	Adapter string `json:"adapter"`
	State   string `json:"state"`
	Pane    string `json:"pane"`
	Where   string `json:"where"`
	Cwd     string `json:"cwd"`
	PID     int    `json:"pid"`
	Error   string `json:"error,omitempty"`
}

// observed reads t's observed entries, each state read from its host, and why they cannot be read.
func observed(e task.Env, t *task.Task) ([]Observed, string) {
	names, err := t.ObservedNames()
	var out []Observed
	for _, n := range names {
		o, oerr := t.Observed(n)
		if oerr != nil {
			err = cmp.Or(err, oerr)
			continue
		}
		v := Observed{Name: n, Adapter: esc.OneLine(o.Adapter), Pane: esc.OneLine(o.Pane.String()), Where: esc.Strip(o.Where), Cwd: esc.Strip(o.Cwd), PID: o.Ident.PID}
		var serr error
		if v.State, serr = e.Watched(o); serr != nil {
			v.Error = esc.OneLine(serr.Error())
		}
		out = append(out, v)
	}
	if err != nil {
		return out, esc.Strip(fmt.Sprintf("observed dir %s: %s", t.Dir().Observed(), esc.OneLine(err.Error())))
	}
	return out, ""
}

type Round struct {
	N       int             `json:"n"`
	Sha     string          `json:"sha"`
	Outcome taskdir.Outcome `json:"outcome"`
	Reasons []Reason        `json:"reasons"`
	// Usage sums what the round's readers' headless runs spent.
	Usage *taskdir.Usage `json:"usage,omitempty"`
	// Due is when an open round passes review_timeout, after which the watcher stalls it.
	Due     *time.Time    `json:"due,omitempty"`
	Age     time.Duration `json:"-"`
	Timeout time.Duration `json:"-"`
}

type Reason struct {
	Seat    string          `json:"seat"`
	Verdict taskdir.Verdict `json:"verdict"`
	Text    string          `json:"text"`
	Path    string          `json:"path,omitempty"`
	// Unreadable is why the seat's verdict file cannot be read, which leaves Verdict empty.
	Unreadable string `json:"unreadable,omitempty"`
	// TextUnreadable is why the verdict's body cannot be read, which leaves Text empty.
	TextUnreadable string `json:"text_unreadable,omitempty"`
	// Dismissed is the lead's reason for dismissing this FAIL (munsu dismiss).
	Dismissed string `json:"dismissed,omitempty"`
}

type Plugin struct {
	Name   string       `json:"name"`
	State  plugin.State `json:"state"`
	Cause  string       `json:"cause,omitempty"`
	Drift  string       `json:"drift,omitempty"`
	Status string       `json:"status,omitempty"`
	// StatusUnreadable is why the plugin's status file cannot be read, which leaves Status empty.
	StatusUnreadable string `json:"status_unreadable,omitempty"`
}

const ConfigDoesNotLoad = "config.yaml does not load"

type In struct {
	CfgErr      error
	ConfigStep  string
	ServiceStep func(state string, b beat.Beat) string
	Notices     bool
	// Capture is the <id>/<seat> whose capture a snapshot of no id carries, as one of that
	// seat would.
	Capture string
	// Feed, when it follows the seat whose capture the snapshot carries and that seat runs
	// headless, reads its activity since its last read into Activity.
	Feed *Feed
	// Compact reads only what ls --compact shows: the reasons of a task's latest round alone, no
	// next lines of a reader of an earlier round, no end step of an ended reader, and no older
	// tasks/.done records.
	Compact bool
	// UUID, with an id, reads the run of task id with that uuid, live or stopped, rather than
	// the live task or its newest record.
	UUID string
}

func Build(e task.Env, in In, id, seat string) (Snapshot, error) {
	e = e.Once()
	s := Snapshot{Tasks: []Task{}}
	var b beat.Beat
	s.Watcher, b = beat.Readiness(e.Home, proc.Probe, time.Now())
	var (
		ts  []*task.Task
		bad []task.Bad
		rec *task.Record
		err error
	)
	if id == "" {
		if ts, bad, err = task.Scan(e); err != nil {
			return s, err
		}
	} else {
		var t *task.Task
		if t, err = task.Load(e, id); err == nil && (in.UUID == "" || t.UUID == in.UUID) {
			// Only tasks under tasks/ are listed; harness verify tasks live under verify/task.
			if task.IsTask(e.Home, id) {
				ts = []*task.Task{t}
			}
		} else {
			var serr error
			if in.UUID != "" {
				rec, serr = task.StoppedAs(e, id, in.UUID)
			} else {
				rec, serr = task.Stopped(e, id)
			}
			if serr != nil || rec == nil {
				return s, cmp.Or(serr, err, error(store.Missing(id)))
			}
		}
	}
	capture := func(t *task.Task, tag string, sv Seat, d taskdir.SeatDir, host pane.Host) {
		if in.Feed != nil && t.Headless(sv.Name) && in.Feed.read(e, t, tag, d) {
			s.Activity, s.ActivityNote = in.Feed.Window()
		}
		var kept bool
		var lerr error
		s.Capture, kept, lerr = Screen(d, pane.SeatAddr(tag), sv.State, host)
		switch {
		case sv.State == SeatAlive || sv.State == SeatUnknown || len(s.Capture) > 0:
		case lerr != nil:
			s.CaptureNote = fmt.Sprintf("%s's saved capture cannot be read: %s", tag, esc.OneLine(lerr.Error()))
		case sv.State == SeatStarting:
			s.CaptureNote = fmt.Sprintf("%s is starting: munsu is spawning it, so it has no capture", tag)
		case sv.Exit != "":
			s.CaptureNote = fmt.Sprintf("%s has no saved capture; it ran and stopped: %s", tag, sv.Exit)
		case kept:
			s.CaptureNote = fmt.Sprintf("%s has no saved capture: its pane is still open but shows nothing", tag)
		default:
			s.CaptureNote = fmt.Sprintf("%s has no saved capture: its pane never opened, or closed before munsu read it; when a seat does not start, the munsu command that spawned it prints why, or the watcher tells its lead", tag)
		}
	}
	// A headless seat has no pane: its capture is the one munsu saved.
	paneOf := func(t *task.Task, seat string, host pane.Host) pane.Host {
		if t == nil || t.Headless(seat) {
			return nil
		}
		return host
	}
	one := func(v *Task, t *task.Task, d taskdir.SeatDir, host pane.Host) error {
		i := slices.IndexFunc(v.Seats, func(sv Seat) bool { return sv.Name == seat })
		if i < 0 {
			return noSeat(id, seat)
		}
		v.Seats = v.Seats[i : i+1]
		capture(t, id+"/"+seat, v.Seats[0], d, host)
		return nil
	}
	capID, capSeat, _ := strings.Cut(in.Capture, "/")
	var statuses []plugin.Status
	if in.CfgErr != nil {
		s.ConfigError, s.ConfigStep = esc.Strip(in.CfgErr.Error()), in.ConfigStep
	} else if e.Plugins != nil && needPluginStatus(e, ts) {
		statuses = e.Plugins.Configured()
	}
	children := map[string][]string{}
	if id == "" {
		for _, t := range ts {
			if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
				children[pid] = append(children[pid], t.ID)
			}
		}
	} else if len(ts) == 1 && ts[0].Layout.Children != nil {
		if all, _, serr := task.Scan(e); serr == nil {
			prefix := ts[0].ID + "/"
			for _, c := range all {
				if strings.HasPrefix(c.Parent, prefix) {
					children[ts[0].ID] = append(children[ts[0].ID], c.ID)
				}
			}
		}
	}
	for _, t := range ts {
		v, host := taskView(e, in, t, statuses)
		v.Run = t
		v.Children = children[t.ID]
		v.Done = v.Done && len(v.Children) == 0
		if id != "" && seat == "" && !in.Compact {
			old, _ := task.Records(e, id)
			v.Older = olderList(old)
		}
		if seat != "" {
			if err := one(&v, t, t.SeatDir(seat), paneOf(t, seat, host)); err != nil {
				return s, err
			}
		}
		if i := slices.IndexFunc(v.Seats, func(sv Seat) bool { return sv.Name == capSeat }); id == "" && t.ID == capID && i >= 0 {
			capture(t, in.Capture, v.Seats[i], t.SeatDir(capSeat), paneOf(t, capSeat, host))
		}
		s.Tasks = append(s.Tasks, v)
	}
	if rec != nil {
		v := stoppedView(rec, in.Compact)
		v.Run = rec.Task
		if seat != "" {
			v.Older = nil
			if err := one(&v, rec.Task, rec.SeatDir(seat), nil); err != nil {
				return s, err
			}
		}
		s.Tasks = append(s.Tasks, v)
	}
	if id == "" {
		for _, b := range bad {
			s.Skipped = append(s.Skipped, Skipped{b.Dir, b.Why(), b.Step()})
		}
		var merr error
		if s.StoppedMail, merr = task.StoppedMail(e); merr != nil {
			s.Skipped = append(s.Skipped, Skipped{e.Home.Done(), esc.OneLine(merr.Error()) + ", so its stopped tasks' unacked lead mail is not named", "make it a readable dir"})
		}
	}
	switch {
	case !slices.ContainsFunc(s.Tasks, func(t Task) bool { return t.State == "live" }):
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

// One is what munsu view reads each poll of seat seat of task id, which f follows: the seat's
// state, exit, steps and spend, and the activity f reads of a headless seat, with no other seat,
// round history, verdict, capture or plugin status, so a poll costs the same however many rounds
// the task ran. f pins the task's uuid at its first read: once that task stops, One reads its
// record, stopped, even when the id runs another task since.
func One(e task.Env, f *Feed, id, seat string) (Snapshot, error) {
	s := Snapshot{Tasks: []Task{}}
	t, err := task.Load(e, id)
	state, uuid := SeatDead, ""
	if err == nil {
		uuid = f.pin(t.UUID)
	}
	if err != nil || t.UUID != uuid {
		var rec *task.Record
		var serr error
		if uuid == "" {
			rec, serr = task.Stopped(e, id)
		} else {
			rec, serr = task.StoppedAs(e, id, uuid)
		}
		if rec == nil {
			return s, cmp.Or(serr, err, store.Missing(id))
		}
		t, state = rec.Task, SeatStopped
		f.pin(t.UUID)
	}
	// Only a reader's state reads the round file, a writer's poll none of its history.
	ended := t.ReaderEnded(seat)
	sv, ss, ok := seatOf(t, seat, state, ended)
	if !ok {
		return s, noSeat(id, seat)
	}
	if state != SeatStopped && ss.SeatErr == nil {
		host, herr := e.PaneHost(t, t.InPane(seat))
		live{e: e, t: t, host: host, herr: herr, endStep: true}.state(&sv, ss, ended)
	}
	if t.Headless(seat) && f.read(e, t, id+"/"+seat, t.SeatDir(seat)) {
		s.Activity, s.ActivityNote = f.Window()
	}
	v := Task{ID: t.ID, UUID: t.UUID, State: "live", Seats: []Seat{sv}}
	if state == SeatStopped {
		v.State = "stopped"
	}
	s.Tasks = append(s.Tasks, v)
	return s, nil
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

func stoppedView(r *task.Record, compact bool) Task {
	mail, merr := r.UnackedMail("lead")
	v := Task{ID: r.ID, UUID: r.UUID, Project: r.Project, Layout: r.Layout.Name, Lead: r.Lead.String(), Parent: r.Parent, State: "stopped",
		Unacked: len(mail), InboxError: inboxError(merr), Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{},
		Stopped:  &Stopped{At: r.At.Format(time.RFC3339), Why: r.Why, Path: string(r.Task.Dir()), PendingApply: r.PendingApply()},
		Delivery: r.DeliveryStatus()}
	if !compact {
		v.Older = olderList(r.Older)
	}
	if v.Unacked > 0 {
		v.UnackedNext = "its lead mail is in " + r.SeatDir("lead").Inbox() + "/"
	}
	var serr error
	rs, err := r.Task.Dir().Rounds()
	v.Seats, serr = seats(r.Task, r.Task.Dir(), SeatStopped, rs, err, func(*Seat, taskdir.SeatState, taskdir.SeatDir) {})
	v.SeatsUnreadable = seatsUnreadable(r.Task.Dir(), serr)
	v.RoundsUnreadable = roundsUnreadable(r.Task.Dir(), err)
	for i, rd := range rs {
		rv := Round{N: rd.N, Sha: rd.Sha, Outcome: rd.Outcome, Reasons: []Reason{}, Usage: usage(v, r.Readers(rd.N))}
		if !compact || i == len(rs)-1 {
			rv.Reasons = reasons(r.Task, rd.N)
		}
		v.Rounds = append(v.Rounds, rv)
		v.Stopped.Outcome = rv.Outcome
	}
	v.Usage = usage(v, nil)
	v.Unreviewed, v.UnreviewedUnreadable = unreviewed(r.Task)
	v.Done = seatsDone(v)
	return v
}

// unreviewed is t's Unreviewed sha and why it cannot be read.
func unreviewed(t *task.Task) (string, string) {
	sha, err := t.Unreviewed()
	if err != nil {
		return "", esc.Strip(fmt.Sprintf("hand-in record %s: %s", t.Dir().HandedIn(), esc.OneLine(err.Error())))
	}
	return sha, ""
}

// usage sums the usage of v's seats, of only those named in names when names is not nil; nil
// when none has any.
func usage(v Task, names []string) *taskdir.Usage {
	var sum *taskdir.Usage
	for _, s := range v.Seats {
		if names == nil || slices.Contains(names, s.Name) {
			sum = taskdir.Sum(sum, s.Usage)
		}
	}
	return sum
}

// earlier reports whether seat is a reader of a round before round latest.
func earlier(seat string, latest int) bool {
	n, ok := taskdir.ParseName(seat)
	return ok && n.Round > 0 && n.Round < latest
}

func roundsUnreadable(dir taskdir.Dir, err error) string {
	if err == nil {
		return ""
	}
	return esc.Strip(fmt.Sprintf("round file %s: %s; fix it, then check again with munsu ls", dir.Round(), esc.OneLine(err.Error())))
}

func seatsUnreadable(dir taskdir.Dir, err error) string {
	if err == nil {
		return ""
	}
	return esc.Strip(fmt.Sprintf("seats dir %s: %s; make it a readable dir, then check again with munsu ls", dir.Seats(), esc.OneLine(err.Error())))
}

func seatsDone(v Task) bool {
	return v.SeatsUnreadable == "" && len(v.Seats) > 0 && (v.Unreviewed != "" || len(v.Rounds) > 0 && v.Rounds[len(v.Rounds)-1].Outcome != taskdir.RoundOpen) &&
		!slices.ContainsFunc(v.Seats, func(sv Seat) bool {
			return slices.Contains([]SeatState{SeatAlive, SeatUnknown, SeatUnreadable, SeatStarting}, sv.State)
		})
}

// seats reads each seat of t in dir once, with rs and rerr its round file as one read gave it.
func seats(t *task.Task, dir taskdir.Dir, state SeatState, rs []taskdir.Round, rerr error, more func(sv *Seat, ss taskdir.SeatState, sd taskdir.SeatDir)) ([]Seat, error) {
	out := []Seat{}
	names, err := dir.SeatNames()
	for _, name := range names {
		sv, ss, ok := seatOf(t, name, state, t.ReaderEndedIn(name, rs, rerr))
		if ok && ss.SeatErr == nil {
			more(&sv, ss, t.SeatDir(name))
		}
		if ok {
			out = append(out, sv)
		}
	}
	return out, err
}

// seatOf reads seat name of t, as ss, into a Seat of state state; ok is false for a seat with no
// seat.yaml, and a seat.yaml that cannot be read gives an unreadable Seat.
func seatOf(t *task.Task, name string, state SeatState, ended bool) (sv Seat, ss taskdir.SeatState, ok bool) {
	sd := t.SeatDir(name)
	ss = sd.Read()
	if ss.SeatErr != nil {
		return unreadable(t.ID, name, sd, ss.SeatErr), ss, !errors.Is(ss.SeatErr, fs.ErrNotExist)
	}
	st := ss.Seat
	mail, merr := t.UnackedMailAs(name, ended)
	sv = Seat{Name: name, Role: st.Role, Harness: st.Harness, State: state,
		Unacked: len(mail), InboxError: inboxError(merr)}
	var xerr error
	if sv.Exit, xerr = sd.ExitWhy(st.Gen); xerr != nil {
		sv.ExitUnreadable = esc.Strip("why it stopped: " + esc.OneLine(xerr.Error()))
	}
	_, sv.Dynamic = t.Dynamic[name]
	sv.Status, sv.Percent, sv.Usage = ss.Status.Text, ss.Status.Percent, st.Spent(t.Headless(name), ss.IdentErr == nil)
	return sv, ss, true
}

func inboxError(err error) string {
	if err == nil {
		return ""
	}
	return esc.OneLine(err.Error())
}

func unreadable(id, name string, d taskdir.SeatDir, err error) Seat {
	return Seat{Name: name, State: SeatUnreadable,
		Unreadable: esc.Strip(fmt.Sprintf("seat.yaml of %s/%s: %s; fix or remove %s", id, name, esc.OneLine(err.Error()), d.SeatYAML()))}
}

func taskView(e task.Env, in In, t *task.Task, statuses []plugin.Status) (Task, pane.Host) {
	dir := t.Dir()
	mail, merr := t.UnackedMail("lead")
	queued, qerr := t.OutboxWaiting()
	var noticeUnacked bool
	if !in.Compact {
		noticeUnacked = t.CouncilNoticeUnacked(e)
	}
	var delivery map[string]string
	if len(t.Plugins) > 0 {
		delivery = t.DeliveryStatus()
	}
	v := Task{ID: t.ID, UUID: t.UUID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead.String(), Parent: t.Parent, State: "live", NoticeUnacked: noticeUnacked,
		Unacked: len(mail), InboxError: inboxError(merr), Queued: queued, Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{}, Delivery: delivery}
	if in.Notices {
		v.Notices = t.LeadNotices(mail)
	}
	if v.Unacked > 0 {
		v.Newest = mail[len(mail)-1]
		v.UnackedNext = "munsu inbox " + t.ID
	}
	host, herr := e.PaneHost(t, t.PaneRoles())
	read := map[string]proc.State{}
	rs, rerr := dir.Rounds()
	lr := live{e: e, t: t, host: host, herr: herr, endStep: !in.Compact}
	var serr error
	v.Seats, serr = seats(t, dir, SeatDead, rs, rerr, func(sv *Seat, ss taskdir.SeatState, sd taskdir.SeatDir) {
		st := ss.Seat
		sv.Attention, sv.Tree, sv.Branch = st.Attention, esc.Strip(st.Tree.Path), esc.Strip(st.Branch)
		sv.Hold, sv.Held = ss.Hold, ss.Held
		sv.Gen, sv.Turn = st.Gen, turnOf(harness.ParseHookState(ss.Busy, st.Gen))
		if !in.Compact || !earlier(sv.Name, len(rs)) {
			body, berr := task.LatestBody(sd)
			sv.Next = task.NextLines(body)
			if berr != nil {
				sv.NextUnreadable = esc.Strip(fmt.Sprintf("its latest body in %s: %s", sd.Files(), esc.OneLine(berr.Error())))
			}
		}
		var werr error
		if sv.HandinWaits, werr = t.HandinWaits(sv.Name); werr != nil {
			sv.HandinWaitsUnreadable = esc.Strip("its hand-in waits: " + esc.OneLine(werr.Error()))
		}
		sv.HandinQueued = ss.Done && t.Layout.Roles[st.Role].Access != layout.AccessRead
		if state, ok := lr.state(sv, ss, t.ReaderEndedIn(sv.Name, rs, rerr)); ok {
			read[sv.Name] = state
		}
		if !in.Compact {
			sv.Busy = sv.State == SeatAlive && harness.ParseBusy(ss.Busy, st.Gen) == harness.Working
			if ss.LastErr == nil && sv.State == SeatAlive && t.CanGoSilent(sv.Name, &st, ss.Busy) {
				sv.Quiet, sv.SilentAfter = time.Since(ss.Last).Truncate(time.Second), t.Layout.Watch.SilentAfter
			}
		}
	})
	v.SeatsUnreadable = seatsUnreadable(dir, cmp.Or(serr, qerr))
	if !in.Compact {
		v.Observed, v.ObservedUnreadable = observed(e, t)
	}
	if dead := t.AllDead(read); dead != nil {
		v.AllDead, v.AllDeadNext = true, t.AllDeadStep(dead)
	}
	v.RoundsUnreadable = roundsUnreadable(dir, rerr)
	for i, r := range rs {
		rv := Round{N: r.N, Sha: r.Sha, Outcome: r.Outcome, Reasons: []Reason{}}
		if at, err := dir.RoundOpened(); err == nil && r.Outcome == taskdir.RoundOpen {
			rv.Age, rv.Timeout = time.Since(at).Truncate(time.Second), t.Layout.Watch.ReviewTimeout
			due := at.Add(rv.Timeout).UTC().Truncate(time.Second)
			rv.Due = &due
		}
		if !in.Compact || i == len(rs)-1 {
			rv.Reasons = reasons(t, r.N)
		}
		rv.Usage = usage(v, t.Readers(r.N))
		v.Rounds = append(v.Rounds, rv)
	}
	v.Usage = usage(v, nil)
	v.Exchanges, v.ExchangesUnreadable = exchanges(dir)
	v.Unreviewed, v.UnreviewedUnreadable = unreviewed(t)
	v.Done = seatsDone(v)
	if in.CfgErr != nil {
		for _, n := range slices.Sorted(slices.Values(t.Plugins)) {
			pv := Plugin{Name: n, State: PluginUnknown, Cause: ConfigDoesNotLoad}
			pv.Status, pv.StatusUnreadable = pluginStatus(dir, n)
			v.Plugins = append(v.Plugins, pv)
		}
		return v, host
	}
	var active []string
	if e.Plugins != nil {
		active = e.Plugins.Active(t.Project)
	}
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
		pv.Status, pv.StatusUnreadable = pluginStatus(dir, n)
		v.Plugins = append(v.Plugins, pv)
	}
	return v, host
}

// live reads the state of live task t's seats: host is its pane host and herr why it has none;
// endStep adds an ended reader's step.
type live struct {
	e       task.Env
	t       *task.Task
	host    pane.Host
	herr    error
	endStep bool
}

// state sets sv, read as ss, to the seat's state and fills in its steps, ended being whether it
// is a reader outside the open round (task.ReaderEnded); ok says the seat's process was read, as
// state.
func (l live) state(sv *Seat, ss taskdir.SeatState, ended bool) (state proc.State, ok bool) {
	e, t, st := l.e, l.t, ss.Seat
	// From inside a seat Host refuses, so a seat with a pane reads unknown; a headless seat is
	// read by its process alone.
	inSeat := e.Seat != ""
	switch {
	case st.Retired:
		sv.State = SeatRetired
	case t.RunWaits(sv.Name, &st, ss.IdentErr, sv.Exit):
		sv.State = SeatStarting
	case ss.IdentErr != nil:
	case t.Headless(sv.Name) && sv.Exit != "":
		sv.State = SeatDead
	case l.herr != nil && !t.Headless(sv.Name):
		sv.State = SeatUnknown
	default:
		state, ok = t.SeatAlive(e, l.host, sv.Name, ss.Ident), true
		sv.State = map[proc.State]SeatState{proc.Alive: SeatAlive, proc.Dead: SeatDead, proc.Unknown: SeatUnknown}[state]
	}
	if sv.State == SeatDead {
		if _, lerr := os.Lstat(t.Dir().Spawning(sv.Name)); !errors.Is(lerr, fs.ErrNotExist) {
			if held, err := task.Claimed(e.Home, t.ID, sv.Name); err != nil {
				sv.State = SeatUnknown
			} else if held {
				sv.State, ok = SeatStarting, false
			}
		}
	}
	if (sv.State == SeatDead || inSeat && sv.State == SeatUnknown) && ended {
		sv.State = SeatEnded
		if l.endStep {
			sv.EndStep, _ = e.DeadStep(t, sv.Name)
		}
	}
	if sv.State == SeatDead || sv.State == SeatRetired {
		sv.DeadStep, sv.Revives = e.DeadStep(t, sv.Name)
	}
	return state, ok
}

// needPluginStatus reports whether any task in ts will consult configured plugin statuses.
func needPluginStatus(e task.Env, ts []*task.Task) bool {
	for _, t := range ts {
		if len(t.Plugins) > 0 || len(e.Plugins.Active(t.Project)) > 0 {
			return true
		}
	}
	return false
}

// pluginStatus is plugin n's status line in dir, "" when it has none; unreadable is why its
// status file cannot be read.
func pluginStatus(dir taskdir.Dir, n string) (status, unreadable string) {
	b, err := store.ReadNoFollow(dir.Status(n), 1<<10)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", esc.Strip("its status: " + esc.OneLine(err.Error()))
	}
	return strings.TrimSpace(esc.Strip(string(b))), ""
}

func reasons(t *task.Task, n int) []Reason {
	out := []Reason{}
	for _, rd := range t.Readers(n) {
		m, err := t.SeatDir(rd).ReadMark()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			out = append(out, Reason{Seat: rd, Unreadable: esc.Strip(fmt.Sprintf("verdict of %s/%s: %s; fix or remove %s", t.ID, rd, esc.OneLine(err.Error()), t.SeatDir(rd).Verdict()))})
			continue
		}
		if m.Verdict == "" {
			continue
		}
		rsn := Reason{Seat: rd, Verdict: m.Verdict, Text: m.Rest}
		if x, err := t.SeatDir(rd).ReadDismissal(); err == nil && m.Verdict == taskdir.VerdictFail && x.UUID == t.UUID && x.Request == m.Rest {
			rsn.Dismissed = esc.OneLine(x.Reason)
		}
		if rsn.Verdict != taskdir.VerdictAbsent && m.Rest != "" {
			rsn.Path = t.SeatDir(rd).Body(m.Rest)
			body, err := store.ReadNoFollow(rsn.Path, taskdir.MaxBody)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				rsn.Text, rsn.TextUnreadable = "", esc.Strip("its body: "+esc.OneLine(err.Error()))
			} else {
				rsn.Text = reason(esc.Strip(string(body)))
			}
		}
		out = append(out, rsn)
	}
	return out
}

func reason(body string) string {
	for _, l := range strings.Split(task.Shared(body), "\n") {
		l = strings.TrimSpace(l)
		if h := strings.TrimLeft(l, "#"); l != "" && (h == l || h != "" && h[0] != ' ') {
			return l
		}
	}
	return ""
}

// Screen is the seat's screen: its pane's while alive, else its saved capture, else a dead
// seat's open pane's, with kept set when that pane was read; lerr is a saved capture that
// cannot be read.
func Screen(d taskdir.SeatDir, at pane.Addr, state SeatState, host pane.Host) (lines []string, kept bool, lerr error) {
	var id proc.Ident
	if host != nil {
		id, _ = d.ReadIdent()
	}
	if state == SeatAlive && host != nil {
		s, _ := host.Read(at, id, task.ScreenLines)
		lines = s.Lines
	}
	if lines == nil {
		lines, lerr = task.LastScreen(d)
	}
	// A dead seat's pane stays open until the watcher saves last.txt.
	if lines == nil && state == SeatDead && host != nil {
		s, err := host.Read(at, id, task.ScreenLines)
		lines, kept = s.Lines, err == nil
	}
	if !task.Shown(lines) {
		return []string{}, kept, lerr
	}
	lines = slices.Clone(lines)
	for i := range lines {
		lines[i] = esc.Strip(lines[i])
	}
	return lines, kept, lerr
}
