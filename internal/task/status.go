package task

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Status is the seat side of munsu status: it replaces the seat's rw/status whole. No text and
// no percent clears it.
func Status(e Env, text string, percent *int) error {
	switch {
	case e.Seat == "":
		return errors.New("munsu status runs inside a seat; read the seats' status with munsu ls")
	case percent != nil && (*percent < 0 || *percent > 100):
		return fmt.Errorf("--percent is %d; give 0 to 100", *percent)
	case strings.ContainsAny(text, "\r\n"):
		return fmt.Errorf("the -m text holds a line break; a status is one line, so send the rest with munsu send %s TEXT", e.Up())
	case len(text) > taskdir.StatusCap:
		return fmt.Errorf("the -m text is %d bytes, over the %d-byte cap; shorten it", len(text), taskdir.StatusCap)
	}
	err := store.WriteYAML(taskdir.Dir(e.Home.Tasks(e.Task)).Seat(e.Seat).Status(), taskdir.SeatStatus{Text: text, Percent: percent})
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("seat %s/%s no longer exists, so there is no status to set; check the task with munsu ls", esc.Strip(e.Task), esc.Strip(e.Seat))
	}
	return err
}
