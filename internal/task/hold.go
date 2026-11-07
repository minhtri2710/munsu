package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Hold puts a seat on hold, or with on false takes it off: while held the watcher
// never rings its pane, and its mail waits unacked.
func Hold(e Env, addr string, on bool) error {
	t, seat, lk, err := leadSeat(e, addr, "hold")
	if err != nil {
		return err
	}
	defer lk.Unlock()
	p := t.SeatDir(seat).Hold()
	if on {
		return store.WriteFile(p, nil, 0o600)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Release hands a seat's held messages back to the watcher, which delivers them past the
// mail cap. It returns how many it released.
func Release(e Env, addr string) (int, error) {
	t, seat, lk, err := leadSeat(e, addr, "release")
	if err != nil {
		return 0, err
	}
	defer lk.Unlock()
	sd := t.SeatDir(seat)
	ents, err := taskdir.SendOrder(sd.Held())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err == nil {
		err = os.MkdirAll(sd.Released(), 0o700)
	}
	n := 0
	for _, d := range ents {
		if err != nil {
			break
		}
		if err = store.Rename(string(sd), filepath.Join(sd.Held(), d.Name()), filepath.Join(sd.Released(), d.Name())); err == nil {
			n++
		}
	}
	return n, err
}

// leadSeat resolves addr to a seat for a lead-only command and takes its task's flock.
func leadSeat(e Env, addr, cmd string) (*Task, string, *store.Lock, error) {
	if e.Seat != "" {
		return nil, "", nil, fmt.Errorf("munsu %s runs only from the lead, never in a seat; %s", cmd, Step(e.Up(), "ask %s"))
	}
	id, seat, err := Resolve(e, addr)
	if err != nil {
		return nil, "", nil, err
	}
	lk, err := store.LockTasks(e.Home, []string{id})
	if err != nil {
		return nil, "", nil, err
	}
	t, err := loadLocked(e, id)
	if err == nil {
		// The role check keeps the name a seat's; the lead has no seat.yaml.
		_, _, rerr := t.role(seat)
		if _, serr := t.seat(seat); rerr != nil || serr != nil {
			err = fmt.Errorf("task %s has no seat %s; list its seats with munsu ls %s", id, seat, id)
		}
	}
	if err != nil {
		lk.Unlock()
		return nil, "", nil, err
	}
	return t, seat, lk, nil
}
