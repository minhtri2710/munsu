package snapshot

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

// Compact is ls --compact: each task's state, seats, latest round and spend, its errors and
// the steps ls prints, without paths, plugins, older records, round history or captures. ls
// without --compact still shows all of it.
type Compact struct {
	Tasks       []CompactTask `json:"tasks"`
	Watcher     string        `json:"watcher"`
	ConfigError string        `json:"config_error,omitempty"`
	Steps       []string      `json:"steps,omitempty"`
	// Cursor, on a read of one task, is what --since takes to print only what changed since.
	Cursor string `json:"cursor,omitempty"`
}

type CompactTask struct {
	ID       string   `json:"id"`
	UUID     string   `json:"uuid,omitempty"`
	State    string   `json:"state,omitempty"`
	Parent   string   `json:"parent,omitempty"`
	Children []string `json:"children,omitempty"`
	Done     bool     `json:"done,omitempty"`
	Unacked  int      `json:"unacked,omitempty"`
	Queued   int      `json:"queued,omitempty"`
	// Rounds counts the task's rounds; Round is the latest.
	Rounds int `json:"rounds,omitempty"`
	// Ended counts the readers of ended rounds left out of Seats, as they ended with nothing
	// pending: no attention, mail, hold, error or spend not counted whole.
	Ended int    `json:"ended,omitempty"`
	Round *Round `json:"round,omitempty"`
	// Unreviewed is the hand-in sha no round reviews (Task.Unreviewed).
	Unreviewed string            `json:"unreviewed,omitempty"`
	Usage      *taskdir.Usage    `json:"usage,omitempty"`
	Exchanges  []Exchange        `json:"exchanges,omitempty"`
	Delivery   map[string]string `json:"delivery,omitempty"`
	Stopped    *Stopped          `json:"stopped,omitempty"`
	// Plugins is each plugin's status line, of those that have one.
	Plugins map[string]string `json:"plugins,omitempty"`
	Seats   []CompactSeat     `json:"seats,omitempty"`
	// Errors is each part of the task that cannot be read, and each plugin that is not
	// running as the task expects.
	Errors []string `json:"errors,omitempty"`
	// ended names the readers Ended counts.
	ended []string
}

type CompactSeat struct {
	Name         string               `json:"name"`
	State        SeatState            `json:"state"`
	Attention    string               `json:"attention,omitempty"`
	Status       string               `json:"status,omitempty"`
	Percent      *int                 `json:"percent,omitempty"`
	Next         []string             `json:"next,omitempty"`
	Unacked      int                  `json:"unacked,omitempty"`
	Held         int                  `json:"held,omitempty"`
	Hold         bool                 `json:"hold,omitempty"`
	Exit         string               `json:"exit,omitempty"`
	DeadStep     string               `json:"dead_step,omitempty"`
	HandinQueued bool                 `json:"handin_queued,omitempty"`
	HandinWaits  []taskdir.HandinWait `json:"handin_waits,omitempty"`
	Usage        *taskdir.Usage       `json:"usage,omitempty"`
}

// Compacted is s as ls --compact shows it.
func Compacted(s Snapshot) Compact {
	c := Compact{Tasks: []CompactTask{}, Watcher: s.Watcher, ConfigError: s.ConfigError, Steps: Steps(s)}
	for _, t := range s.Tasks {
		ct := CompactTask{ID: t.ID, UUID: t.UUID, State: t.State, Parent: t.Parent, Children: t.Children, Done: t.Done, Unacked: t.Unacked, Queued: t.Queued,
			Rounds: len(t.Rounds), Unreviewed: t.Unreviewed, Usage: t.Usage, Exchanges: t.Exchanges, Delivery: t.Delivery, Stopped: t.Stopped, Seats: []CompactSeat{}}
		if ct.Stopped != nil {
			st := *ct.Stopped
			ct.Stopped = &st
		}
		errs := func(where string, whys ...string) {
			for _, w := range whys {
				if w != "" {
					ct.Errors = append(ct.Errors, where+w)
				}
			}
		}
		errs("", t.SeatsUnreadable, t.RoundsUnreadable, t.UnreviewedUnreadable, t.ExchangesUnreadable)
		if n := len(t.Rounds); n > 0 {
			r := t.Rounds[n-1]
			r.Reasons = slices.Clone(r.Reasons)
			for i, rs := range r.Reasons {
				errs(rs.Seat+": ", rs.Unreadable, rs.TextUnreadable)
				r.Reasons[i].Unreadable, r.Reasons[i].TextUnreadable = "", ""
			}
			ct.Round = &r
		}
		for _, sv := range t.Seats {
			if quiet(sv) {
				ct.Ended, ct.ended = ct.Ended+1, append(ct.ended, sv.Name)
				continue
			}
			ct.Seats = append(ct.Seats, CompactSeat{Name: sv.Name, State: sv.State, Attention: sv.Attention, Status: sv.Status, Percent: sv.Percent, Next: sv.Next,
				Unacked: sv.Unacked, Held: sv.Held, Hold: sv.Hold, Exit: sv.Exit, DeadStep: sv.DeadStep, HandinQueued: sv.HandinQueued, HandinWaits: sv.HandinWaits, Usage: sv.Usage})
			errs(sv.Name+": ", sv.Unreadable, sv.ExitUnreadable, sv.NextUnreadable, sv.HandinWaitsUnreadable)
		}
		for _, p := range t.Plugins {
			if p.State != plugin.Enabled || p.Cause != "" || p.Drift != "" {
				errs("plugin "+p.Name+": ", strings.Join(nonEmpty(string(p.State), p.Cause, p.Drift), "; "))
			}
			errs("plugin "+p.Name+": ", p.StatusUnreadable)
			if p.Status != "" {
				if ct.Plugins == nil {
					ct.Plugins = map[string]string{}
				}
				ct.Plugins[p.Name] = p.Status
			}
		}
		c.Tasks = append(c.Tasks, ct)
	}
	return c
}

// quiet reports whether sv is a reader of an ended round with nothing pending, which compact
// counts rather than lists.
func quiet(sv Seat) bool {
	return sv.State == SeatEnded && sv.Attention == "" && sv.Unacked == 0 && sv.InboxError == "" && sv.Held == 0 && !sv.Hold &&
		len(sv.HandinWaits) == 0 && !sv.HandinQueued && (sv.Usage == nil || !sv.Usage.Incomplete()) &&
		sv.Unreadable == "" && sv.ExitUnreadable == "" && sv.NextUnreadable == "" && sv.HandinWaitsUnreadable == ""
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// RenderCompact prints c a line per task, seat and latest round, then its errors and steps.
func RenderCompact(w io.Writer, c Compact) {
	fmt.Fprintf(w, "watcher %s\n", c.Watcher)
	if c.ConfigError != "" {
		fmt.Fprintln(w, "! "+ConfigDoesNotLoad+": "+c.ConfigError)
	}
	if len(c.Tasks) == 0 {
		fmt.Fprintln(w, NoTasks)
	}
	for _, t := range c.Tasks {
		renderTask(w, t)
	}
	for _, s := range c.Steps {
		fmt.Fprintln(w, "→ "+s)
	}
	if c.Cursor != "" {
		fmt.Fprintln(w, "cursor "+c.Cursor)
	}
}

func renderTask(w io.Writer, t CompactTask) {
	{
		line := []string{t.ID, t.State}
		if t.Done {
			line = append(line, "done")
		}
		if t.Unacked > 0 {
			line = append(line, fmt.Sprintf("%d unacked", t.Unacked))
		}
		if t.Queued > 0 {
			line = append(line, fmt.Sprintf("%d queued", t.Queued))
		}
		if t.Ended > 0 {
			line = append(line, task.Count(t.Ended, "ended reader"))
		}
		if t.Usage != nil {
			line = append(line, usageText(*t.Usage))
		}
		if t.Stopped != nil {
			line = append(line, "stopped "+t.Stopped.At, t.Stopped.Why, "record "+ui.Tilde(t.Stopped.Path))
		}
		fmt.Fprintln(w, strings.Join(nonEmpty(line...), " · "))
		for _, s := range t.Seats {
			sl := []string{"  " + s.Name, string(s.State), s.Attention, s.Status, s.Exit, s.DeadStep}
			if s.Percent != nil {
				sl = append(sl, fmt.Sprintf("%d%%", *s.Percent))
			}
			if s.Unacked > 0 {
				sl = append(sl, fmt.Sprintf("%d unacked", s.Unacked))
			}
			if s.Held > 0 {
				sl = append(sl, fmt.Sprintf("%d held", s.Held))
			}
			if s.Hold {
				sl = append(sl, "on hold")
			}
			if s.HandinQueued {
				sl = append(sl, "hand-in queued")
			}
			for _, hw := range s.HandinWaits {
				sl = append(sl, hw.Line(t.ID+"/"+s.Name))
			}
			if len(s.Next) > 0 {
				sl = append(sl, "next: "+strings.Join(s.Next, "; "))
			}
			fmt.Fprintln(w, strings.Join(nonEmpty(sl...), " · "))
		}
		if r := t.Round; r != nil {
			rl := []string{fmt.Sprintf("  round %d of %d", r.N, t.Rounds), r.Sha, string(r.Outcome)}
			if r.Due != nil {
				rl = append(rl, "due "+r.Due.Format(time.RFC3339))
			}
			for _, rs := range r.Reasons {
				dis := ""
				if rs.Dismissed != "" {
					dis = "(dismissed: " + rs.Dismissed + ")"
				}
				rl = append(rl, strings.Join(nonEmpty(rs.Seat, string(rs.Verdict), dis, rs.Text), " "))
			}
			fmt.Fprintln(w, strings.Join(nonEmpty(rl...), " · "))
		}
		if t.Unreviewed != "" {
			fmt.Fprintln(w, "  handed in · "+t.Unreviewed+" · unreviewed")
		}
		for _, x := range t.Exchanges {
			fmt.Fprintln(w, "  exchange "+exchangeLine(x))
		}
		for _, n := range slices.Sorted(maps.Keys(t.Plugins)) {
			fmt.Fprintln(w, "  plugin "+n+" · "+t.Plugins[n])
		}
		for _, e := range t.Errors {
			fmt.Fprintln(w, "  ! "+e)
		}
	}
}
