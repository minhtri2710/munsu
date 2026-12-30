package web

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// seatRow is one seat as the task page shows it.
type seatRow struct {
	Name, Role, Harness, Provider, State, Tone, Tree, Branch string
	// Notes are the seat's exit, attention, steps and what of it cannot be read.
	Notes []string
}

// observedRow is a pane munsu observes: its name, state and where it runs.
type observedRow struct {
	Name, Adapter, State, Tone, Where, Cwd string
	PID                                    int
	Note                                   string
}

// verdictRow is one reader's verdict in a round; Dismissable offers the dismissal form.
type verdictRow struct {
	Seat, Verdict, Text, Dismissed, Unreadable string
	Dismissable                                bool
}

type roundRow struct {
	N                  int
	Sha, Outcome, Tone string
	Verdicts           []verdictRow
}

// detailView is one task, live or its stopped record, as the task page shows it.
type detailView struct {
	ID, UUID, State, Project, Layout, Lead, Parent string
	// Pin is the run the page was asked for by uuid, "" for the live task or its newest record;
	// the page's own links and refresh keep it.
	Pin  string
	Live bool
	// Mail is whether a stopped run holds lead mail that is not acked, or may.
	Mail       bool
	Unreviewed string
	// OneMore is the hand-in the lead may allow one more round on, set at the task's max_rounds.
	OneMore string
	// HandedIn is the latest hand-in the watcher took, "" for none.
	HandedIn string
	// Blocked is the hand-in required checks hold back, nil for none.
	Blocked *task.Blocked
	// Events is the journal stream the page follows, "" when the host mounts none.
	Events string
	Seats  []seatRow
	// Observed are the panes munsu reads and did not launch, which it never types into.
	Observed []observedRow
	Rounds   []roundRow
	// Decide is the workflow step that awaits a decision on HandedIn, "" for none. Asked says that a
	// card beside the next step asks for it, so that line does not.
	Decide string
	Asked  bool
	// Brief is what the run was asked to do; BriefCut says there is more.
	Brief    string
	BriefCut bool
	// SendTo is what the send form starts with (soleWriter).
	SendTo string
	// Undone are the seats that exited and left work (card.undone); Failed says the latest round
	// failed, which leads, and Repair how munsu repairs that or Blocked itself.
	Repair string
	Failed bool
	Undone []string
	// Notes are what the page cannot show or the operator should know: unreadable seats or
	// rounds, a watcher that is not running, a config.yaml that does not load, a stopped run.
	Notes []string
}

// detail renders task id from the snapshot munsu ls reads: the whole page, or for a refresh the
// state section the page refreshes. ?uuid= reads that run of id, live or stopped.
func (s *server) detail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskID(w, r)
	if !ok {
		return
	}
	pin := r.URL.Query().Get("uuid")
	e, cfgErr := s.cfg.Load()
	if cfgErr != nil {
		s.cfg.Log.Printf("web: config for task %s: %v", id, cfgErr)
		e = task.Env{Home: s.cfg.Home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, cfgErr }}
	}
	v, err := s.view(e, cfgErr, id, pin)
	if r.Header.Get("HX-Request") != "" && s.starting(w, id, pin, err) {
		return
	}
	if err != nil {
		status, o := s.classify(r, "Task "+id, err)
		s.respond(w, r, status, "Task "+id, "/tasks", o)
		return
	}
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, http.StatusOK, taskState(v))
		return
	}
	if s.cfg.Events != nil {
		// The uuid keeps the stream on this run, live or stopped, as the API's does.
		v.Events = "/tasks/" + id + "/events?" + url.Values{"follow": {"1"}, "uuid": {v.UUID}}.Encode()
	}
	s.render(w, r, http.StatusOK, taskPage(v))
}

// starting answers a read of id that found no task with 204 while a start has the id, which makes
// its directory before its record: neither the new run nor the stopped one is there to read. A 404
// would take the place of a section that refreshes, for good; without an answer it asks again. A
// read of one run, pin, waits for no start.
func (s *server) starting(w http.ResponseWriter, id, pin string, err error) bool {
	if pin != "" || !errors.As(err, new(*store.NoTask)) {
		return false
	}
	if _, serr := os.Lstat(s.cfg.Home.Tasks(id)); serr != nil {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// view builds task id's detailView, of run pin when it is set; a task that is neither live nor
// stopped is a *store.NoTask.
func (s *server) view(e task.Env, cfgErr error, id, pin string) (detailView, error) {
	snap, err := snapshot.Build(e, snapshot.In{CfgErr: cfgErr, UUID: pin, ServiceStep: func(string, beat.Beat) string { return watcherStep }}, id, "")
	if err == nil && len(snap.Tasks) == 0 {
		err = store.Missing(id)
	}
	if err != nil {
		return detailView{}, err
	}
	t := snap.Tasks[0]
	dir := taskdir.Dir(e.Home.Tasks(id))
	v := detailView{ID: t.ID, UUID: t.UUID, Pin: pin, State: t.State, Project: t.Project, Layout: t.Layout, Lead: t.Lead, Parent: t.Parent,
		Live: t.State == "live", Unreviewed: t.Unreviewed}
	if t.Stopped != nil {
		dir = taskdir.Dir(t.Stopped.Path)
		v.Mail = t.Unacked > 0 || t.InboxError != ""
		note := "stopped " + whenAt(t.Stopped.At)
		if t.Stopped.Why != "" {
			note += " (" + t.Stopped.Why + ")"
		}
		v.Notes = append(v.Notes, note+"; this is its record, read-only")
	}
	if cfgErr != nil {
		v.Notes = append(v.Notes, "config.yaml does not load, so seats may read unknown and actions refuse; munsu doctor names the step")
	}
	if sha, err := dir.ReadHandedIn(); err != nil {
		v.Notes = append(v.Notes, "the latest hand-in cannot be read: "+err.Error())
	} else {
		v.HandedIn = sha
	}
	if t.Run != nil {
		if v.Brief, v.BriefCut, err = t.Run.BriefText(); err != nil {
			v.Notes = append(v.Notes, "the brief cannot be read: "+oneLine(err.Error()))
		}
	}
	if v.Live {
		if t.Run != nil {
			v.SendTo = soleWriter(t.Run)
			switch err := t.Run.RoundsUp(); {
			case errors.Is(err, task.ErrRounds):
				if v.OneMore, err = t.Run.HandInSha(); err == nil {
					break
				}
				fallthrough
			case err != nil:
				v.Notes = append(v.Notes, "the review rounds cannot be read: "+oneLine(err.Error()))
			}
		}
		if v.Blocked, err = task.BlockedHandin(e, t.ID, t.UUID); err != nil {
			v.Notes = append(v.Notes, "a hand-in the checks may hold back cannot be read: "+oneLine(err.Error()))
		}
	}
	var repair *formula.RepairStatus
	if v.Live && t.Run != nil && t.Run.Workflow != "" {
		d, p, note := s.awaiting(e, t.Run.Workflow, t.ID, t.UUID, v.HandedIn)
		repair = p
		if len(d) > 0 {
			v.Decide = d[0].Step
		}
		if note != "" {
			v.Notes = append(v.Notes, note)
		}
	}
	for _, o := range t.Observed {
		v.Observed = append(v.Observed, observedRow{Name: o.Name, Adapter: o.Adapter, State: o.State, Tone: map[string]string{task.ObsLive: "quiet", task.ObsGone: "bad", task.ObsUnknown: "warn"}[o.State],
			Where: o.Where, Cwd: o.Cwd, PID: o.PID, Note: o.Error})
	}
	for _, n := range []string{t.SeatsUnreadable, t.ObservedUnreadable, t.RoundsUnreadable, t.UnreviewedUnreadable, t.AllDeadNext} {
		if n != "" {
			v.Notes = append(v.Notes, n)
		}
	}
	if snap.WatcherNote != "" {
		v.Notes = append(v.Notes, snap.WatcherNote+"; "+snap.WatcherStep)
	}
	if v.Live {
		c := liveCard(e, t)
		c.Decide = v.Decide
		c.failed(v.Blocked, repair)
		v.Undone, v.Repair, v.Failed = c.undone(), c.Repair, c.Lane == laneChanges
	}
	for _, sv := range t.Seats {
		row := seatRow{Name: sv.Name, Role: sv.Role, Harness: sv.Harness, State: string(sv.State), Tone: seatTone(sv.State), Tree: sv.Tree, Branch: sv.Branch}
		if st, err := dir.Seat(sv.Name).Seat(); err == nil {
			row.Provider = st.Provider
		}
		for _, n := range []string{sv.Unreadable, sv.Attention, sv.Exit, sv.ExitUnreadable, sv.DeadStep, sv.EndStep} {
			if n != "" {
				row.Notes = append(row.Notes, n)
			}
		}
		switch {
		case sv.Hold && task.HeldByWorkbench(dir, sv.Name) && s.terms.typing(t.ID, sv.Name):
			row.Notes = append(row.Notes, "on hold by the workbench while the lead types in its terminal; it comes off when the typing stops")
		case sv.Hold:
			row.Notes = append(row.Notes, "on hold: munsu hold --off "+t.ID+"/"+sv.Name)
		}
		v.Seats = append(v.Seats, row)
	}
	for i, rd := range t.Rounds {
		row := roundRow{N: rd.N, Sha: rd.Sha, Outcome: string(rd.Outcome), Tone: outcomeTone(rd.Outcome)}
		latest := i == len(t.Rounds)-1
		for _, rs := range rd.Reasons {
			row.Verdicts = append(row.Verdicts, verdictRow{Seat: rs.Seat, Verdict: string(rs.Verdict), Text: rs.Text, Dismissed: rs.Dismissed,
				Unreadable: rs.Unreadable, Dismissable: v.Live && latest && rd.Outcome == taskdir.RoundFail && rs.Verdict == taskdir.VerdictFail && rs.Dismissed == ""})
		}
		v.Rounds = append(v.Rounds, row)
	}
	return v, nil
}

// Next is the line the task page leads with: what a live task waits on, or the lead's next
// action, from its latest hand-in and round; "" for a stopped task.
func (v detailView) Next() string {
	if !v.Live {
		return ""
	}
	if len(v.Undone) == 0 {
		return v.step()
	}
	lead := strings.Join(v.Undone, ", ") + " exited: restart it under Inspect, below."
	switch {
	case v.Decide != "" || v.Repair == "" && (v.Blocked != nil || v.Failed): // the tree's order
		return strings.TrimSpace(v.step() + " " + lead)
	case v.Unreviewed == "" && len(v.Rounds) == 0:
		return lead
	}
	return lead + " " + v.step()
}

func (v detailView) step() string {
	// No hand-in was taken since it, so it is the newest thing to act on.
	if b := v.Blocked; b != nil {
		if v.Repair != "" {
			return upperFirst(b.Why()) + ". munsu repairs it, " + v.Repair + "."
		}
		return upperFirst(b.Why()) + ". Send the writer what to fix, then it hands in a new commit."
	}
	if v.Decide != "" {
		if v.Asked {
			return ""
		}
		return "Step " + v.Decide + " of a workflow awaits your decision on " + short(v.HandedIn) + ": read its diff and checks, then approve or reject it."
	}
	if n := len(v.Rounds); v.Repair != "" && n > 0 {
		return "Round " + strconv.Itoa(v.Rounds[n-1].N) + " failed on " + short(v.Rounds[n-1].Sha) + ": munsu repairs it, " + v.Repair + "."
	}
	if v.OneMore != "" {
		return "The task's review rounds are used up: read the findings on " + short(v.OneMore) + ", then allow one more round, dismiss a FAIL that is wrong, or stop the task."
	}
	if v.Unreviewed != "" {
		return "Hand-in " + short(v.Unreviewed) + " is unreviewed: read its diff and checks, then open a review round."
	}
	if len(v.Rounds) == 0 {
		return "No hand-in yet: steer a seat from its terminal, or send it a message."
	}
	rd := v.Rounds[len(v.Rounds)-1]
	at := "Round " + strconv.Itoa(rd.N) + " "
	switch taskdir.Outcome(rd.Outcome) {
	case taskdir.RoundOpen:
		return at + "is open on " + short(rd.Sha) + ": its readers are reviewing it."
	case taskdir.RoundPass:
		return at + "passed on " + short(rd.Sha) + ": integrate it, then stop the task."
	case taskdir.RoundStalled:
		return at + "stalled on " + short(rd.Sha) + ": read why below, then open another review round."
	case taskdir.RoundFail:
		for _, vd := range rd.Verdicts {
			if vd.Dismissable {
				return at + "failed on " + short(rd.Sha) + ": read each FAIL below, then dismiss it or send the writer what to fix."
			}
		}
		return at + "failed on " + short(rd.Sha) + ": send the writer what to fix, then review its next hand-in."
	}
	return ""
}

// Sig is what the task page's outcomes answer to: its state, hand-ins, rounds and dismissals,
// not its seats' passing states. The page clears an outcome it shows once Sig changes.
func (v detailView) Sig() string {
	var b strings.Builder
	b.WriteString(v.State + " " + v.Unreviewed + " " + v.HandedIn)
	for _, rd := range v.Rounds {
		b.WriteString(" " + strconv.Itoa(rd.N) + ":" + rd.Outcome)
		for _, vd := range rd.Verdicts {
			if vd.Dismissed != "" {
				b.WriteString("," + vd.Seat)
			}
		}
	}
	return b.String()
}

// stateTrigger is when the task page refreshes its state: on each journal event, and for a live
// task every few seconds too, for what the journal does not record, such as a seat that died.
func stateTrigger(live bool) string {
	if live {
		return "journal from:body delay:500ms, every 10s"
	}
	return "journal from:body delay:500ms"
}

// Href is the page's own path, the run it pins kept.
func (v detailView) Href() string { return pinned("/tasks/"+url.PathEscape(v.ID), v.Pin) }

// Inbox is the lead inbox the page shows: a live task's, or that of the stopped run it is of.
func (v detailView) Inbox() string {
	uuid := v.UUID
	if v.Live {
		uuid = ""
	}
	return pinned("/tasks/"+v.ID+"/inbox", uuid)
}

// Handin is the path of the page's hand-in sha, of the run it pins.
func (v detailView) Handin(sha string) string {
	return pinned("/tasks/"+url.PathEscape(v.ID)+"/handin/"+url.PathEscape(sha), v.Pin)
}

// pinned is path with the run uuid as its ?uuid=, path itself for no uuid.
func pinned(path, uuid string) string {
	if uuid == "" {
		return path
	}
	return path + "?" + url.Values{"uuid": {uuid}}.Encode()
}

// Addresses are the send targets the task page's form offers: each seat, then the lead.
func (v detailView) Addresses() []string {
	out := make([]string, 0, len(v.Seats)+1)
	for _, s := range v.Seats {
		out = append(out, v.ID+"/"+s.Name)
	}
	return append(out, v.ID+"/"+taskdir.Lead)
}

// eventKinds are the journal's event kinds, which the page's stream listens for by name.
var eventKinds = strings.Join(taskdir.EventKinds, " ")

func seatTone(s snapshot.SeatState) string {
	switch s {
	case snapshot.SeatAlive:
		return "live"
	case snapshot.SeatDead:
		return "bad"
	case snapshot.SeatUnknown, snapshot.SeatUnreadable:
		return "warn"
	}
	return "quiet"
}

// verdictTone is a verdict's pill: a dismissed FAIL no longer counts against the round.
func verdictTone(v, dismissed string) string {
	switch {
	case dismissed != "":
		return "quiet"
	case v == string(taskdir.VerdictPass):
		return "live"
	case v == string(taskdir.VerdictFail):
		return "bad"
	}
	return "warn"
}

func outcomeRole(kind string) string {
	if kind == kindDone {
		return "status"
	}
	return "alert"
}

func outcomeTone(o taskdir.Outcome) string {
	switch o {
	case taskdir.RoundPass:
		return "live"
	case taskdir.RoundFail:
		return "bad"
	case taskdir.RoundStalled:
		return "warn"
	}
	return "quiet"
}

// warnings collects what a task function warns of while it runs for one request.
type warnings struct {
	mu    sync.Mutex
	lines []string
}

func (ws *warnings) add(s string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.lines = append(ws.lines, s)
}

func (ws *warnings) all() []string {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return append([]string(nil), ws.lines...)
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
