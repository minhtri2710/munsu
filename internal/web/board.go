package web

import (
	"cmp"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// The board's lanes, in the order work moves through them: a queued start that is no run yet,
// a run with no hand-in waiting, a hand-in the watcher is checking or a passed round whose
// required checks are not green, a hand-in no round has judged or a round still open, a round
// that failed, a passed round whose checks are green, and one a delivery hook says it delivered.
const (
	laneQueued    = "queued"
	laneRunning   = "running"
	laneChecking  = "checking"
	laneReview    = "review"
	laneChanges   = "changes"
	laneReady     = "ready"
	laneDelivered = "delivered"
)

type laneDef struct{ Key, Title string }

var lanes = []laneDef{
	{laneQueued, "Queued or blocked"},
	{laneRunning, "In progress"},
	{laneChecking, "Checking"},
	{laneReview, "In review"},
	{laneChanges, "Changes requested"},
	{laneReady, "Ready"},
	{laneDelivered, "Delivered"},
}

// archivePage is how many stopped runs one page of the board's archive shows.
const archivePage = 15

// card is a queued start or a live run as its lane shows it. State is what the run's records
// say put it in its lane; Hints are what may need a look but settle nothing, such as a seat's
// state; Warn is what of its records cannot be read. One the lane was read from keeps the card out
// of ready and delivered.
type card struct {
	ID, UUID, Project, Layout, Lane string
	// Name is a workflow task's formula and step, "" to show ID.
	Name string
	// Blocked says which hand-in of a live run required checks hold back, "" for none.
	Blocked string
	// Decide says which decision of a workflow a live run awaits, "" for none.
	Decide string
	// Repair is how munsu repairs the failed round or Blocked itself, "" when that waits on the lead.
	Repair string
	// Queued is a start the queue holds, which is no run yet: QState is its queue state.
	Queued    bool
	QState    string
	State     string
	Tone      string
	Sha       string
	Harnesses []string
	Hints     []string
	Warn      []string
	// Round is the latest round, 0 for none, and Outcome its outcome; Tally counts its verdicts.
	Round   int
	Outcome string
	Tally   tally
	// Gate is the required-checks state of Sha, "" when the card has no sha.
	Gate  task.GateState
	Seats []seatCard
	// Chat is the chat whose agent leads it, "" for none. chatReads is whether that chat is open, so
	// that its agent, not the Human, is woken for the mail to the lead.
	Chat      string
	chatReads bool
	// run is the live run the card is of, nil for a queued start.
	run *snapshot.Task
}

// tally counts a round's readers by verdict; Pending have none yet and Unreadable cannot be read.
type tally struct{ Pass, Fail, Dismissed, Absent, Pending, Unreadable int }

// seatCard is a seat of a live run as the agents page shows it.
type seatCard struct {
	Name, Role, Harness, State, Tone string
	Hold                             bool
	Unacked                          int
	// Notes are its attention, exit and steps, and what of it cannot be read.
	Notes []string
}

// Handin is the path of the card's sha as its run handed it in.
func (c card) Handin() string {
	return pinned("/tasks/"+url.PathEscape(c.ID)+"/handin/"+url.PathEscape(c.Sha), c.UUID)
}

// Seat is the path of seat s of the card's task, with rest after it.
func (c card) Seat(s, rest string) string {
	return "/tasks/" + url.PathEscape(c.ID) + "/seats/" + url.PathEscape(s) + "/" + rest
}

// Verdicts is the tally as one line, "" for a round no reader is counted in.
func (t tally) Verdicts() string {
	var out []string
	for _, n := range []struct {
		n    int
		what string
	}{{t.Pass, "pass"}, {t.Fail, "fail"}, {t.Dismissed, "dismissed"}, {t.Absent, "absent"}, {t.Pending, "pending"}, {t.Unreadable, "unreadable"}} {
		if n.n > 0 {
			out = append(out, strconv.Itoa(n.n)+" "+n.what)
		}
	}
	return strings.Join(out, " · ")
}

type laneView struct {
	laneDef
	Cards []card
}

type statView struct {
	Tasks, Seats, Needs, Queued int
	// Spent is what the live runs' headless seats spent, as spentStat reads it.
	Spent string
}

// label is what a person reads for the card's task.
func (c card) label() string { return cmpOr(c.Name, c.ID) }

type filters struct{ Project, Lane, Harness string }

// At is page path with the filters as its query.
func (f filters) At(path string) string {
	q := url.Values{}
	for k, v := range map[string]string{"project": f.Project, "lane": f.Lane, "harness": f.Harness} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

func (f filters) On() bool { return f != filters{} }

func (f filters) keep(c card) bool {
	return (f.Project == "" || c.Project == f.Project) && (f.Lane == "" || c.Lane == f.Lane) &&
		(f.Harness == "" || slices.Contains(c.Harnesses, f.Harness))
}

type archivedRow struct {
	ID, UUID, Href, Project, Layout, At, Why, Unreadable string
	// Shown is At as a page shows a time.
	Shown string
}

// boardView is the Mission Control page: one read of the home, as munsu ls and munsu queue
// read it, cut into counts, the watcher's health, the runs and lanes.
type boardView struct {
	Watcher, WatcherNote, WatcherStep string
	Stats                             statView
	// Other is what waits that is of no live task.
	Other       []string
	StoppedMail []heldMail
	Lanes       []laneView
	// Cards is every card, unfiltered, which the filtered counts are of.
	Cards               []card
	Filters             filters
	Projects, Harnesses []string
	// QueueNote is why the queue cannot be read, which leaves the queued lane short.
	QueueNote string
	// Skipped counts the tasks/ dirs whose task does not load, which no lane shows.
	Skipped int
	// Archive is a page of stopped runs, newest first; only a whole page load reads it.
	Archive                 []archivedRow
	ArchiveOff, ArchiveMore int
	ArchiveNote             string
	Paged                   bool
	// Runs is Cards as the tree shows them, Awaiting the workflow steps and results that await a decision and
	// RunsNote why the workflow runs do not read; set with the archive.
	Runs     []treeRun
	Awaiting int
	// Results are the runs whose result awaits the Human's approval, which no live task shows.
	Results  []resultNeed
	Names    map[string]string
	RunsNote string
	runs     []formula.Listed
}

// resultNeed is a run whose result awaits approval, and the way to it.
type resultNeed struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Href string `json:"href"`
	Text string `json:"text"`
	// Chat is the chat whose agent leads the run, "" for none.
	Chat string `json:"chat"`
}

// ArchiveHref is the overview at archive offset off.
func (v boardView) ArchiveHref(off int) string {
	if off == 0 {
		return "/tasks#archive"
	}
	return "/tasks?stopped=" + strconv.Itoa(off) + "#archive"
}

// reviewed is whether c is a run the review center lists: one with a hand-in in checks, in
// review or judged.
func reviewed(c card) bool { return !c.Queued && (c.Sha != "" || c.Lane != laneRunning) }

// Reviews are the runs the review center lists, filtered, in lane order; all counts them
// unfiltered.
func (v boardView) Reviews() (shown []card, all int) {
	for _, l := range v.Lanes {
		for _, c := range l.Cards {
			if reviewed(c) {
				shown = append(shown, c)
			}
		}
	}
	for _, c := range v.Cards {
		if reviewed(c) {
			all++
		}
	}
	return shown, all
}

// agentRow is a seat with the card of its run.
type agentRow struct {
	Card card
	Seat seatCard
}

// Agents are the seats of the filtered live runs, by task, a harness filter keeping only the
// seats it names; all counts every live run's seats.
func (v boardView) Agents() (shown []agentRow, all int) {
	for _, c := range v.Cards {
		all += len(c.Seats)
		if !v.Filters.keep(c) {
			continue
		}
		for _, sc := range c.Seats {
			if v.Filters.Harness == "" || sc.Harness == v.Filters.Harness {
				shown = append(shown, agentRow{c, sc})
			}
		}
	}
	return shown, all
}

// home is the overview: counts, what waits on the Human and a page of stopped runs.
func (s *server) home(w http.ResponseWriter, r *http.Request) {
	if v, ok := s.read(w, r, "Overview", "/tasks", true); ok {
		s.render(w, r, http.StatusOK, homePage(v))
	}
}

// reviews is the review center: each run with a hand-in, its sha, round, verdicts and checks.
func (s *server) reviews(w http.ResponseWriter, r *http.Request) {
	if v, ok := s.read(w, r, "Reviews", "/reviews", false); ok {
		s.render(w, r, http.StatusOK, reviewsPage(v))
	}
}

// agents is every seat of the live runs: its state, attention, exit and hold.
func (s *server) agents(w http.ResponseWriter, r *http.Request) {
	if v, ok := s.read(w, r, "Agents", "/agents", false); ok {
		s.render(w, r, http.StatusOK, agentsPage(v))
	}
}

// read is the board as page title at path reads it, from the request's filters; with archive,
// a page of stopped runs too. It answers a bad filter
// or a board that does not load itself, and then is not ok.
func (s *server) read(w http.ResponseWriter, r *http.Request, title, path string, archive bool) (boardView, bool) {
	q := r.URL.Query()
	f := filters{Project: q.Get("project"), Lane: q.Get("lane"), Harness: q.Get("harness")}
	if f.Lane != "" && !slices.ContainsFunc(lanes, func(l laneDef) bool { return l.Key == f.Lane }) {
		s.respond(w, r, http.StatusBadRequest, title, path, bad("lane "+strconv.Quote(f.Lane)+" is not a lane of the board", "pick one from the page's filter"))
		return boardView{}, false
	}
	off := 0
	if p := q.Get("stopped"); p != "" && archive {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			s.respond(w, r, http.StatusBadRequest, title, path, bad("stopped="+strconv.Quote(p)+" is not a page of stopped runs", "follow the archive's Newer and Older links"))
			return boardView{}, false
		}
		off = n
	}
	e, cfgErr := s.cfg.Load()
	if cfgErr != nil {
		s.cfg.Log.Printf("web: config for %s: %v", path, cfgErr)
		e = task.Env{Home: s.cfg.Home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, cfgErr }}
	}
	v, err := s.board(e, cfgErr, f, archive, off)
	if err != nil {
		s.cfg.Log.Printf("web: read the board for %s: %v", path, err)
		s.render(w, r, http.StatusInternalServerError, errorPage(title, "The task board did not load; see munsu serve logs."))
		return boardView{}, false
	}
	return v, true
}

// board reads the home once: the live tasks as munsu ls --compact does, then of each the
// hand-ins the watcher holds, its passed rounds, the required-checks record of the sha in
// question and its delivery records; the queue as munsu queue does; and with archive a page
// of stopped runs from tasks/.done's index. It reads no pane screen.
func (s *server) board(e task.Env, cfgErr error, f filters, archive bool, off int) (boardView, error) {
	snap, err := snapshot.Build(e, snapshot.In{CfgErr: cfgErr, ConfigStep: "config.yaml does not load, so seats may read unknown and the queue and checks cannot be read; munsu doctor names the step",
		Compact: true, ServiceStep: func(string, beat.Beat) string { return watcherStep }}, "", "")
	if err != nil {
		return boardView{}, err
	}
	v := boardView{Watcher: snap.Watcher, WatcherNote: snap.WatcherNote, WatcherStep: snap.WatcherStep, Filters: f, Paged: archive}
	for _, k := range snap.Skipped {
		if k.Dir != e.Home.Done() {
			v.Skipped++
		}
	}
	runs, _, runsErr := formula.Runs(e, workflowsShown)
	v.Names, v.runs = namesOf(runs), runs
	repairs := repairsOf(runs)
	// Said once each: the page draws the watcher's step beside its note, counts the task dirs
	// that do not load in a notice of its own, and draws stopped runs' mail apart.
	said := snap
	said.WatcherStep, said.StoppedMail, said.Skipped = "", nil, nil
	for _, k := range snap.Skipped {
		if k.Dir == e.Home.Done() {
			said.Skipped = append(said.Skipped, k)
		}
	}
	v.StoppedMail = heldMails(snap.StoppedMail, v.Names)
	for _, n := range snapshot.Needs(said) {
		// What a live task waits for is in Runs.
		if n.Task == "" {
			v.Other = append(v.Other, n.Line)
		}
	}
	v.Stats.Spent = spentStat(snap.Tasks)
	var cards []card
	for _, t := range snap.Tasks {
		if t.State != "live" {
			continue
		}
		v.Stats.Tasks++
		for _, sv := range t.Seats {
			if sv.State == snapshot.SeatAlive {
				v.Stats.Seats++
			}
		}
		c := liveCard(e, t)
		c.Name = v.Names[t.UUID]
		b, err := task.BlockedHandin(e, t.ID, t.UUID)
		if err != nil {
			c.Warn = append(c.Warn, "a hand-in the checks may hold back cannot be read: "+oneLine(err.Error()))
		}
		c.failed(b, repairs[t.UUID])
		cards = append(cards, c)
	}
	if cfgErr != nil {
		v.QueueNote = "config.yaml does not load, so the queue cannot be read"
	} else if q, qerr := task.Queue(e); qerr != nil {
		v.QueueNote = "the queue cannot be read: " + oneLine(qerr.Error())
	} else {
		for _, k := range q {
			v.Stats.Queued++
			c := queuedCard(k)
			c.Name = v.Names[k.Workflow]
			cards = append(cards, c)
		}
	}
	projects, harnesses := map[string]bool{}, map[string]bool{}
	for _, c := range cards {
		projects[c.Project] = true
		for _, h := range c.Harnesses {
			harnesses[h] = true
		}
	}
	if e.Config != nil {
		for p := range e.Config.Projects {
			projects[p] = true
		}
	}
	delete(projects, "")
	v.Projects, v.Harnesses = slices.Sorted(maps.Keys(projects)), slices.Sorted(maps.Keys(harnesses))
	slices.SortFunc(cards, func(a, b card) int { return cmp.Compare(a.ID, b.ID) })
	v.Cards = cards
	// The overview and the tree, which also read the archive, show the same tasks that wait.
	if archive {
		v.Runs, v.Results, v.Awaiting, v.RunsNote = s.runsOf(e, cards, runs, runsErr)
		v.Stats.Needs = len(v.Results)
		for _, r := range v.Runs {
			if len(r.Needs) > 0 {
				v.Stats.Needs++
			}
		}
	}
	for _, l := range lanes {
		lv := laneView{laneDef: l}
		for _, c := range cards {
			if c.Lane == l.Key && f.keep(c) {
				lv.Cards = append(lv.Cards, c)
			}
		}
		v.Lanes = append(v.Lanes, lv)
	}
	if archive {
		page, more, aerr := task.Archive(e, off, archivePage)
		if aerr != nil {
			v.ArchiveNote = "tasks/.done cannot be read: " + oneLine(aerr.Error())
		}
		v.ArchiveOff = off
		if more {
			v.ArchiveMore = off + archivePage
		}
		for _, a := range page {
			// The live tasks were read first, so a run that stopped since is in both.
			if a.UUID != "" && slices.ContainsFunc(cards, func(c card) bool { return c.UUID == a.UUID }) {
				continue
			}
			row := archivedRow{ID: a.ID, UUID: a.UUID, Project: a.Project, Layout: a.Layout, At: a.At.Format(time.RFC3339), Shown: when(a.At), Why: a.Why}
			if a.Err != nil {
				row.Unreadable = oneLine(a.Err.Error())
			} else {
				row.Href = "/tasks/" + url.PathEscape(a.ID) + "?" + url.Values{"uuid": {a.UUID}}.Encode()
			}
			v.Archive = append(v.Archive, row)
		}
	}
	return v, nil
}

func queuedCard(k task.QueueItem) card {
	c := card{ID: k.ID, Project: k.Project, Lane: laneQueued, Queued: true, QState: string(k.State), Tone: "quiet", Chat: k.Chat}
	if k.Harness != "" {
		c.Harnesses = []string{k.Harness}
	}
	switch k.State {
	case task.QueueReady:
		c.State = "waits for the watcher to start it"
	case task.QueueStarting:
		c.State = "the watcher is starting it"
	case task.QueueFailed:
		c.State, c.Tone = "its start failed", "bad"
	case task.QueueBlocked:
		c.State = "waits: " + strings.Join(k.Blocked, "; ")
		if k.Stuck {
			c.State, c.Tone = "never starts by itself: "+strings.Join(k.Blocked, "; "), "warn"
		}
	}
	if len(k.After) > 0 {
		c.Hints = append(c.Hints, "after "+strings.Join(k.After, ", "))
	}
	if k.State != task.QueueBlocked {
		c.Warn = append(c.Warn, k.Blocked...)
	}
	return c
}

// liveCard puts live task t in its lane from its records, newest first: a hand-in the watcher
// holds, then the latest hand-in no round judged, then the latest round. A passed round is ready
// only while its required checks are green on its exact sha, and delivered only when a delivery
// record of this run says that sha is; a record that cannot be read never counts as either.
func liveCard(e task.Env, t snapshot.Task) card {
	c := card{ID: t.ID, UUID: t.UUID, Project: t.Project, Layout: t.Layout, Lane: laneRunning, Tone: "quiet", run: &t}
	if c.Chat = task.ChatOf(t.Lead); c.Chat != "" {
		ch, err := task.LoadChat(e.Home, c.Chat)
		c.chatReads = err == nil && ch.Closed.IsZero()
	}
	c.lane(e, t)
	if c.Sha != "" && t.Run != nil && c.Gate == "" {
		c.Gate = t.Run.Gate(e, c.Sha).State
	}
	if n := len(t.Rounds); n > 0 {
		rd := t.Rounds[n-1]
		c.Round, c.Outcome = rd.N, string(rd.Outcome)
		if t.Run != nil {
			c.Tally.Pending = len(t.Run.Readers(rd.N))
		}
		for _, rs := range rd.Reasons {
			switch {
			case rs.Unreadable != "":
				c.Tally.Unreadable++
			case rs.Dismissed != "":
				c.Tally.Dismissed++
			case rs.Verdict == taskdir.VerdictPass:
				c.Tally.Pass++
			case rs.Verdict == taskdir.VerdictFail:
				c.Tally.Fail++
			default:
				c.Tally.Absent++
			}
		}
		c.Tally.Pending = max(0, c.Tally.Pending-len(rd.Reasons))
	}
	return c
}

// lane puts c, the card of live task t, in its lane from its records, newest first: a hand-in the
// watcher holds, then the latest hand-in no round judged, then the latest round. A passed round
// is ready only while its required checks are green on its exact sha, and delivered only when a
// delivery record of this run says that sha is; a record that cannot be read never counts as
// either.
func (c *card) lane(e task.Env, t snapshot.Task) {
	alive, total := 0, 0
	for _, sv := range t.Seats {
		if sv.Harness != "" && !slices.Contains(c.Harnesses, sv.Harness) {
			c.Harnesses = append(c.Harnesses, sv.Harness)
		}
		if sv.State == snapshot.SeatRetired {
			continue
		}
		c.Seats = append(c.Seats, seatOf(sv))
		if sv.State == snapshot.SeatEnded {
			continue
		}
		total++
		if sv.State == snapshot.SeatAlive {
			alive++
		}
		if sv.Attention != "" {
			c.Hints = append(c.Hints, sv.Name+" needs you: "+sv.Attention)
		}
	}
	slices.Sort(c.Harnesses)
	if total > 0 {
		c.Hints = append([]string{strconv.Itoa(alive) + " of " + strconv.Itoa(total) + " seats alive"}, c.Hints...)
	}
	if t.AllDead {
		c.Hints = append(c.Hints, "every seat reads dead at once")
	}
	for _, w := range []string{t.SeatsUnreadable, t.RoundsUnreadable, t.UnreviewedUnreadable} {
		if w != "" {
			c.Warn = append(c.Warn, w)
		}
	}
	tk := t.Run
	if pending, warn := held(tk, t.Seats); pending != "" || warn != "" {
		if warn != "" {
			c.Warn = append(c.Warn, warn)
		}
		if pending != "" {
			c.Lane, c.State, c.Tone = laneChecking, pending, "notice"
			return
		}
	}
	if t.RoundsUnreadable != "" || t.UnreviewedUnreadable != "" {
		c.State, c.Tone = "its hand-in and rounds cannot be read, so its lane is unknown", "warn"
		return
	}
	if t.Unreviewed != "" {
		c.Lane, c.Sha, c.Tone = laneReview, t.Unreviewed, "warn"
		c.State = "hand-in " + short(t.Unreviewed) + " is unreviewed"
		g := tk.Gate(e, t.Unreviewed)
		if c.Gate = g.State; !g.Green() {
			c.Warn = append(c.Warn, gateLine(g))
		}
		return
	}
	if len(t.Rounds) == 0 {
		c.State = "no hand-in yet"
		return
	}
	rd := t.Rounds[len(t.Rounds)-1]
	c.Sha = rd.Sha
	at := "round " + strconv.Itoa(rd.N) + " "
	switch rd.Outcome {
	case taskdir.RoundOpen:
		c.Lane, c.State, c.Tone = laneReview, at+"is open on "+short(rd.Sha), "notice"
	case taskdir.RoundStalled:
		c.Lane, c.State, c.Tone = laneReview, at+"stalled on "+short(rd.Sha)+": open another round", "warn"
	case taskdir.RoundFail:
		c.Lane, c.State, c.Tone = laneChanges, at+"failed on "+short(rd.Sha), "bad"
	case taskdir.RoundPass:
		c.Lane, c.State, c.Tone = passed(e, tk, rd, c)
	default:
		c.State, c.Tone = at+"reads "+string(rd.Outcome), "warn"
	}
}

// failed puts b, the hand-in checks hold back, over what c's rounds say, as the newest thing of the
// run, its lane kept; then how munsu repairs what failed, where p is a repair of it that acts.
func (c *card) failed(b *task.Blocked, p *formula.RepairStatus) {
	fixes := c.Lane == laneChanges
	if b != nil {
		c.Blocked, c.State = b.Why(), b.Why()
		fixes = p != nil && p.Sha == b.Sha
	}
	if fixes && p.Acting() {
		c.Repair = repairLine(p)
		c.State, c.Tone = c.State+"; munsu repairs it: "+c.Repair, "notice"
	}
}

// seatOf is seat sv as the agents page shows it.
func seatOf(sv snapshot.Seat) seatCard {
	sc := seatCard{Name: sv.Name, Role: sv.Role, Harness: sv.Harness, State: string(sv.State), Tone: seatTone(sv.State), Hold: sv.Hold, Unacked: sv.Unacked}
	if sv.Attention != "" {
		sc.Tone = "warn"
	}
	for _, n := range []string{sv.Unreadable, sv.Attention, sv.Exit, sv.ExitUnreadable, sv.DeadStep, sv.EndStep, sv.InboxError} {
		if n != "" {
			sc.Notes = append(sc.Notes, oneLine(n))
		}
	}
	return sc
}

// passed is the lane of t whose latest round rd passed: ready while rd still passes and its
// required checks are green on rd's sha, delivered when a delivery record of t also says rd's
// sha is delivered; otherwise checking, with why on c.
func passed(e task.Env, t *task.Task, rd snapshot.Round, c *card) (lane, state, tone string) {
	at := "round " + strconv.Itoa(rd.N) + " passed on " + short(rd.Sha)
	ok, rs, err := t.Passed()
	switch {
	case err != nil:
		c.Warn = append(c.Warn, "its rounds cannot be read: "+oneLine(err.Error()))
		return laneChecking, at + ", but whether it still passes cannot be read", "warn"
	case len(rs) != rd.N || !slices.ContainsFunc(ok, func(r taskdir.Round) bool { return r.N == rd.N && r.Sha == rd.Sha }):
		return laneChanges, at + ", which a later FAIL voids", "bad"
	}
	g := t.Gate(e, rd.Sha)
	if c.Gate = g.State; !g.Green() {
		c.Warn = append(c.Warn, gateLine(g))
		return laneChecking, at + "; its required checks are " + string(g.State), "warn"
	}
	lane, state, tone = laneReady, at+": integrate it, then stop the task", "live"
	for _, d := range t.Deliveries() {
		switch {
		case d.Err != nil:
			c.Warn = append(c.Warn, "delivery "+d.Plugin+" cannot be read: "+oneLine(d.Err.Error()))
		case d.SHA != rd.Sha:
			if d.Status != "" {
				c.Hints = append(c.Hints, "delivery "+d.Plugin+" is on "+short(d.SHA)+", not "+short(rd.Sha)+": "+d.Status)
			}
		case d.Uncertain || d.InFlight:
			c.Hints = append(c.Hints, "delivery "+d.Plugin+": "+cmp.Or(d.Status, "an attempt is in flight"))
		case d.Complete:
			lane, state = laneDelivered, at+"; "+d.Plugin+" delivered it"
			if d.Status != "" {
				c.Hints = append(c.Hints, d.Plugin+": "+d.Status)
			}
		case d.Status != "":
			c.Hints = append(c.Hints, "delivery "+d.Plugin+": "+d.Status)
		}
	}
	return lane, state, tone
}

// held is what of t's hand-ins the watcher holds: a hand-in munsu done wrote and the watcher
// has not taken, or one it took and has not answered, which it checks or waits on a done hook
// for; warn is why a writer's hand-ins cannot be read.
func held(t *task.Task, seats []snapshot.Seat) (pending, warn string) {
	for _, sv := range seats {
		// A reader hands in a verdict, which the round counts, not a commit.
		if t == nil || sv.Role == "" || t.Layout.Roles[sv.Role].Access == "read" {
			continue
		}
		n, err := t.SeatDir(sv.Name).Pending()
		switch {
		case err != nil:
			warn = cmp.Or(warn, sv.Name+"'s hand-ins cannot be read: "+oneLine(err.Error()))
		case len(sv.HandinWaits) > 0:
			hw := sv.HandinWaits[0]
			pending = cmp.Or(pending, sv.Name+"'s hand-in waits on plugin "+hw.Plugin+"'s done hook")
		case n > 0:
			pending = cmp.Or(pending, "the watcher checks "+sv.Name+"'s hand-in")
		case sv.HandinQueued:
			pending = cmp.Or(pending, sv.Name+" handed in; the watcher has not taken it yet")
		}
		if sv.HandinWaitsUnreadable != "" {
			warn = cmp.Or(warn, sv.Name+": "+sv.HandinWaitsUnreadable)
		}
	}
	return pending, warn
}

func gateLine(g task.Gate) string {
	if g.Err != nil {
		return oneLine(g.Err.Error())
	}
	return "required checks " + string(g.State)
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func watcherTone(state string) string {
	switch state {
	case beat.WatcherReady:
		return "live"
	case beat.WatcherStarting:
		return "notice"
	case beat.WatcherStopped:
		return "bad"
	}
	return "warn"
}

func contains(ss []string, s string) bool { return slices.Contains(ss, s) }

func cmpOr(s, or string) string { return cmp.Or(s, or) }

// title is what c's lane is called for c: a hand-in no round opened on is not yet in review.
func (c card) title() string {
	if c.Lane == laneReview && c.run != nil && c.run.Unreviewed != "" {
		return "Unreviewed"
	}
	return laneTitle(c.Lane)
}

// laneTitle is the title of lane key.
func laneTitle(key string) string {
	if i := slices.IndexFunc(lanes, func(l laneDef) bool { return l.Key == key }); i >= 0 {
		return lanes[i].Title
	}
	return key
}

// oneLine is s on one line, as a card shows an error.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// heldMail is a stopped run that holds unacked lead mail, and the way to it.
type heldMail struct {
	Text  string `json:"text"`
	Href  string `json:"href"`
	Title string `json:"title"`
}

func heldMails(held []task.Gone, names map[string]string) []heldMail {
	out := make([]heldMail, len(held))
	for i, g := range held {
		n := strconv.Itoa(g.Unacked)
		if g.Unreadable != "" {
			n += ", maybe more"
		}
		out[i] = heldMail{cmp.Or(names[g.UUID], g.Task) + " (" + n + ")", pinned("/tasks/"+url.PathEscape(g.Task), g.UUID), g.Task + ", stopped " + whenAt(g.At)}
	}
	return out
}
