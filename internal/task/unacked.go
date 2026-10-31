package task

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// UUIDName is the form of a name the lead's send gives a message.
var UUIDName = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// EndedRound is the round of a reader seat whose round has an outcome, which never runs again.
func (t *Task) EndedRound(seat string) (int, bool) {
	if !t.ReaderEnded(seat) {
		return 0, false
	}
	_, n, _ := strings.Cut(seat, ".r")
	round, err := strconv.Atoi(n)
	return round, err == nil
}

// UnackedMail lists, sorted, the messages in a seat's inbox, or the lead's, with no ack. In a
// reader of an ended round only mail the lead sent, named by a uuid, counts: the answers and
// notices munsu wrote while its round was open, and could not read, are not waiting for it.
func (t *Task) UnackedMail(seat string) []string {
	_, ended := t.EndedRound(seat)
	ents, _ := os.ReadDir(t.seatDir(seat, "inbox"))
	var names []string
	for _, d := range ents {
		if !t.acked(seat, d.Name()) && (!ended || UUIDName.MatchString(d.Name())) {
			names = append(names, d.Name())
		}
	}
	slices.Sort(names)
	return names
}

// acked is whether seat acked the message name.
func (t *Task) acked(seat, name string) bool {
	acks := t.seatDir(seat, "rw", "ack")
	if seat == "lead" {
		acks = t.seatDir(seat, "ack")
	}
	_, err := os.Lstat(filepath.Join(acks, name))
	return err == nil
}

// Outbox is a mail dir the watcher routes from (§6 Messages): From is the seat its location
// names, "lead" or a seat of the task, Sender the from line the watcher stamps for it, Own that
// seat's dir, and Capped whether that seat's send cap holds it.
type Outbox struct {
	Dir, From, Sender, Own string
	Capped                 bool
}

// Outboxes are t's mail dirs the watcher routes: the lead's outbox, and each seat's rw/outbox,
// which is capped, and released/, the messages the Human released, which is not.
func (t *Task) Outboxes() []Outbox {
	obs := []Outbox{{t.seatDir("lead", "outbox"), "lead", "lead", t.seatDir("lead"), false}}
	ents, _ := os.ReadDir(filepath.Join(t.dir, "seats"))
	for _, d := range ents {
		if s := d.Name(); d.IsDir() && s != "lead" {
			obs = append(obs, Outbox{t.seatDir(s, "rw", "outbox"), s, t.tag(s), t.seatDir(s), true}, Outbox{t.seatDir(s, "released"), s, t.tag(s), t.seatDir(s), false})
		}
	}
	return obs
}

// Contained proves o is inside its seat's dir: a message in an outbox that is a link is refused
// and never touched (§8 Containment).
func (o Outbox) Contained() error {
	_, err := store.Inside(o.Dir, o.Own)
	return err
}

type queuedMail struct{ dir, name, sender string }

// queued is the mail to t's seats that still waits in a dir the watcher routes, by seat, in its
// dirs' order and each dir's by name: t's Outboxes, and for a child the parent seat's.
func (t *Task) queued(e Env) map[string][]queuedMail {
	obs := t.Outboxes()
	if pid, ps, ok := t.ParentSeat(); ok {
		if p, err := Load(e, pid); err == nil {
			obs = append(obs, slices.DeleteFunc(p.Outboxes(), func(o Outbox) bool { return o.From != ps })...)
		}
	}
	q := map[string][]queuedMail{}
	for _, o := range obs {
		if o.Contained() != nil {
			continue
		}
		ents, _ := os.ReadDir(o.Dir)
		for _, m := range ents {
			if !UUIDName.MatchString(m.Name()) {
				continue
			}
			_, to := header(filepath.Join(o.Dir, m.Name()))
			if id, seat, _ := strings.Cut(to, "/"); id == t.ID {
				q[seat] = append(q[seat], queuedMail{o.Dir, m.Name(), o.Sender})
			}
		}
	}
	return q
}

// UnreadMail names the sent mail in inbox, named by a uuid, each with its sender, and counts
// munsu's notices, whose keys may carry a seat's text.
func UnreadMail(inbox string, mail []string) string {
	var names []string
	for _, m := range mail {
		if UUIDName.MatchString(m) {
			names = append(names, m+sender(filepath.Join(inbox, m)))
		}
	}
	switch n := len(mail) - len(names); {
	case n == 1:
		names = append(names, "1 notice from munsu")
	case n > 1:
		names = append(names, fmt.Sprintf("%d notices from munsu", n))
	}
	return strings.Join(names, ", ")
}

// sender is " from <sender>" for the message at path, as its header's from line names it, or
// "" when it names none.
func sender(path string) string {
	if from, _ := header(path); from != "" {
		return " from " + plugin.Strip(from)
	}
	return ""
}

// Steered reports whether any of mail, seat's unacked mail as UnackedMail lists it, was sent
// with send --steer.
func (t *Task) Steered(seat string, mail []string) bool {
	return slices.ContainsFunc(mail, func(m string) bool { return slices.Contains(headLines(filepath.Join(t.Inbox(seat), m)), steerLine) })
}

// headLines is the header of the message at path, line by line, read as the watcher's deliver
// reads it: never through a link, and only its first 4 KiB.
func headLines(path string) []string {
	f, err := store.OpenNoFollow(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 4<<10))
	head, _, _ := strings.Cut(string(data), "\n\n")
	return strings.Split(head, "\n")
}

// header is the from and to lines of the header of the message at path: its first from line,
// and its last to line, the one the watcher routes by.
func header(path string) (from, to string) {
	for _, l := range headLines(path) {
		if v, ok := strings.CutPrefix(l, "from: "); ok && from == "" {
			from = v
		} else if v, ok := strings.CutPrefix(l, "to: "); ok {
			to = v
		}
	}
	return from, to
}

// Unread is the mail seat Seat, "<task>/<seat>", never read: Mail, as UnreadMail names it, in
// its Inbox, and the mail still Queued in a dir the watcher routes.
type Unread struct {
	Seat   string   `json:"seat"`
	Inbox  string   `json:"inbox"`
	Mail   string   `json:"mail"`
	Queued []Queued `json:"queued"`
}

// Queued is the mail still in Dir, each message with its sender.
type Queued struct {
	Dir  string `json:"dir"`
	Mail string `json:"mail"`
}

// Where names each dir that holds u's mail, with that mail.
func (u Unread) Where() string {
	var ws []string
	if u.Mail != "" {
		ws = append(ws, fmt.Sprintf("in %s/: %s", u.Inbox, u.Mail))
	}
	for _, q := range u.Queued {
		ws = append(ws, fmt.Sprintf("still queued in %s/: %s", q.Dir, q.Mail))
	}
	return strings.Join(ws, "; ")
}

func (u Unread) String() string { return u.Seat + " never read, " + u.Where() }

// Would is String for a dry run: the mail the stop would leave unread.
func (u Unread) Would() string { return u.Seat + " would never read, " + u.Where() }

// neverRead is the unread mail of each seat of ss that a stop ends, the whole task's or a --seat
// stop's one seat: in its inbox, and still queued for it. A seat retired before and a reader of
// an ended round are left out: the watcher named their mail when they ended (§6). The queues are
// read first: the watcher links a message into the inbox before it removes it from its queue, so
// one in both is named in the inbox.
func (t *Task) neverRead(e Env, ss map[string]*Seat) []Unread {
	qs := t.queued(e)
	var us []Unread
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		if _, ended := t.EndedRound(name); ended || ss[name].Retired {
			continue
		}
		u := Unread{Seat: t.tag(name), Inbox: t.Inbox(name), Queued: []Queued{}}
		mail := t.UnackedMail(name)
		if len(mail) > 0 {
			u.Mail = UnreadMail(u.Inbox, mail)
		}
		for _, m := range qs[name] {
			if slices.Contains(mail, m.name) || t.acked(name, m.name) {
				continue
			}
			if n := len(u.Queued); n > 0 && u.Queued[n-1].Dir == m.dir {
				u.Queued[n-1].Mail += ", " + m.name + " from " + m.sender
			} else {
				u.Queued = append(u.Queued, Queued{m.dir, m.name + " from " + m.sender})
			}
		}
		if u.Mail != "" || len(u.Queued) > 0 {
			us = append(us, u)
		}
	}
	return us
}
