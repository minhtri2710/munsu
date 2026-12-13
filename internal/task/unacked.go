package task

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// EndedRound is the round of a reader seat whose round has an outcome, which never runs again.
func (t *Task) EndedRound(seat string) (int, bool) {
	n, ok := taskdir.ParseName(seat)
	if !ok || !t.ReaderEnded(seat) {
		return 0, false
	}
	return n.Round, true
}

// UnackedMail lists, oldest first as SendOrder orders them, the messages in a seat's inbox, or
// the lead's, with no ack. In a reader of an ended round only mail the lead sent, named by a
// uuid, counts: the answers and notices munsu wrote while its round was open, and could not read,
// are not waiting for it. An inbox that does not exist holds none; one that cannot be read
// returns its error, with what of it was read.
func (t *Task) UnackedMail(seat string) ([]string, error) {
	return t.UnackedMailAs(seat, t.ReaderEnded(seat))
}

// UnackedMailAs is UnackedMail of a seat that is a reader of an ended round or not as ended says,
// for a caller that read the round file once for many seats.
func (t *Task) UnackedMailAs(seat string, ended bool) ([]string, error) {
	ents, err := taskdir.SendOrder(t.SeatDir(seat).Inbox())
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return t.unackedIn(seat, ents, ended), err
}

// UnackedIn is UnackedMail for ents, the seat's inbox as SendOrder lists it.
func (t *Task) UnackedIn(seat string, ents []os.DirEntry) []string {
	return t.unackedIn(seat, ents, t.ReaderEnded(seat))
}

func (t *Task) unackedIn(seat string, ents []os.DirEntry, ended bool) []string {
	var names []string
	for _, d := range ents {
		if !t.acked(seat, d.Name()) && (!ended || taskdir.IsMail(d.Name())) {
			names = append(names, d.Name())
		}
	}
	return names
}

// LeadNotices is the line of each notice among mail, the unacked mail in t's lead inbox as
// UnackedMail lists it, in its order. A notice's name is its key; a seat's message is a uuid.
func (t *Task) LeadNotices(mail []string) []string {
	var out []string
	in := t.SeatDir(taskdir.Lead).Inbox()
	for _, m := range mail {
		if taskdir.IsNotice(m) {
			out = append(out, noticeLine(filepath.Join(in, m)))
		}
	}
	return out
}

// noticeLine is a notice's first non-blank text line after its header, a plugin's after the
// plugin's frame line and name, its key when it has no text, or why it is unreadable.
func noticeLine(path string) string {
	b, _, err := store.ReadPrefixNoFollow(path, 4<<10)
	return formatNoticeLine(path, b, err)
}

func formatNoticeLine(path string, b []byte, err error) string {
	if err != nil {
		return esc.Strip(err.Error())
	}
	_, body, _ := taskdir.ParseHead(string(b))
	by, text := "", esc.Strip(body)
	if name, rest, ok := plugin.Unframe(text); ok {
		by, text = "plugin "+name+": ", rest
	}
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	if len(lines) == 0 {
		return esc.Strip(filepath.Base(path))
	}
	return by + lines[0]
}

func (t *Task) acked(seat, name string) bool {
	_, err := os.Lstat(filepath.Join(t.SeatDir(seat).Ack(), name))
	return err == nil
}

// Outbox is a mail dir the watcher routes from: From is the seat its location
// names, "lead" or a seat of the task, Sender the from line the watcher stamps for it, Own that
// seat's dir, and Capped whether that seat's send cap holds it.
type Outbox struct {
	Dir, From, Sender, Own string
	Capped                 bool
}

// Outboxes are t's mail dirs the watcher routes: the lead's outbox, and for each of seats its
// rw/outbox, which is capped, and released/, the messages the Human released, which is not.
func (t *Task) Outboxes(seats []string) []Outbox {
	lead := t.SeatDir(taskdir.Lead)
	obs := []Outbox{{lead.Outbox(), taskdir.Lead, taskdir.Lead, string(lead), false}}
	for _, s := range seats {
		sd := t.SeatDir(s)
		obs = append(obs, Outbox{sd.Outbox(), s, t.tag(s), string(sd), true}, Outbox{sd.Released(), s, t.tag(s), string(sd), false})
	}
	return obs
}

// Contained proves o is inside its seat's dir: a message in an outbox that is a link is refused
// and never touched.
func (o Outbox) Contained() error {
	_, err := store.Inside(o.Dir, o.Own)
	return err
}

type queuedMail struct{ dir, name, sender string }

// queued is the mail to t's seats that still waits in a dir the watcher routes, by seat, in its
// dirs' order and each dir's by name: t's Outboxes, and for a child the parent seat's. A dir it
// cannot read may hold mail for any seat, so it is returned in bad, never read as empty.
func (t *Task) queued(e Env) (q map[string][]queuedMail, bad []Queued) {
	unreadable := func(dir string, err error) {
		bad = append(bad, Queued{Dir: dir, Unreadable: esc.OneLine(err.Error())})
	}
	names, err := t.dir.SeatNames()
	if err != nil {
		unreadable(t.dir.Seats(), err)
	}
	obs := t.Outboxes(names)
	if pid, ps, ok := t.parentSeat(); ok {
		if p, err := Load(e, pid); err == nil {
			pn, err := p.dir.SeatNames()
			if err != nil {
				unreadable(p.dir.Seats(), err)
			}
			obs = append(obs, slices.DeleteFunc(p.Outboxes(pn), func(o Outbox) bool { return o.From != ps })...)
		}
	}
	q = map[string][]queuedMail{}
	for _, o := range obs {
		if o.Contained() != nil {
			continue
		}
		ents, err := os.ReadDir(o.Dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unreadable(o.Dir, err)
		}
		for _, m := range ents {
			if !taskdir.IsMail(m.Name()) {
				continue
			}
			to := taskdir.ReadHead(filepath.Join(o.Dir, m.Name())).To()
			if id, seat, _ := strings.Cut(to, "/"); id == t.ID {
				q[seat] = append(q[seat], queuedMail{o.Dir, m.Name(), o.Sender})
			}
		}
	}
	return q, bad
}

// UnreadMail names the sent mail in inbox, named by a uuid, each with its sender, and counts
// munsu's notices, whose keys may carry a seat's text.
func UnreadMail(inbox string, mail []string) string {
	var names []string
	for _, m := range mail {
		if taskdir.IsMail(m) {
			names = append(names, m+sender(filepath.Join(inbox, m)))
		}
	}
	if n := len(mail) - len(names); n > 0 {
		names = append(names, Count(n, "notice")+" from munsu")
	}
	return strings.Join(names, ", ")
}

func sender(path string) string {
	if from := taskdir.ReadHead(path).From(); from != "" {
		return " from " + esc.Strip(from)
	}
	return ""
}

func (t *Task) Steered(seat string, mail []string) bool {
	return slices.ContainsFunc(mail, func(m string) bool {
		return taskdir.ReadHead(filepath.Join(t.SeatDir(seat).Inbox(), m)).Steered()
	})
}

// Unread is the mail seat Seat, "<task>/<seat>", never read: Mail, as UnreadMail names it, in
// its Inbox, and the mail still Queued in a dir the watcher routes.
type Unread struct {
	Seat   string   `json:"seat"`
	Inbox  string   `json:"inbox"`
	Mail   string   `json:"mail"`
	Queued []Queued `json:"queued"`
}

// Queued is the mail still in Dir, each message with its sender, or why Dir cannot be read.
type Queued struct {
	Dir        string `json:"dir"`
	Mail       string `json:"mail"`
	Unreadable string `json:"unreadable,omitempty"`
}

func (u Unread) Where() string {
	var ws []string
	if u.Mail != "" {
		ws = append(ws, fmt.Sprintf("in %s/: %s", u.Inbox, u.Mail))
	}
	for _, q := range u.Queued {
		if q.Unreadable != "" {
			ws = append(ws, fmt.Sprintf("maybe more still queued in %s/, as it cannot be read: %s", q.Dir, q.Unreadable))
			continue
		}
		ws = append(ws, fmt.Sprintf("still queued in %s/: %s", q.Dir, q.Mail))
	}
	return strings.Join(ws, "; ")
}

func (u Unread) String() string { return u.Seat + " never read, " + u.Where() }

// Would is String for a dry run: the mail the stop would leave unread.
func (u Unread) Would() string { return u.Seat + " would never read, " + u.Where() }

// neverRead is the unread mail of each seat of ss that a stop ends, the whole task's or a --seat
// stop's one seat: in its inbox, and still queued for it. A seat retired before and a reader of
// an ended round are left out: the watcher named their mail when they ended. The queues are
// read first: the watcher links a message into the inbox before it removes it from its queue, so
// one in both is named in the inbox.
func (t *Task) neverRead(e Env, ss map[string]*taskdir.Seat) []Unread {
	qs, bad := t.queued(e)
	var us []Unread
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		if _, ended := t.EndedRound(name); ended || ss[name].Retired {
			continue
		}
		u := Unread{Seat: t.tag(name), Inbox: t.SeatDir(name).Inbox(), Queued: []Queued{}}
		mail, err := t.UnackedMail(name)
		if len(mail) > 0 {
			u.Mail = UnreadMail(u.Inbox, mail)
		}
		if err != nil {
			u.Mail = strings.TrimPrefix(u.Mail+", ", ", ") + "and maybe more, as it cannot be read: " + esc.OneLine(err.Error())
		}
		for _, m := range qs[name] {
			if slices.Contains(mail, m.name) || t.acked(name, m.name) {
				continue
			}
			if n := len(u.Queued); n > 0 && u.Queued[n-1].Dir == m.dir {
				u.Queued[n-1].Mail += ", " + m.name + " from " + m.sender
			} else {
				u.Queued = append(u.Queued, Queued{Dir: m.dir, Mail: m.name + " from " + m.sender})
			}
		}
		u.Queued = append(u.Queued, bad...)
		if u.Mail != "" || len(u.Queued) > 0 {
			us = append(us, u)
		}
	}
	return us
}
