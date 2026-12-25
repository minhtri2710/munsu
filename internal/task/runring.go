package task

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// RunRing is a ring owed to the lead of formula run ID for the messages munsu wrote him since the last.
type RunRing struct {
	ID   string    `yaml:"run"`
	Host string    `yaml:"host"`
	Lead pane.Addr `yaml:"lead"`
	msgs []string
}

// owedRing is the file that owes a ring for run message name. Each message has its own, so one
// dropped never takes that of a later message with it.
func owedRing(h store.Home, name string) string { return h.FormulaRuns(".ring", name) }

// runRings are how often munsu rang for run id, and how often it had when the lead read its inbox.
func runRings(h store.Home, id string) (rung, read int, err error) {
	n := func(name string) int {
		b, rerr := os.ReadFile(h.FormulaRuns(id, name))
		if errors.Is(rerr, fs.ErrNotExist) {
			return 0
		}
		v, perr := strconv.Atoi(strings.TrimSpace(string(b)))
		err = cmp.Or(err, rerr, perr)
		return v
	}
	return n("rung"), n("read"), err
}

func setRings(h store.Home, id, name string, n int) error {
	return store.WriteFile(h.FormulaRuns(id, name), []byte(strconv.Itoa(n)+"\n"), 0o600)
}

func dropRings(h store.Home, names []string) (err error) {
	for _, n := range names {
		if rerr := os.Remove(owedRing(h, n)); !errors.Is(rerr, fs.ErrNotExist) {
			err = cmp.Or(err, rerr)
		}
	}
	return err
}

// UnackedRun counts the messages of run id its lead has not acked.
func UnackedRun(h store.Home, id string) (n int, err error) {
	in, ack := RunInbox(h, id)
	told, err := taskdir.SendOrder(in)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	for _, m := range told {
		if _, err := os.Lstat(filepath.Join(ack, m.Name())); err != nil {
			n++
		}
	}
	return n, err
}

// DropRunRings drops what munsu still owes the lead of run id, whose record goes.
func DropRunRings(h store.Home, id string) error {
	ents, err := os.ReadDir(h.FormulaRuns(".ring"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var names []string
	for _, d := range ents {
		if strings.HasPrefix(d.Name(), taskdir.NoticeName("run", id, "")) {
			names = append(names, d.Name())
		}
	}
	return cmp.Or(err, dropRings(h, names))
}

// RunRings are the rings still owed, one for each run. Those for acked mail, or past the run_rings
// a lead may leave unread, are dropped: only a later message owes one again.
func RunRings(e Env) (out []RunRing, err error) {
	ents, err := os.ReadDir(e.Home.FormulaRuns(".ring"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, d := range ents {
		name := d.Name()
		if !taskdir.IsNotice(name) || taskdir.IsTemp(name) {
			continue
		}
		var r RunRing
		rerr := store.ReadYAML(owedRing(e.Home, name), 1<<16, &r)
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		in, ack := RunInbox(e.Home, r.ID)
		if _, serr := os.Lstat(filepath.Join(in, name)); rerr == nil && serr != nil {
			continue // its message is still to be written
		}
		_, aerr := os.Lstat(filepath.Join(ack, name))
		rung, read, nerr := runRings(e.Home, r.ID)
		if rerr = cmp.Or(rerr, nerr); rerr != nil {
			err = cmp.Or(err, fmt.Errorf("the ring for message %s: %w", name, rerr))
		} else if aerr == nil || rung-read >= e.Config.RunRings() {
			err = cmp.Or(err, dropRings(e.Home, []string{name}))
		} else if i := slices.IndexFunc(out, func(o RunRing) bool { return o.ID == r.ID }); i >= 0 {
			out[i].msgs = append(out[i].msgs, name)
		} else {
			r.msgs = []string{name}
			out = append(out, r)
		}
	}
	return out, err
}

// Claim counts r as rung, before it is: a crash loses the ring and never doubles it.
func (r RunRing) Claim(e Env) error {
	rung, _, err := runRings(e.Home, r.ID)
	if err == nil {
		err = setRings(e.Home, r.ID, "rung", rung+1)
	}
	if err != nil {
		return err
	}
	return dropRings(e.Home, r.msgs)
}

// Unclaim owes r again, once its host is known to have typed nothing. Mail the lead read since the
// claim but did not ack then rings once for nothing.
func (r RunRing) Unclaim(e Env) error {
	for _, n := range r.msgs {
		if err := store.WriteYAML(owedRing(e.Home, n), r); err != nil {
			return err
		}
	}
	rung, read, err := runRings(e.Home, r.ID)
	if err != nil {
		return err
	}
	return setRings(e.Home, r.ID, "rung", max(read, rung-1))
}

// runRead counts run id as read by its lead, who is about to read its inbox, and drops the rings owed
// for the messages there.
func runRead(h store.Home, id string) error {
	in, _ := RunInbox(h, id)
	told, err := taskdir.SendOrder(in)
	if err != nil {
		return nil // readInbox says why, or no message is there
	}
	names := make([]string, len(told))
	for i, m := range told {
		names[i] = m.Name()
	}
	rung, read, err := runRings(h, id)
	if err == nil && rung != read {
		err = setRings(h, id, "read", rung)
	}
	return cmp.Or(err, dropRings(h, names))
}

// QuietRuns finds each formula run whose lead munsu rings no more, as he read none of its rings.
func QuietRuns(e Env) (out []Finding, err error) {
	limit := e.Config.RunRings()
	ents, err := os.ReadDir(e.Home.FormulaRuns())
	if limit == 0 || errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, d := range ents {
		if !taskdir.IsMail(d.Name()) {
			continue
		}
		rung, read, rerr := runRings(e.Home, d.Name())
		unacked, uerr := UnackedRun(e.Home, d.Name())
		if err = cmp.Or(err, rerr, uerr); unacked > 0 && rung-read >= limit {
			out = append(out, Finding{Kind: "unread_run", Next: "read its mail with munsu inbox --peek",
				Detail: fmt.Sprintf("munsu rang the lead of formula run %s %d times and nobody read its mail, so it rings no more for it", d.Name(), rung-read)})
		}
	}
	return out, err
}
