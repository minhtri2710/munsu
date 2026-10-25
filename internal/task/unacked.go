package task

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
