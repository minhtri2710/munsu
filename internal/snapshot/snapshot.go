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
	// Watcher is ready, starting, stale, stopped or unknown, by doctor's rule.
	Watcher        string   `json:"watcher"`
	WatcherNote    string   `json:"-"`
	WatcherStep    string   `json:"watcher_next,omitempty"`
	Capture        []string `json:"capture,omitzero"`
	CaptureNote    string   `json:"capture_note,omitempty"`
	Transcript     []string `json:"transcript,omitempty"`
	TranscriptNote string   `json:"transcript_note,omitempty"`
	ConfigError    string   `json:"config_error,omitempty"`
	ConfigStep     string   `json:"-"`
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
	UUID    string `json:"-"`
	Project string `json:"project"`
	Layout  string `json:"layout"`
	Lead    string `json:"lead"`
	Parent  string `json:"parent,omitempty"`
	// Children is the ids of the live tasks whose parent is a seat of this one.
	Children []string `json:"children,omitempty"`
	State    string   `json:"state"` // live, or stopped for a tasks/.done record
	Done     bool     `json:"done"`
	Unacked  int      `json:"unacked"`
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
	Usage  *taskdir.Usage `json:"usage,omitempty"`
	Seats  []Seat         `json:"seats"`
	Rounds []Round        `json:"rounds"`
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
	// Busy: the seat is alive and its hook state reads busy.
	Busy bool `json:"-"`
	// Revives: DeadStep brings the seat back, so a message to it is read.
	Revives     bool          `json:"-"`
	Quiet       time.Duration `json:"-"`
	SilentAfter time.Duration `json:"-"`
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
	// Compact reads only what ls --compact shows: the reasons of a task's latest round alone, no
	// next lines of a reader of an earlier round, and no end step of an ended reader.
	Compact bool
}

func Build(e task.Env, in In, id, seat string) (Snapshot, error) {
	s := Snapshot{Tasks: []Task{}}
	var b beat.Beat
	s.Watcher, b = beat.Readiness(e.Home, proc.Probe, time.Now())
	ts, bad, err := task.Scan(e)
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
	capture := func(tag string, sv Seat, d taskdir.SeatDir, host pane.Host) {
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
	one := func(v *Task, d taskdir.SeatDir, host pane.Host) error {
		i := slices.IndexFunc(v.Seats, func(sv Seat) bool { return sv.Name == seat })
		if i < 0 {
			return noSeat(id, seat)
		}
		v.Seats = v.Seats[i : i+1]
		capture(id+"/"+seat, v.Seats[0], d, host)
		return nil
	}
	capID, capSeat, _ := strings.Cut(in.Capture, "/")
	var statuses []plugin.Status
	if in.CfgErr != nil {
		s.ConfigError, s.ConfigStep = esc.Strip(in.CfgErr.Error()), in.ConfigStep
	} else {
		statuses = e.Plugins.Configured()
	}
	children := map[string][]string{}
	for _, t := range ts {
		if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
			children[pid] = append(children[pid], t.ID)
		}
	}
	for _, t := range ts {
		if id != "" && t.ID != id {
			continue
		}
		v, host := taskView(e, in, t, statuses)
		v.Children = children[t.ID]
		v.Done = v.Done && len(v.Children) == 0
		if id != "" && seat == "" {
			old, _ := task.Records(e, id)
			v.Older = olderList(old)
		}
		if seat != "" {
			if err := one(&v, t.SeatDir(seat), host); err != nil {
				return s, err
			}
		}
		if i := slices.IndexFunc(v.Seats, func(sv Seat) bool { return sv.Name == capSeat }); id == "" && t.ID == capID && i >= 0 {
			capture(in.Capture, v.Seats[i], t.SeatDir(capSeat), host)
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

func stoppedView(r *task.Record) Task {
	mail, merr := r.UnackedMail("lead")
	v := Task{ID: r.ID, UUID: r.UUID, Project: r.Project, Layout: r.Layout.Name, Lead: r.Lead.String(), Parent: r.Parent, State: "stopped",
		Unacked: len(mail), InboxError: inboxError(merr), Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{},
		Stopped:  &Stopped{At: r.At.Format(time.RFC3339), Why: r.Why, Path: string(r.Task.Dir()), PendingApply: r.PendingApply()},
		Delivery: r.DeliveryStatus(),
		Older:    olderList(r.Older)}
	if v.Unacked > 0 {
		v.UnackedNext = "its lead mail is in " + r.SeatDir("lead").Inbox() + "/"
	}
	var serr error
	rs, err := r.Task.Dir().Rounds()
	v.Seats, serr = seats(r.Task, r.Task.Dir(), SeatStopped, rs, err, func(*Seat, taskdir.SeatState, taskdir.SeatDir) {})
	v.SeatsUnreadable = seatsUnreadable(r.Task.Dir(), serr)
	v.RoundsUnreadable = roundsUnreadable(r.Task.Dir(), err)
	for _, rd := range rs {
		v.Rounds = append(v.Rounds, Round{N: rd.N, Sha: rd.Sha, Outcome: rd.Outcome, Reasons: reasons(r.Task, rd.N), Usage: usage(v, r.Readers(rd.N))})
		v.Stopped.Outcome = v.Rounds[len(v.Rounds)-1].Outcome
	}
	v.Usage = usage(v, nil)
	v.Done = seatsDone(v)
	return v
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
	return v.SeatsUnreadable == "" && len(v.Seats) > 0 && len(v.Rounds) > 0 && v.Rounds[len(v.Rounds)-1].Outcome != taskdir.RoundOpen &&
		!slices.ContainsFunc(v.Seats, func(sv Seat) bool {
			return slices.Contains([]SeatState{SeatAlive, SeatUnknown, SeatUnreadable, SeatStarting}, sv.State)
		})
}

// seats reads each seat of t in dir once, with rs and rerr its round file as one read gave it.
func seats(t *task.Task, dir taskdir.Dir, state SeatState, rs []taskdir.Round, rerr error, more func(sv *Seat, ss taskdir.SeatState, sd taskdir.SeatDir)) ([]Seat, error) {
	out := []Seat{}
	names, err := dir.SeatNames()
	for _, name := range names {
		sd := t.SeatDir(name)
		ss := sd.Read()
		if ss.SeatErr != nil {
			if !errors.Is(ss.SeatErr, fs.ErrNotExist) {
				out = append(out, unreadable(t.ID, name, sd, ss.SeatErr))
			}
			continue
		}
		st := ss.Seat
		mail, merr := t.UnackedMailAs(name, t.ReaderEndedIn(name, rs, rerr))
		sv := Seat{Name: name, Role: st.Role, Harness: st.Harness, State: state,
			Unacked: len(mail), InboxError: inboxError(merr)}
		var xerr error
		if sv.Exit, xerr = t.SeatDir(name).ExitWhy(st.Gen); xerr != nil {
			sv.ExitUnreadable = esc.Strip("why it stopped: " + esc.OneLine(xerr.Error()))
		}
		_, sv.Dynamic = t.Dynamic[name]
		sv.Status, sv.Percent, sv.Usage = ss.Status.Text, ss.Status.Percent, st.Spent(t.Headless(name), ss.IdentErr == nil)
		more(&sv, ss, sd)
		out = append(out, sv)
	}
	return out, err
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
	v := Task{ID: t.ID, UUID: t.UUID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead.String(), Parent: t.Parent, State: "live", NoticeUnacked: t.CouncilNoticeUnacked(e),
		Unacked: len(mail), InboxError: inboxError(merr), Queued: queued, Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{}, Delivery: t.DeliveryStatus()}
	if in.Notices {
		v.Notices = t.LeadNotices(mail)
	}
	if v.Unacked > 0 {
		v.UnackedNext = "munsu inbox " + t.ID
	}
	// From inside a seat Host refuses, so a seat with a pane reads unknown.
	inSeat := e.Seat != ""
	host, herr := e.Host(t.Host)
	read := map[string]proc.State{}
	rs, rerr := dir.Rounds()
	var serr error
	v.Seats, serr = seats(t, dir, SeatDead, rs, rerr, func(sv *Seat, ss taskdir.SeatState, sd taskdir.SeatDir) {
		st := ss.Seat
		sv.Attention, sv.Tree, sv.Branch = st.Attention, esc.Strip(st.Tree.Path), esc.Strip(st.Branch)
		sv.Hold, sv.Held = ss.Hold, ss.Held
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
		switch {
		case st.Retired:
			sv.State = SeatRetired
		case errors.Is(ss.IdentErr, fs.ErrNotExist) && t.Headless(sv.Name) && !t.ReaderFinal(sv.Name, &st):
			// The watcher starts a headless run once its ident is gone.
			sv.State = SeatStarting
		case ss.IdentErr != nil:
		case herr != nil:
			sv.State = SeatUnknown
		default:
			read[sv.Name] = t.SeatAlive(e, host, sv.Name, ss.Ident)
			sv.State = map[proc.State]SeatState{proc.Alive: SeatAlive, proc.Dead: SeatDead, proc.Unknown: SeatUnknown}[read[sv.Name]]
		}
		if sv.State == SeatDead {
			if held, err := task.Claimed(e.Home, t.ID, sv.Name); err != nil {
				sv.State = SeatUnknown
			} else if held {
				sv.State = SeatStarting
				delete(read, sv.Name)
			}
		}
		sv.Busy = sv.State == SeatAlive && harness.ParseBusy(ss.Busy, st.Gen) == harness.Working
		if ss.LastErr == nil && sv.State == SeatAlive && t.CanGoSilent(sv.Name, &st, ss.Busy) {
			sv.Quiet, sv.SilentAfter = time.Since(ss.Last).Truncate(time.Second), t.Layout.Watch.SilentAfter
		}
		if (sv.State == SeatDead || inSeat && sv.State == SeatUnknown) && t.ReaderEndedIn(sv.Name, rs, rerr) {
			sv.State = SeatEnded
			if !in.Compact {
				sv.EndStep, _ = e.DeadStep(t, sv.Name)
			}
		}
		if sv.State == SeatDead || sv.State == SeatRetired {
			sv.DeadStep, sv.Revives = e.DeadStep(t, sv.Name)
		}
	})
	v.SeatsUnreadable = seatsUnreadable(dir, cmp.Or(serr, qerr))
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
	v.Done = seatsDone(v)
	if in.CfgErr != nil {
		for _, n := range slices.Sorted(slices.Values(t.Plugins)) {
			pv := Plugin{Name: n, State: PluginUnknown, Cause: ConfigDoesNotLoad}
			pv.Status, pv.StatusUnreadable = pluginStatus(dir, n)
			v.Plugins = append(v.Plugins, pv)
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
		pv.Status, pv.StatusUnreadable = pluginStatus(dir, n)
		v.Plugins = append(v.Plugins, pv)
	}
	return v, host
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
	if state == SeatAlive {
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
