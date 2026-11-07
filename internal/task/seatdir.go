package task

import "github.com/minhtri2710/munsu/internal/taskdir"

func (t *Task) SeatDir(seat string) taskdir.SeatDir { return t.dir.Seat(seat) }
