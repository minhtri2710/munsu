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
	acks := t.seatDir(seat, "rw", "ack")
	if seat == "lead" {
		acks = t.seatDir(seat, "ack")
	}
	_, ended := t.EndedRound(seat)
	ents, _ := os.ReadDir(t.seatDir(seat, "inbox"))
	var names []string
	for _, d := range ents {
		if _, err := os.Lstat(filepath.Join(acks, d.Name())); err != nil && (!ended || UUIDName.MatchString(d.Name())) {
			names = append(names, d.Name())
		}
	}
	slices.Sort(names)
	return names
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
	f, err := store.OpenNoFollow(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 4<<10))
	head, _, _ := strings.Cut(string(data), "\n\n")
	for _, l := range strings.Split(head, "\n") {
		if v, ok := strings.CutPrefix(l, "from: "); ok {
			return " from " + plugin.Strip(v)
		}
	}
	return ""
}

// Unread is the mail seat Seat, "<task>/<seat>", never read, as UnreadMail names it, and the
// Inbox it waits in.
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
// stop's one seat. A seat retired before and a reader of an ended round are left out: the
// watcher named their mail when they ended (§6).
func (t *Task) neverRead(ss map[string]*Seat) []Unread {
	var us []Unread
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		if _, ended := t.EndedRound(name); ended || ss[name].Retired {
			continue
		}
		if mail := t.UnackedMail(name); len(mail) > 0 {
			us = append(us, Unread{Seat: t.tag(name), Inbox: t.seatDir(name, "inbox"), Mail: UnreadMail(t.seatDir(name, "inbox"), mail)})
		}
	}
	return us
}
