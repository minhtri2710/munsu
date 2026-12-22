package task

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Hold puts a seat on hold, or with on false takes it off: while held the watcher
// never rings its pane, and its mail waits unacked.
func Hold(e Env, addr string, on bool) error { return HoldAt(e, addr, Pin{}, on) }

// HoldAt is Hold of the seat while it is at pin, read under the task flock.
func HoldAt(e Env, addr string, pin Pin, on bool) error {
	t, seat, lk, err := leadSeat(e, addr, "hold")
	if err != nil {
		return err
	}
	if err = t.pinned(seat, pin); err == nil {
		_, err = t.holdLocked(seat, on, nil)
	}
	lk.Unlock()
	if err == nil {
		store.WakeWatch(e.Home)
	}
	return err
}

// hold is Hold under the task flock for a placer that marks its hold with mark: on, it puts the
// seat on hold only if it is not on hold already; off, it takes off only a hold that still holds
// mark, so a munsu hold since, which writes an empty hold, keeps it. When uuid is set, hold acts
// only on that task incarnation. done reports whether it put or took off the hold. A nil mark is
// munsu hold's, whose hold and --off are unconditional.
func hold(e Env, addr, uuid string, on bool, mark []byte) (done bool, err error) {
	t, seat, lk, err := leadSeat(e, addr, "hold")
	if err != nil {
		return false, err
	}
	defer func() {
		lk.Unlock()
		if done {
			store.WakeWatch(e.Home)
		}
	}()
	if uuid != "" && t.UUID != uuid {
		return false, ErrStopped
	}
	return t.holdLocked(seat, on, mark)
}

// holdLocked changes the hold under the caller's task flock. The caller wakes the watcher
// after unlocking if the hold changed.
func (t *Task) holdLocked(seat string, on bool, mark []byte) (bool, error) {
	p := t.SeatDir(seat).Hold()
	if on {
		if _, err := os.Lstat(p); mark != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if err := t.dir.WriteFile(p, mark, 0o600); err != nil {
			return false, err
		}
		return true, nil
	}
	if mark != nil {
		b, err := t.dir.ReadFile(p, 4<<10)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !bytes.Equal(b, mark) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if err := t.dir.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// Release hands a seat's held messages back to the watcher, which delivers them past the
// mail cap. It returns how many it released.
func Release(e Env, addr string) (int, error) { return ReleaseAt(e, addr, Pin{}) }

// ReleaseAt is Release of the seat while it is at pin, read under the task flock.
func ReleaseAt(e Env, addr string, pin Pin) (int, error) {
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	t, seat, lk, err := leadSeat(e, addr, "release")
	if err != nil {
		return 0, err
	}
	defer lk.Unlock()
	if err := t.pinned(seat, pin); err != nil {
		return 0, err
	}
	sd := t.SeatDir(seat)
	ents, err := taskdir.SendOrder(sd.Held())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err == nil {
		err = t.dir.Mkdir(sd.Released())
	}
	n := 0
	for _, d := range ents {
		if err != nil {
			break
		}
		if err = t.dir.Rename(filepath.Join(sd.Held(), d.Name()), filepath.Join(sd.Released(), d.Name())); err == nil {
			n++
		}
	}
	if n > 0 {
		wake = true
	}
	return n, err
}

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
		if nl := t.notLaunched(seat); nl != nil {
			err = nl
		} else if _, serr := t.seat(seat); rerr != nil || serr != nil {
			err = &refusal.Refusal{Why: "task " + id + " has no seat " + seat, Step: "list its seats with munsu ls " + id}
		}
	}
	if err != nil {
		lk.Unlock()
		return nil, "", nil, err
	}
	return t, seat, lk, nil
}
