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

// Outbox is a mail dir the watcher routes from (§6 Messages): From is the sender its location
// names, "lead" or a seat of the task, and Capped is whether that seat's send cap holds it.
type Outbox struct {
	Dir, From string
	Capped    bool
}

// Outboxes are t's mail dirs the watcher routes: the lead's outbox, and each seat's rw/outbox,
// which is capped, and released/, the messages the Human released, which is not.
func (t *Task) Outboxes() []Outbox {
	obs := []Outbox{{t.seatDir("lead", "outbox"), "lead", false}}
	ents, _ := os.ReadDir(filepath.Join(t.dir, "seats"))
	for _, d := range ents {
		if d.IsDir() && d.Name() != "lead" {
			obs = append(obs, Outbox{t.seatDir(d.Name(), "rw", "outbox"), d.Name(), true}, Outbox{t.seatDir(d.Name(), "released"), d.Name(), false})
		}
	}
	return obs
}

// queued is the mail to t's seats that still waits in a dir the watcher routes, by seat and
// name, each with its sender as the watcher stamps it from the dir's location: t's Outboxes, and
// for a child the parent seat's.
func (t *Task) queued(e Env) map[string]map[string]string {
	type dir struct{ path, sender string }
	var ds []dir
	for _, o := range t.Outboxes() {
		sender := "lead"
		if o.From != "lead" {
			sender = t.tag(o.From)
		}
		ds = append(ds, dir{o.Dir, sender})
	}
	if pid, ps, ok := t.ParentSeat(); ok {
		if p, err := Load(e, pid); err == nil {
			for _, o := range p.Outboxes() {
				if o.From == ps {
					ds = append(ds, dir{o.Dir, t.Parent})
				}
			}
		}
	}
	q := map[string]map[string]string{}
	for _, d := range ds {
		ents, _ := os.ReadDir(d.path)
		for _, m := range ents {
			if !UUIDName.MatchString(m.Name()) {
				continue
			}
			_, to := header(filepath.Join(d.path, m.Name()))
			if id, seat, _ := strings.Cut(to, "/"); id == t.ID {
				if q[seat] == nil {
					q[seat] = map[string]string{}
				}
				q[seat][m.Name()] = d.sender
			}
		}
	}
	return q
}

// UnreadMail names the sent mail in inbox, named by a uuid, each with its sender, which queued
// gives for the mail still on its way there, and counts munsu's notices, whose keys may carry a
// seat's text.
func UnreadMail(inbox string, mail []string, queued map[string]string) string {
	var names []string
	for _, m := range mail {
		if from, ok := queued[m]; ok {
			names = append(names, m+" from "+from)
		} else if UUIDName.MatchString(m) {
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

// header is the from and to lines of the header of the message at path: its first from line,
// and its last to line, the one the watcher routes by.
func header(path string) (from, to string) {
	f, err := store.OpenNoFollow(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 4<<10))
	head, _, _ := strings.Cut(string(data), "\n\n")
	for _, l := range strings.Split(head, "\n") {
		if v, ok := strings.CutPrefix(l, "from: "); ok && from == "" {
			from = v
		} else if v, ok := strings.CutPrefix(l, "to: "); ok {
			to = v
		}
	}
	return from, to
}

// Unread is the mail seat Seat, "<task>/<seat>", never read, as UnreadMail names it, and the
// Inbox it waits in, or that the watcher routes it to.
type Unread struct {
	Seat  string `json:"seat"`
	Inbox string `json:"inbox"`
	Mail  string `json:"mail"`
}

func (u Unread) String() string {
	return fmt.Sprintf("%s never read, in %s/: %s", u.Seat, u.Inbox, u.Mail)
}

// Would is String for a dry run: the mail the stop would leave unread.
func (u Unread) Would() string {
	return fmt.Sprintf("%s would never read, in %s/: %s", u.Seat, u.Inbox, u.Mail)
}

// neverRead is the unread mail of each seat of ss that a stop ends, the whole task's or a --seat
// stop's one seat: in its inbox, and still queued for it. A seat retired before and a reader of
// an ended round are left out: the watcher named their mail when they ended (§6). The queue is
// read first: the watcher links a message into the inbox before it removes it from the queue.
func (t *Task) neverRead(e Env, ss map[string]*Seat) []Unread {
	q := t.queued(e)
	var us []Unread
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		if _, ended := t.EndedRound(name); ended || ss[name].Retired {
			continue
		}
		mail := t.UnackedMail(name)
		for m := range q[name] {
			if !slices.Contains(mail, m) && !t.acked(name, m) {
				mail = append(mail, m)
			}
		}
		slices.Sort(mail)
		if len(mail) > 0 {
			us = append(us, Unread{Seat: t.tag(name), Inbox: t.Inbox(name), Mail: UnreadMail(t.Inbox(name), mail, q[name])})
		}
	}
	return us
}
