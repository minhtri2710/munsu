package task

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/minhtri2710/munsu/internal/store"
)

// UnclaimedLead is the lead box's unacked mail no ring has claimed.
func (t *Task) UnclaimedLead() []string {
	return slices.DeleteFunc(t.UnackedMail("lead"), func(n string) bool {
		_, err := os.Lstat(t.seatDir("lead", "rung", n))
		return err == nil
	})
}

// ClaimLead claims each of names in the lead box, a file in its rung/ dir created exclusively,
// so each message rings once; it is not an ack (§6 Doorbell and ack). It reports whether it
// claimed any.
func (t *Task) ClaimLead(names []string) (bool, error) {
	claimed := false
	for _, n := range names {
		c, err := claim(t.seatDir("lead", "rung"), n)
		if err != nil {
			return claimed, err
		}
		claimed = claimed || c
	}
	return claimed, nil
}

// claim creates rung/name exclusively, false when another ring holds it.
func claim(rung, name string) (bool, error) {
	if err := os.MkdirAll(rung, 0o700); err != nil {
		return false, err
	}
	err := store.WriteFileExcl(filepath.Join(rung, name), nil, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}
