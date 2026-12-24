package web

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// treePoll is how old the tree a stream sends may be. Every window shares one read of the home.
const treePoll = 2 * time.Second

// The states a seat's row shows. unknown is what the records do not settle; it is never guessed.
const (
	seatRunning  = "running"
	seatIdle     = "idle"
	seatWaiting  = "waiting"
	seatDone     = "done"
	seatStarting = "starting"
	seatExited   = "exited"
	seatEnded    = "ended"
	seatUnknown  = "unknown"
)

// treeView is the workspace's tree: every live run and queued start with its seats, and the
// newest stopped runs. The browser nests them by project and parent.
type treeView struct {
	Error    string        `json:"error,omitempty"`
	Watcher  treeWatcher   `json:"watcher"`
	Notes    []string      `json:"notes"`
	Projects []string      `json:"projects"`
	Runs     []treeRun     `json:"runs"`
	Stopped  []treeStopped `json:"stopped"`
	// More is whether stopped runs older than Stopped exist.
	More bool `json:"more"`
}

type treeWatcher struct {
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
	Step  string `json:"step,omitempty"`
}

type treeRun struct {
	ID      string `json:"id"`
	UUID    string `json:"uuid"`
	Project string `json:"project"`
	Layout  string `json:"layout"`
	Parent  string `json:"parent"`
	Live    bool   `json:"live"`
	Queued  string `json:"queued"`
	Lane    string `json:"lane"`
	Title   string `json:"title"`
	Tone    string `json:"tone"`
	State   string `json:"state"`
	Sha     string `json:"sha"`
	// Needs is what of the run waits on the Human, each in one line.
	Needs    []string       `json:"needs"`
	Notes    []string       `json:"notes"`
	Seats    []treeSeat     `json:"seats"`
	Observed []treeObserved `json:"observed"`
}

type treeSeat struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Harness   string `json:"harness"`
	Headless  bool   `json:"headless"`
	Gen       int    `json:"gen"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
	State     string `json:"state"`
	Label     string `json:"label"`
	Attention string `json:"attention"`
	Hold      bool   `json:"hold"`
	Held      int    `json:"held"`
	Unacked   int    `json:"unacked"`
}

type treeObserved struct {
	Name    string `json:"name"`
	Harness string `json:"harness"`
}

type treeStopped struct {
	ID         string `json:"id"`
	UUID       string `json:"uuid"`
	Project    string `json:"project"`
	At         string `json:"at"`
	Why        string `json:"why"`
	Unreadable string `json:"unreadable,omitempty"`
}

// treeCache is the last tree read, shared by every stream.
type treeCache struct {
	mu   sync.Mutex
	at   time.Time
	data json.RawMessage
}

// treeJSON is the tree, read again when the last read is older than age.
func (s *server) treeJSON(age time.Duration) json.RawMessage {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	if s.tree.data == nil || time.Since(s.tree.at) >= age {
		b, err := json.Marshal(s.readTree())
		if err != nil {
			s.cfg.Log.Printf("web: tree: %v", err)
			b = json.RawMessage(`{"error":"the tree cannot be read; see the munsu serve logs"}`)
		}
		s.tree.data, s.tree.at = b, time.Now()
	}
	return s.tree.data
}

// treePage is the tree as it is now.
func (s *server) treePage(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.treeJSON(0))
}

// follow sends c the tree at once and then whenever it changed.
func (s *server) follow(ctx context.Context, c *conn) {
	tick := time.NewTicker(treePoll)
	defer tick.Stop()
	last := ""
	for {
		if now := s.treeJSON(treePoll / 2); string(now) != last {
			if !c.push(ctx, nil, "tree", now) {
				return
			}
			last = string(now)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *server) readTree() treeView {
	e, cfgErr := s.cfg.Load()
	if cfgErr != nil {
		e = task.Env{Home: s.cfg.Home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, cfgErr }}
	}
	v, err := s.board(e, cfgErr, filters{}, true, 0)
	if err != nil {
		s.cfg.Log.Printf("web: read the board for the tree: %v", err)
		return treeView{Error: "the tasks cannot be read; see the munsu serve logs"}
	}
	out := treeView{Watcher: treeWatcher{v.Watcher, v.WatcherNote, v.WatcherStep}, Notes: []string{}, Projects: v.Projects, Runs: []treeRun{}, Stopped: []treeStopped{}, More: v.ArchiveMore > 0}
	if v.Skipped > 0 {
		out.Notes = append(out.Notes, task.Count(v.Skipped, "task dir")+" cannot be read; munsu doctor names the step")
	}
	for _, n := range []string{v.QueueNote, v.ArchiveNote} {
		if n != "" {
			out.Notes = append(out.Notes, n)
		}
	}
	needs := map[string][]string{}
	for _, n := range v.Attention {
		if n.Task != "" {
			needs[n.Task] = append(needs[n.Task], n.Line)
		} else {
			out.Notes = append(out.Notes, n.Line)
		}
	}
	turns := map[string]bool{}
	reports := func(h string) bool {
		if _, ok := turns[h]; !ok {
			turns[h] = task.ReportsTurns(e, h)
		}
		return turns[h]
	}
	for _, c := range v.Cards {
		r := treeRun{ID: c.ID, UUID: c.UUID, Project: c.Project, Layout: c.Layout, Live: !c.Queued, Queued: c.QState, Lane: c.Lane, Title: laneTitle(c.Lane), Tone: c.Tone,
			State: c.State, Sha: c.Sha, Needs: append([]string{}, needs[c.ID]...), Notes: append([]string{}, c.Warn...), Seats: []treeSeat{}, Observed: []treeObserved{}}
		if c.run != nil {
			r.Parent = c.run.Parent
			for _, sv := range c.run.Seats {
				if sv.State != snapshot.SeatRetired {
					r.Seats = append(r.Seats, treeSeatOf(*c.run, sv, reports))
				}
			}
			names, _ := c.run.Run.ObservedNames()
			for _, n := range names {
				if o, err := c.run.Run.Observed(n); err == nil {
					r.Observed = append(r.Observed, treeObserved{n, oneLine(o.Adapter)})
				}
			}
		}
		if c.Queued {
			r.Notes = append(r.Notes, c.Hints...)
		}
		out.Runs = append(out.Runs, r)
	}
	for _, a := range v.Archive {
		out.Stopped = append(out.Stopped, treeStopped{a.ID, a.UUID, a.Project, a.At, a.Why, a.Unreadable})
	}
	return out
}

func treeSeatOf(t snapshot.Task, sv snapshot.Seat, reports func(harness string) bool) treeSeat {
	out := treeSeat{Name: sv.Name, Role: sv.Role, Harness: sv.Harness, Gen: sv.Gen, Attention: sv.Attention, Hold: sv.Hold, Held: sv.Held, Unacked: sv.Unacked}
	if t.Run != nil {
		ro := t.Run.Layout.Roles[sv.Role]
		out.Headless, out.Model, out.Effort = ro.Headless, ro.Model, ro.Effort
	}
	out.State, out.Label = turnState(sv, out.Headless, reports)
	if v := verdictOf(t, sv.Name); v != "" && out.State != seatWaiting && out.State != seatRunning {
		out.State, out.Label = seatDone, "verdict: "+v
	}
	return out
}

// turnState is what the records prove of seat sv: its process, its attention flag and the turn
// its harness reported. A harness that reports only a turn's end proves no idle seat, since the
// line stays through the next turn.
func turnState(sv snapshot.Seat, headless bool, reports func(harness string) bool) (state, label string) {
	switch sv.State {
	case snapshot.SeatStarting:
		return seatStarting, "starting"
	case snapshot.SeatDead:
		return seatExited, "process exited"
	case snapshot.SeatEnded:
		return seatEnded, "its round ended"
	case snapshot.SeatUnreadable:
		return seatUnknown, "its record cannot be read"
	case snapshot.SeatAlive:
	default:
		return seatUnknown, "unknown: its pane host cannot be read"
	}
	switch {
	case sv.Attention != "":
		return seatWaiting, "needs you: " + strings.ReplaceAll(sv.Attention, "_", " ")
	case headless:
		return seatRunning, "running"
	case sv.Turn == snapshot.TurnInput:
		return seatWaiting, "waits at a dialog"
	case sv.Turn == snapshot.TurnBusy:
		return seatRunning, "running"
	case sv.Turn == snapshot.TurnIdle, sv.Turn == snapshot.TurnDone && reports(sv.Harness):
		return seatIdle, "idle"
	case sv.Turn == snapshot.TurnFailed:
		return seatUnknown, "alive, its last turn failed"
	}
	return seatUnknown, "alive, turn state unknown"
}

// verdictOf is the verdict reader seat gave in t's latest round, "" for none.
func verdictOf(t snapshot.Task, seat string) string {
	if len(t.Rounds) == 0 {
		return ""
	}
	rs := t.Rounds[len(t.Rounds)-1].Reasons
	i := slices.IndexFunc(rs, func(r snapshot.Reason) bool { return r.Seat == seat })
	if i < 0 || rs[i].Verdict == "" || rs[i].Verdict == taskdir.VerdictAbsent {
		return ""
	}
	return string(rs[i].Verdict)
}
