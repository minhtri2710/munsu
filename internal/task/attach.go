package task

import "github.com/minhtri2710/munsu/internal/layout"

// EndedReader reports whether seat is a reader of a round that has ended: Restart refuses it.
func (t *Task) EndedReader(seat string) bool {
	roleName, r, err := t.role(seat)
	_, open := t.readerRound(seat)
	return err == nil && r.Access == "read" && roleName != layout.Chair && !open
}
