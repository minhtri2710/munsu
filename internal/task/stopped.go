package task

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// whys are the ls texts of the stop reasons a tasks/.done record names in whyFile.
var whys = map[string]string{
	"stop":    "stopped with munsu stop",
	"discard": "stopped with munsu stop --discard",
	"council": "council concluded; its notice was read",
}

// Record is the newest tasks/.done entry of a stopped task. Why is empty for a record with no
// whyFile.
type Record struct {
	*Task
	Dir   string
	At    time.Time
	Older int
	Why   string
}

// Stopped returns the newest tasks/.done record of id, with how many older ones there are, or
// nil when id is live or has no record. The id is matched whole: a.b.<seconds> is not a's.
func Stopped(e Env, id string) (*Record, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(e.Home.Path("tasks", id)); err == nil {
		return nil, nil
	}
	ents, err := os.ReadDir(e.Home.Path("tasks", ".done"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var newest string
	var at int64
	var n int
	for _, d := range ents {
		if rid, sec, ok := doneName(d.Name()); ok && rid == id && d.IsDir() {
			if n++; sec >= at {
				newest, at = d.Name(), sec
			}
		}
	}
	if newest == "" {
		return nil, nil
	}
	dir := e.Home.Path("tasks", ".done", newest)
	t, err := loadAt(dir, id)
	if err != nil {
		return nil, err
	}
	r := &Record{Task: t, Dir: dir, At: time.Unix(at, 0).UTC(), Older: n - 1}
	why, _ := store.ReadNoFollow(filepath.Join(dir, whyFile), 64)
	r.Why = whys[strings.TrimSpace(string(why))]
	return r, nil
}
