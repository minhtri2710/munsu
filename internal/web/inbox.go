package web

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// msgRow is one inbox message as the inbox shows it.
type msgRow struct {
	ID, Task, From, Kind, Text, Cut string
	// Page is the page of what it is about: its task, or the formula run munsu wrote it for.
	Page  string
	Acked bool
}

// inboxView is one inbox page: the lead's mail of one task (Task set) or of every live task, or
// with Seat set a seat's inbox, which the workbench only reads.
type inboxView struct {
	Task, Seat, Title string
	// UUID is the run of Task the page was asked for, "" for the live one. Stopped is set once that
	// run is not live: its mail can be read and acked, and no more comes.
	UUID     string
	Stopped  bool
	All      bool
	Msgs     []msgRow
	Warnings []string
	// Self is the page's own path with its query, which the inbox fragment refreshes from;
	// Toggle flips whether acked messages show.
	Self, Toggle string
	// Send is the send form: To prefilled, Seats the addresses it offers.
	SendTo string
	Seats  []string
	// Fail is why the inbox could not be read, shown in place of its messages; Ended stops the
	// section refreshing, set once the task is no longer live.
	Fail  *outcome
	Ended bool
}

// Unacked are the IDs of the messages the lead may ack.
func (v inboxView) Unacked() []string {
	var ids []string
	for _, m := range v.Msgs {
		if !m.Acked && m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// Summary is the message as one short line: its sender and its text's first line.
func (m msgRow) Summary() string {
	first, _, _ := strings.Cut(strings.TrimSpace(m.Text), "\n")
	if r := []rune(first); len(r) > 80 {
		first = string(r[:79]) + "…"
	}
	return m.From + ": " + first
}

// kindTone is a message kind's pill: seat data is plain, the lead's direction live, munsu's notices
// the accent.
func kindTone(kind string) string {
	switch kind {
	case task.KindDirection:
		return "live"
	case task.KindNotice:
		return "notice"
	}
	return "quiet"
}

func msgRows(msgs []task.Message, lead bool) []msgRow {
	rows := make([]msgRow, 0, len(msgs))
	for _, m := range msgs {
		c := m.Compact()
		row := msgRow{Task: c.Task, From: c.From, Kind: c.Kind, Text: c.Text, Cut: c.Cut, Page: "/tasks/" + c.Task, Acked: m.Acked}
		if lead {
			row.ID = c.ID
		}
		// Only a run's box has the run's own ID for its uuid.
		if strings.HasPrefix(c.ID, c.Task+":") {
			row.Page = "/workflows/" + c.Task
		}
		rows = append(rows, row)
	}
	return rows
}

// inboxPaths are a page's path, of run uuid when it is set, and its flip of ?all; all includes
// acked messages.
func inboxPaths(path, uuid string, all bool) (self, toggle string) {
	q := url.Values{"all": {"1"}}
	if uuid != "" {
		q.Set("uuid", uuid)
	}
	self, toggle = pinned(path, uuid), path+"?"+q.Encode()
	if all {
		return toggle, self
	}
	return self, toggle
}

// inboxTrigger is when an inbox refreshes: by itself too while its task is live.
func inboxTrigger(stopped bool) string {
	const journal = "journal from:body delay:300ms"
	if stopped {
		return journal
	}
	return "every 5s, " + journal
}

// leadInbox is munsu inbox [<id>] --peek [--all]: the lead's mail of task {id}, or of every live
// task at /inbox. ?uuid= reads that run of id, live or stopped. Viewing acks nothing; an ack is its
// own action.
func (s *server) leadInbox(w http.ResponseWriter, r *http.Request) {
	id, uuid, path := "", r.URL.Query().Get("uuid"), "/inbox"
	if r.PathValue("id") != "" {
		var ok bool
		if id, ok = s.taskID(w, r); !ok {
			return
		}
		path = "/tasks/" + id + "/inbox"
	}
	title, back := "Inbox", "/tasks"
	if id != "" {
		title, back = "Inbox of "+id, pinned("/tasks/"+id, uuid)
	}
	all := r.URL.Query().Get("all") != ""
	v := inboxView{Task: id, UUID: uuid, Title: title, All: all}
	v.Self, v.Toggle = inboxPaths(path, uuid, all)
	ws := &warnings{}
	e, ok := s.inboxEnv(w, r, v, back, ws)
	if !ok {
		return
	}
	if uuid != "" {
		t, err := task.Load(e, id)
		v.Stopped = err != nil || t.UUID != uuid
	}
	msgs, err := task.LookInbox(e, id, uuid, all)
	if err != nil {
		s.inboxFail(w, r, e, v, back, err, ws)
		return
	}
	v.Msgs = msgRows(msgs, true)
	if id != "" && !v.Stopped {
		v.SendTo, v.Seats = s.addresses(e, id, ws)
	}
	v.Warnings = ws.all()
	s.inboxRender(w, r, v)
}

// seatInbox is munsu inbox --peek [--all] as seat {id}/{seat} runs it: its mail as it would read
// it. The workbench never acks a seat's message, which would take it from the seat.
func (s *server) seatInbox(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	if seat == taskdir.Lead {
		http.Redirect(w, r, "/tasks/"+id+"/inbox", http.StatusSeeOther)
		return
	}
	tag := id + "/" + seat
	title, back := "Inbox of "+tag, "/tasks/"+id
	all := r.URL.Query().Get("all") != ""
	v := inboxView{Task: id, Seat: seat, Title: title, All: all}
	v.Self, v.Toggle = inboxPaths("/tasks/"+id+"/seats/"+url.PathEscape(seat)+"/inbox", "", all)
	ws := &warnings{}
	e, ok := s.inboxEnv(w, r, v, back, ws)
	if !ok {
		return
	}
	t, err := task.Load(e, id)
	if err == nil {
		if _, rerr := t.Layout.SeatRole(seat); rerr != nil {
			err = &refusal.Refusal{Why: rerr.Error(), Step: "pick a seat on the task page"}
		} else {
			err = t.NotSpawned(seat)
		}
	}
	if err != nil {
		s.inboxFail(w, r, e, v, back, err, ws)
		return
	}
	// The seat's own Env reads its box as munsu inbox --peek in the seat does: no ack, no claim.
	se := e
	se.Task, se.Seat = id, seat
	msgs, err := task.Inbox(se, "", "", all, true)
	if err != nil {
		s.inboxFail(w, r, e, v, back, err, ws)
		return
	}
	_, v.Seats = s.addresses(e, id, ws)
	v.Msgs, v.SendTo = msgRows(msgs, false), tag
	v.Warnings = ws.all()
	s.inboxRender(w, r, v)
}

func (s *server) inboxRender(w http.ResponseWriter, r *http.Request, v inboxView) {
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, http.StatusOK, inboxSection(v))
		return
	}
	s.render(w, r, http.StatusOK, inboxPage(v))
}

// addresses are the send targets of task id the form offers: each of its seats, then its lead.
// A seat list that cannot be read is a warning; the form still takes any address.
func (s *server) addresses(e task.Env, id string, ws *warnings) (writer string, out []string) {
	t, err := task.Load(e, id)
	if err != nil {
		ws.add("the seats of " + id + " cannot be listed for the send form: " + err.Error())
		return "", nil
	}
	seats, err := t.Spawns()
	if err != nil {
		ws.add("not every seat of " + id + " can be listed for the send form: " + err.Error())
	}
	for _, seat := range seats {
		if t.NotSpawned(seat) == nil {
			out = append(out, id+"/"+seat)
		}
	}
	return soleWriter(t), append(out, id+"/"+taskdir.Lead)
}

// soleWriter is the address of t's one writer that is not retired, "" for none or several, which
// leaves the choice to the person, as does any seat that cannot be read: it may be a writer too.
func soleWriter(t *task.Task) (to string) {
	seats, err := t.Spawns()
	if err != nil {
		return ""
	}
	for _, n := range seats {
		st, err := t.SeatDir(n).Seat()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		if err != nil || st.Retired || t.Layout.Roles[st.Role].Access == "read" {
			continue
		}
		if to != "" {
			return ""
		}
		to = t.ID + "/" + n
	}
	return to
}

// ack is munsu inbox [<id> [--uuid U]] --ack ID...: the lead acks messages its inbox listed, in the
// lead box of the posted task or run, or of any live task.
func (s *server) ack(w http.ResponseWriter, r *http.Request) {
	const title = "Ack messages"
	back := "/inbox"
	if !s.form(w, r, title, back) {
		return
	}
	id, uuid, ids := field(r, "task"), field(r, "uuid"), r.PostForm["id"]
	if id != "" {
		back = pinned("/tasks/"+id+"/inbox", uuid)
		var rf *refusal.Refusal
		if err := task.ValidateID(id); errors.As(err, &rf) {
			s.respond(w, r, http.StatusBadRequest, title, "/inbox", bad(rf.Why, rf.Step))
			return
		}
	}
	if len(ids) == 0 {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("an ack names the messages it acks", "ack from a message in the inbox"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	// The lines name each message as the inbox showed it, by sender and first line, not by its id.
	shown := map[string]string{}
	if msgs, err := task.Inbox(e, id, uuid, true, true); err == nil {
		for _, m := range msgRows(msgs, true) {
			shown[m.ID] = m.Summary()
		}
	}
	done, err := task.Ack(e, id, uuid, ids)
	var lines []line
	for _, d := range done {
		text := "acked"
		if d.Before {
			text = "acked before"
		}
		lines = append(lines, line{Subject: text, Text: cmp.Or(shown[d.ID], "a message")})
	}
	if err != nil {
		status, o := s.msgClassify(r, title, err)
		o.Lines, o.Warnings = lines, ws.all()
		s.respond(w, r, status, title, back, o)
		return
	}
	s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: "Acked " + task.Count(len(done), "message"), Lines: lines, Warnings: ws.all()})
}

// send is munsu send <to> TEXT [--steer] [--dry-run]: the same route, refusals and caps, from the
// lead.
func (s *server) send(w http.ResponseWriter, r *http.Request) {
	const title, back = "Send a message", "/inbox"
	// The text's own cap is task.Send's; the form takes room for it url-encoded.
	if !s.formN(w, r, title, back, 3*taskdir.MaxBody+(64<<10)) {
		return
	}
	// A browser posts a textarea's line breaks as CRLF; munsu send's text has LF.
	to, text := field(r, "to"), strings.ReplaceAll(r.PostForm.Get("text"), "\r\n", "\n")
	dry, steer := r.PostForm.Get("dry") != "", r.PostForm.Get("steer") != ""
	if to == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a message names its seat", "name it as <id>/<seat>, or a seat name one live task has"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	why, err := s.sendFrom(r, e, to, []byte(text), dry, steer)
	if err != nil {
		status, o := s.msgClassify(r, title, err)
		o.Warnings = ws.all()
		s.respond(w, r, status, title, back, o)
		return
	}
	if dry {
		s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: "Route to " + to,
			Lines: []line{{Subject: "route", Text: why}, {Text: "nothing was sent"}}, Warnings: ws.all()})
		return
	}
	o := outcome{Kind: kindDone, Title: "Sent to " + to, Lines: []line{{Subject: "route", Text: why}}}
	o.Lines = append(o.Lines, s.mailNotes(e, to)...)
	o.Warnings = ws.all()
	s.respond(w, r, http.StatusOK, title, back, o)
}

// mailNotes are what becomes of a message to to while that seat is dead or on hold, or while no
// watcher rings it.
func (s *server) mailNotes(e task.Env, to string) (out []line) {
	if n := e.DeadNote(to); n != "" {
		out = append(out, line{Text: n, Warn: true})
	} else if n := e.HoldNote(to); n != "" {
		out = append(out, line{Text: n})
	}
	if state, _ := beat.Readiness(e.Home, proc.Probe, time.Now()); state != beat.WatcherReady {
		out = append(out, line{Text: fmt.Sprintf("the home's watcher is %s, so the message waits for it; %s", state, watcherStep), Warn: true})
	}
	return out
}

// inboxEnv is env for the inbox reads, whose refresh keeps the inbox section when config.yaml
// does not load.
func (s *server) inboxEnv(w http.ResponseWriter, r *http.Request, v inboxView, back string, ws *warnings) (task.Env, bool) {
	e, fail := s.loadEnv(r, ws)
	if fail != nil {
		s.inboxShow(w, r, v, back, http.StatusInternalServerError, *fail)
		return e, false
	}
	return e, true
}

// inboxFail renders why an inbox read failed.
func (s *server) inboxFail(w http.ResponseWriter, r *http.Request, e task.Env, v inboxView, back string, err error, ws *warnings) {
	if v.Task != "" && r.Header.Get("HX-Request") != "" && s.starting(w, v.Task, v.UUID, err) {
		return
	}
	status, o := s.msgClassify(r, v.Title, err)
	o.Warnings = ws.all()
	if v.Task != "" && v.UUID == "" {
		_, lerr := task.Load(e, v.Task)
		v.Ended = errors.As(lerr, new(*store.NoTask))
	}
	if v.Ended && status == http.StatusConflict {
		// A stopped task's inbox takes no more mail; its task page keeps the record, and the
		// terminal's way to the mail is the path munsu names.
		o.Kind, o.Title = kindDone, v.Task+" stopped"
		o.Hint = "this inbox takes no more mail; the task page keeps the task's record, read-only"
		if rec, _ := task.Stopped(e, v.Task); rec != nil {
			// Mail that cannot be read may be there: the run's page says why.
			if mail, err := rec.UnackedMail(taskdir.Lead); len(mail) > 0 || err != nil {
				o.Link, o.LinkText = pinned("/tasks/"+v.Task, rec.UUID), "Open its lead mail"
			}
		}
		if r.Header.Get("HX-Request") != "" {
			// The refresh of an open page asked for no more than this news.
			status = http.StatusOK
		}
	}
	s.inboxShow(w, r, v, back, status, o)
}

// inboxShow renders o, why the inbox v could not be read: as a page, or for a refresh in the inbox
// section, which keeps refreshing, so a passing fault clears, unless v ended.
func (s *server) inboxShow(w http.ResponseWriter, r *http.Request, v inboxView, back string, status int, o outcome) {
	if r.Header.Get("HX-Request") == "" {
		s.respond(w, r, status, v.Title, back, o)
		return
	}
	v.Fail = &o
	s.render(w, r, status, inboxSection(v))
}

// msgClassify is classify for the mail routes, whose task functions refuse with a
// *refusal.Refusal: that is 409 and no task 404, and any other error internal. A record that does
// not parse is internal too, though task.Load refuses it: no step in the workbench fixes it, and
// its text names paths in the home, which only the log shows.
func (s *server) msgClassify(r *http.Request, title string, err error) (int, outcome) {
	if errors.As(err, new(*store.ParseError)) {
		return s.internal(r, title, err)
	}
	return s.classify(r, title, err)
}
