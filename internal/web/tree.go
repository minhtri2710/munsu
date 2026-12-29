package web

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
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
	seatBad      = "bad"
	seatStarting = "starting"
	seatExited   = "exited"
	seatEnded    = "ended"
	seatStopped  = "stopped"
	seatUnknown  = "unknown"
)

// treeView is the workspace's tree: every live run and queued start with its seats, and the
// newest stopped runs. The browser nests them by project and parent.
type treeView struct {
	Error   string      `json:"error,omitempty"`
	Watcher treeWatcher `json:"watcher"`
	Notes   []string    `json:"notes"`
	// Mail is the stopped runs that hold unacked mail.
	Mail     []heldMail    `json:"mail"`
	Projects []string      `json:"projects"`
	Runs     []treeRun     `json:"runs"`
	Stopped  []treeStopped `json:"stopped"`
	// Inbox counts the lead's unacked messages, less those an open chat's agent reads, and Awaiting the workflow steps and results that await a decision.
	Inbox    int `json:"inbox"`
	Awaiting int `json:"awaiting"`
	// Results is the runs whose result awaits approval.
	Results []resultNeed `json:"results"`
	// More is whether stopped runs older than Stopped exist.
	More bool `json:"more"`
}

// emptyTree is a tree of nothing. Its lists, and a run's, are never null, which the browser would
// have to tell from empty.
func emptyTree(why string) treeView {
	return treeView{Error: why, Notes: []string{}, Mail: []heldMail{}, Projects: []string{}, Runs: []treeRun{}, Stopped: []treeStopped{}, Results: []resultNeed{}}
}

type treeWatcher struct {
	State string `json:"state"`
	// Note is what waits for the watcher while a task is live, Step the way to a ready one.
	Note string `json:"note,omitempty"`
	Step string `json:"step,omitempty"`
}

type treeRun struct {
	ID   string `json:"id"`
	UUID string `json:"uuid"`
	// Name is what a person reads for the run, "" to show ID.
	Name    string `json:"name"`
	Project string `json:"project"`
	Layout  string `json:"layout"`
	Parent  string `json:"parent"`
	// Chat is the chat whose agent leads the run, "" for none.
	Chat   string `json:"chat"`
	Live   bool   `json:"live"`
	Queued string `json:"queued"`
	Lane   string `json:"lane"`
	Title  string `json:"title"`
	Tone   string `json:"tone"`
	State  string `json:"state"`
	Sha    string `json:"sha"`
	// Needs is what of the run waits on the Human, each in one line.
	Needs []string `json:"needs"`
	// Lead is the seat that exited or waits, when the first of Needs says so, else "".
	Lead string `json:"lead"`
	// Mail counts the unacked messages to the lead, which are one of Needs.
	Mail     int            `json:"mail"`
	Notes    []string       `json:"notes"`
	Seats    []treeSeat     `json:"seats"`
	Observed []treeObserved `json:"observed"`
}

type treeSeat struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	Harness  string `json:"harness"`
	Headless bool   `json:"headless"`
	Gen      int    `json:"gen"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	State    string `json:"state"`
	Label    string `json:"label"`
	// Said is what the seat last reported of its work (munsu status), redacted, "" for nothing.
	Said      string `json:"said"`
	Attention string `json:"attention"`
	Hold      bool   `json:"hold"`
	Held      int    `json:"held"`
	Unacked   int    `json:"unacked"`
	// Undone: the seat exited and left work (card.undone).
	Undone bool `json:"undone"`
}

type treeObserved struct {
	Name    string `json:"name"`
	Harness string `json:"harness"`
}

type treeStopped struct {
	ID         string `json:"id"`
	UUID       string `json:"uuid"`
	Name       string `json:"name"`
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
	runs []treeRun
	// board is what the tree was read from, and work what each chat asked for since did, by it.
	board boardView
	work  map[string]chatWork
	mail  mailLines
	// moved is closed at the next treeMoved.
	moved chan struct{}
}

// mailLines is the newest unacked message to the lead of each live run, by the run's uuid, so a
// message is read once and not at every read of the tree.
type mailLines struct {
	mu   sync.Mutex
	runs map[string]mailLine
}

type mailLine struct{ name, text string }

// of is t's newest message in the inbox's words, "" when it does not read.
func (l *mailLines) of(t snapshot.Task) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if m := l.runs[t.UUID]; m.name == t.Newest {
		return m.text
	}
	m, err := t.Run.PeekLead(t.Newest)
	if err != nil {
		return ""
	}
	if l.runs == nil {
		l.runs = map[string]mailLine{}
	}
	text := strings.TrimPrefix(msgRows([]task.Message{m}, true)[0].Summary(), t.ID+"/")
	l.runs[t.UUID] = mailLine{t.Newest, text}
	return text
}

// keep drops the runs that are not among live.
func (l *mailLines) keep(live []treeRun) {
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.runs, func(uuid string, _ mailLine) bool {
		return !slices.ContainsFunc(live, func(r treeRun) bool { return r.UUID == uuid && r.Mail > 0 })
	})
}

// treeJSON is the tree, read again when the last read is older than age.
func (s *server) treeJSON(age time.Duration) json.RawMessage {
	data, _ := s.treeRead(age)
	return data
}

func (s *server) treeRead(age time.Duration) (json.RawMessage, []treeRun) {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	if s.tree.data == nil || time.Since(s.tree.at) >= age {
		v, board := s.readTree()
		b, err := json.Marshal(v)
		if err != nil {
			s.cfg.Log.Printf("web: tree: %v", err)
			b, _ = json.Marshal(emptyTree("the tree cannot be read; see the munsu serve logs"))
		}
		s.tree.data, s.tree.runs, s.tree.board, s.tree.work, s.tree.at = b, v.Runs, board, map[string]chatWork{}, time.Now()
	}
	return s.tree.data, s.tree.runs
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

func (s *server) readTree() (treeView, boardView) {
	e, cfgErr := s.cfg.Load()
	if cfgErr != nil {
		e = task.Env{Home: s.cfg.Home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, cfgErr }}
	}
	v, err := s.board(e, cfgErr, filters{}, true, 0)
	if err != nil {
		s.cfg.Log.Printf("web: read the board for the tree: %v", err)
		return emptyTree("the tasks cannot be read; see the munsu serve logs"), v
	}
	out := emptyTree("")
	out.Watcher, out.Projects, out.More = treeWatcher{State: v.Watcher, Note: v.WatcherNote}, append(out.Projects, v.Projects...), v.ArchiveMore > 0
	if v.Watcher != beat.WatcherReady {
		out.Watcher.Step = watcherStep
	}
	if v.Skipped > 0 {
		out.Notes = append(out.Notes, task.Count(v.Skipped, "task dir")+" cannot be read; munsu doctor names the step")
	}
	for _, n := range []string{v.QueueNote, v.ArchiveNote} {
		if n != "" {
			out.Notes = append(out.Notes, n)
		}
	}
	out.Notes, out.Mail = append(out.Notes, v.Other...), v.StoppedMail
	out.Runs, out.Awaiting, out.Results = append(out.Runs, v.Runs...), v.Awaiting, append(out.Results, v.Results...)
	if v.RunsNote != "" {
		out.Notes = append(out.Notes, v.RunsNote)
	}
	for _, c := range v.Cards {
		if c.run != nil && !c.chatReads {
			out.Inbox += c.run.Unacked
		}
	}
	for _, a := range v.Archive {
		out.Stopped = append(out.Stopped, treeStopped{a.ID, a.UUID, v.Names[a.UUID], a.Project, a.Shown, a.Why, a.Unreadable})
	}
	return out, v
}

// runsOf is cards as the tree shows them, each with what of it waits on the Human, and how many
// workflow steps and results await a decision, the results apart; note is why the runs do not read.
func (s *server) runsOf(e task.Env, cards []card, runs []formula.Listed, runsErr error) (out []treeRun, results []resultNeed, awaiting int, note string) {
	decide := map[string]string{}
	if runsErr != nil {
		note = "the workflow runs cannot be read, so a decision may wait unseen"
	}
	for _, l := range runs {
		if l.Err != nil {
			continue
		}
		v := workflowOf(l.Run, "")
		awaiting += v.awaiting()
		if v.Result && !v.Approved {
			results = append(results, resultNeed{v.ID, fmt.Sprintf("%.40s (%.6s)", oneLine(v.Formula), v.ID), "/workflows/" + v.ID + "#result", resultWaits, task.ChatOf(l.Run.Lead)})
		}
		for _, d := range v.Decisions {
			decide[d.UUID] = decideNeed(d)
		}
	}
	reports := turnReports(e)
	for _, c := range cards {
		if c.UUID != "" {
			c.Decide = decide[c.UUID]
		}
		r := s.treeRunOf(c, reports)
		r.Name = c.Name
		out = append(out, r)
	}
	s.tree.mail.keep(out)
	return out, results, awaiting, note
}

func decideNeed(d decisionForm) string {
	return "step " + d.Step + " of a workflow awaits your decision on " + short(d.Sha)
}

func unreviewedNeed(sha string) string { return "hand-in " + short(sha) + " is unreviewed" }

// namesOf is the workflow tasks' names, as workflowNames gives them, of the runs that read.
func namesOf(runs []formula.Listed) map[string]string {
	names := map[string]string{}
	for _, l := range runs {
		if l.Err == nil {
			workflowNames(l.Run, names)
		}
	}
	return names
}

// repairsOf is where the repair of each task step's latest attempt stands, by its uuid.
func repairsOf(runs []formula.Listed) map[string]*formula.RepairStatus {
	by := map[string]*formula.RepairStatus{}
	for _, l := range runs {
		if l.Err != nil {
			continue
		}
		for _, st := range l.Run.Steps {
			if n := len(st.Attempts); n > 0 && st.Repairing != nil {
				by[st.Attempts[n-1].UUID] = st.Repairing
			}
		}
	}
	return by
}

func repairLine(p *formula.RepairStatus) string {
	line := fmt.Sprintf("%d of %d used", p.Used, p.Max)
	if p.State != "" {
		line += ", " + p.State
	}
	if p.Note != "" {
		line += ": " + p.Note
	}
	return line
}

// workflowNames names each task attempt of run r by uuid, and the latest of a step by <run>/<step>
// too, as the queue has no uuid of it: its formula and step, the attempt past
// the first, and the run, which tell retries and runs of one formula apart.
func workflowNames(r *formula.Run, names map[string]string) {
	for _, st := range r.Steps {
		if st.Kind != "" && st.Kind != formula.KindTask {
			continue
		}
		for _, a := range st.Attempts {
			if a.UUID == "" {
				continue
			}
			name := fmt.Sprintf("%.40s · %.40s", oneLine(r.Formula), oneLine(st.ID))
			if a.N > 1 {
				name += " #" + strconv.Itoa(a.N)
			}
			names[a.UUID] = fmt.Sprintf("%s (%.6s)", name, r.ID)
			names[r.ID+"/"+st.ID] = names[a.UUID]
		}
	}
}

// turnReports remembers whether a harness reports a turn's start as well as its end.
func turnReports(e task.Env) func(harness string) bool {
	known := map[string]bool{}
	return func(h string) bool {
		if _, ok := known[h]; !ok {
			known[h] = task.ReportsTurns(e, h)
		}
		return known[h]
	}
}

// treeRunOf is the run or queued start of card c.
func (s *server) treeRunOf(c card, reports func(harness string) bool) treeRun {
	r := treeRun{ID: c.ID, UUID: c.UUID, Project: c.Project, Layout: c.Layout, Chat: c.Chat, Live: !c.Queued, Queued: c.QState, Lane: c.Lane, Title: c.title(), Tone: c.Tone,
		State: c.State, Sha: c.Sha, Needs: []string{}, Notes: append(append([]string{}, c.Hints...), c.Warn...), Seats: []treeSeat{}, Observed: []treeObserved{}}
	if c.run == nil {
		if c.Queued && c.Tone != "quiet" {
			r.Needs = append(r.Needs, c.State)
		}
		return r
	}
	exited := c.undone()
	t := *c.run
	if c.chatReads {
		t.Unacked, t.InboxError = 0, ""
	}
	r.Parent, r.Mail = t.Parent, t.Unacked
	// What of its work waits leads: a row and a card show the first alone.
	if c.Blocked != "" && c.Repair == "" {
		r.Needs = append(r.Needs, c.Blocked)
	}
	if c.Decide != "" {
		r.Needs = append(r.Needs, c.Decide)
	}
	if c.Lane == laneChanges && c.Blocked == "" && c.Repair == "" {
		r.Needs = append(r.Needs, c.State)
	}
	needs, lead := s.runNeeds(t, exited)
	if len(r.Needs) == 0 {
		r.Lead = lead
	}
	r.Needs = append(r.Needs, needs...)
	for _, sv := range c.run.Seats {
		if sv.State != snapshot.SeatRetired {
			seat := treeSeatOf(*c.run, sv, reports)
			seat.Undone = slices.Contains(exited, sv.Name)
			r.Seats = append(r.Seats, seat)
		}
	}
	names, _ := c.run.Run.ObservedNames()
	for _, n := range names {
		if o, err := c.run.Run.Observed(n); err == nil {
			r.Observed = append(r.Observed, treeObserved{n, oneLine(o.Adapter)})
		}
	}
	return r
}

// runNeeds is what of live run t waits on the Human, as snapshot.Needs finds it, in the
// workspace's words: the page has the step, so none names a command. A hold the workbench put on
// while the lead types is no one's to take off. exited are its undone seats, which come first; lead
// is the seat that exited or waits, when the first need says so.
func (s *server) runNeeds(t snapshot.Task, exited []string) (out []string, lead string) {
	for _, name := range exited {
		out = append(out, name+" exited")
	}
	if len(exited) > 0 {
		lead = exited[0]
	}
	for _, sv := range t.Seats {
		if sv.Attention != "" && sv.State != snapshot.SeatDead {
			if len(out) == 0 {
				lead = sv.Name
			}
			out = append(out, sv.Name+" needs you: "+strings.ReplaceAll(sv.Attention, "_", " "))
		}
		if sv.Hold && !s.terms.typing(t.ID, sv.Name) {
			out = append(out, sv.Name+" is on hold")
		}
		if sv.Held > 0 {
			out = append(out, sv.Name+" has "+task.Count(sv.Held, "message")+" held")
		}
		if sv.InboxError != "" {
			out = append(out, "the inbox of "+sv.Name+" cannot be read")
		}
	}
	if t.Unacked > 0 {
		n, newest := task.Count(t.Unacked, "message")+" to you", ""
		if t.Newest != "" {
			newest = s.tree.mail.of(t)
		}
		switch {
		case newest == "":
			out = append(out, n+", not acked")
		case t.Unacked == 1:
			out = append(out, newest)
		default:
			out = append(out, n+", the newest from "+newest)
		}
	}
	if t.InboxError != "" {
		out = append(out, "your inbox of it cannot be read")
	}
	if t.Unreviewed != "" {
		out = append(out, unreviewedNeed(t.Unreviewed))
	}
	return out, lead
}

// undone are the seats of live card c that exited and left work: none once its newest hand-in
// passed and nothing of it waits.
func (c card) undone() (names []string) {
	if (c.Lane == laneReady || c.Lane == laneDelivered) && c.Blocked == "" && c.Decide == "" {
		return nil
	}
	for _, sv := range c.run.Seats {
		if undone(*c.run, sv) {
			names = append(names, sv.Name)
		}
	}
	return names
}

// undone reports whether seat sv of live run t exited and left work: a reader that voted did not,
// nor a headless run that handed in. A headless seat counts once its end is recorded, since each
// of its runs ends by itself and its hand-in is taken after.
func undone(t snapshot.Task, sv snapshot.Seat) bool {
	if v, _ := verdictOf(t, sv.Name); sv.State != snapshot.SeatDead || v != "" || t.Run == nil {
		return false
	}
	if !t.Run.Headless(sv.Name) {
		return true
	}
	if sv.Exit == "" {
		return false
	}
	why, err := t.Run.WriterEnd(sv.Name, sv.Gen, proc.Ident{}, time.Now())
	return err != nil || why != ""
}

// runJSON is one run as the tree shows a live one: a stopped run, or one the tree lost since.
func (s *server) runJSON(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	pin := r.URL.Query().Get("uuid")
	e, _ := s.readEnv(r)
	snap, err := snapshot.Build(e, snapshot.In{UUID: pin, Compact: true, ServiceStep: func(string, beat.Beat) string { return watcherStep }}, id, "")
	if err == nil && len(snap.Tasks) == 0 {
		err = store.Missing(id)
	}
	if s.starting(w, id, pin, err) {
		return
	}
	if err != nil {
		status, o := s.classify(r, "Task "+id, err)
		writeJSON(w, status, o)
		return
	}
	t := snap.Tasks[0]
	// Runs that do not read name nothing, and the run shows its id.
	runs, _, _ := formula.Runs(e, workflowsShown)
	c := liveCard(e, t)
	b, err := task.BlockedHandin(e, t.ID, t.UUID)
	if err != nil {
		c.Warn = append(c.Warn, "a hand-in the checks may hold back cannot be read: "+oneLine(err.Error()))
	}
	c.failed(b, repairsOf(runs)[t.UUID])
	out := s.treeRunOf(c, turnReports(e))
	out.Name = namesOf(runs)[t.UUID]
	if t.Stopped != nil {
		out.Live, out.Lane, out.Title, out.Tone, out.Needs, out.Lead = false, "stopped", "Stopped", "quiet", []string{}, ""
		out.State = "stopped " + whenAt(t.Stopped.At)
	}
	writeJSON(w, http.StatusOK, out)
}

func treeSeatOf(t snapshot.Task, sv snapshot.Seat, reports func(harness string) bool) treeSeat {
	out := treeSeat{Name: sv.Name, Role: sv.Role, Harness: sv.Harness, Gen: sv.Gen, Attention: sv.Attention, Hold: sv.Hold, Held: sv.Held, Unacked: sv.Unacked}
	if sv.State == snapshot.SeatDead {
		out.Attention = "" // no one answers a dialog of a process that is gone
	}
	if t.Run != nil {
		ro := t.Run.Layout.Roles[sv.Role]
		out.Headless, out.Model, out.Effort = ro.Headless, ro.Model, ro.Effort
	}
	out.State, out.Label = turnState(sv, out.Headless, reports)
	out.Said = oneLine(redact.Shown(sv.Status))
	if sv.Percent != nil {
		out.Said = strings.TrimPrefix(out.Said+" · "+strconv.Itoa(*sv.Percent)+"%", " · ")
	}
	if v, dismissed := verdictOf(t, sv.Name); v != "" && out.State != seatWaiting && out.State != seatRunning {
		out.Label = "verdict: " + string(v)
		switch {
		case dismissed:
			out.Label += ", dismissed"
		case v == taskdir.VerdictPass:
			out.State = seatDone
		default:
			out.State = seatBad
		}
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
	case snapshot.SeatStopped:
		return seatStopped, "stopped with the task"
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

// verdictOf is the verdict reader seat gave in t's latest round, "" for none, and whether the lead
// dismissed it.
func verdictOf(t snapshot.Task, seat string) (v taskdir.Verdict, dismissed bool) {
	if len(t.Rounds) == 0 {
		return "", false
	}
	rs := t.Rounds[len(t.Rounds)-1].Reasons
	i := slices.IndexFunc(rs, func(r snapshot.Reason) bool { return r.Seat == seat })
	if i < 0 || rs[i].Verdict == "" || rs[i].Verdict == taskdir.VerdictAbsent {
		return "", false
	}
	return rs[i].Verdict, rs[i].Dismissed != ""
}
