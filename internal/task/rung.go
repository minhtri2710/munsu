package task

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// UnclaimedLead is the lead box's unacked mail no ring has claimed, and UnackedMail's error.
func (t *Task) UnclaimedLead() ([]string, error) {
	mail, err := t.UnackedMail(taskdir.Lead)
	return slices.DeleteFunc(mail, func(n string) bool {
		_, err := os.Lstat(filepath.Join(t.SeatDir(taskdir.Lead).Rung(), n))
		return err == nil
	}), err
}

// ClaimLead claims each of names in the lead box, a file in its rung/ dir created exclusively,
// so each message rings once; it is not an ack. It reports whether it
// claimed any.
func (t *Task) ClaimLead(names []string) (bool, error) {
	claimed := false
	for _, n := range names {
		c, err := t.claim(n)
		if err != nil {
			return claimed, err
		}
		claimed = claimed || c
	}
	return claimed, nil
}

func (t *Task) claim(name string) (bool, error) {
	rung := t.SeatDir(taskdir.Lead).Rung()
	if err := t.dir.Mkdir(rung); err != nil {
		return false, err
	}
	err := t.dir.WriteFileExcl(filepath.Join(rung, name), nil, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}
