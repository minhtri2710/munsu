package task

import "github.com/minhtri2710/munsu/internal/taskdir"

// SeatDir is seat's dir in t's dir.
func (t *Task) SeatDir(seat string) taskdir.SeatDir { return t.dir.Seat(seat) }
