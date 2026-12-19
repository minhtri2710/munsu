package watch

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// memo remembers, by the Stamp taken before the read, each dir whose last listing was empty,
// each decoded seat.yaml and ident, each task loaded from its task.yaml and layout.yaml, and each
// inbox's unacked mail by the Stamps of the inbox and its ack dir, so a pass that finds one
// unchanged reads nothing. It is guarded by w.mu.
//
// It holds on a local POSIX home, where an entry added to a dir moves its mtime and ctime, and a
// file is replaced by a rename. Two changes in one timestamp tick can share a Stamp, inode
// included, as ext4 reuses inodes; the guard makes every change after a remembered read land in a
// later tick. A filesystem with an attribute cache (NFS, SMB, sshfs, a VM bind mount), or ctimes
// from another kernel's clock, can show a stale Stamp, and then mail, requests, hand-ins and seat
// changes are seen late.
type memo struct {
	clock func() time.Time // the kernel's clock, not the watcher's
	empty map[string]store.Stamp
	files map[string]memoFile
	tasks map[string]memoTask
	mail  map[string]memoMail
	used  map[string]bool
}

// memoMail is an inbox's unacked mail, read under the Stamps of the inbox and its ack dir, for a
// seat whose round had ended or not.
type memoMail struct {
	at    [2]store.Stamp
	ended bool
	names []string
}

type memoFile struct {
	at store.Stamp
	v  any
}

// memoTask is a loaded task and the Stamps of its task.yaml and layout.yaml before the load.
type memoTask struct {
	at [2]store.Stamp
	t  *task.Task
}

func newMemo() *memo {
	return &memo{clock: time.Now, empty: map[string]store.Stamp{}, files: map[string]memoFile{}, tasks: map[string]memoTask{}, mail: map[string]memoMail{}, used: map[string]bool{}}
}

// list is read(dir), or nil when dir is a real dir that was empty and has not changed since. A
// dir that cannot be stat'ed or is a link is read as it always was, and never remembered.
func (m *memo) list(dir string, read func(string) ([]os.DirEntry, error)) ([]os.DirEntry, error) {
	now := m.clock()
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		delete(m.empty, dir)
		return read(dir)
	}
	m.used[dir] = true
	at := store.StampOf(fi)
	if old, ok := m.empty[dir]; ok && old == at {
		return nil, nil
	}
	ents, err := read(dir)
	if err == nil && len(ents) == 0 && at.Settled(now) {
		m.empty[dir] = at
	} else {
		delete(m.empty, dir)
	}
	return ents, err
}

// readSeat is d.ReadSeat with each of its files read as readFile reads it.
func (m *memo) readSeat(d taskdir.SeatDir) (*taskdir.Seat, proc.Ident, error) {
	st, err := readFile(m, d.SeatYAML(), func() (taskdir.Seat, error) {
		s, err := d.Seat()
		return *s, err
	})
	id := proc.Ident{}
	if err == nil {
		id, err = readFile(m, d.Ident(), d.ReadIdent)
	}
	return &st, id, err
}

type roundMemo struct {
	rd   taskdir.Round
	open bool
}

// currentRound is t.CurrentRound(), remembered while t's round file keeps its Stamp.
func (m *memo) currentRound(t *task.Task, d taskdir.Dir) (taskdir.Round, bool, error) {
	p := d.Round()
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		delete(m.files, p)
		return taskdir.Round{}, false, nil
	}
	r, err := readFile(m, p, func() (roundMemo, error) {
		rd, open, err := t.CurrentRound()
		return roundMemo{rd: rd, open: open}, err
	})
	return r.rd, r.open, err
}

// exitWhy is d.ExitWhy(gen), remembered while d's exit file keeps its Stamp.
func (m *memo) exitWhy(d taskdir.SeatDir, gen int) (string, error) {
	p := d.Exit()
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		delete(m.files, p)
		return "", nil
	}
	type exitMemo struct {
		gen int
		why string
	}
	if old, ok := m.files[p]; ok {
		if em, ok := old.v.(exitMemo); ok && em.gen != gen {
			delete(m.files, p)
		}
	}
	r, err := readFile(m, p, func() (exitMemo, error) {
		why, err := d.ExitWhy(gen)
		return exitMemo{gen: gen, why: why}, err
	})
	return r.why, err
}

// openExchanges is d.ExchangeIDs(false), returning nil without reading when the exchanges dir is
// missing or remembered empty.
func (m *memo) openExchanges(d taskdir.Dir) ([]string, error) {
	ex := d.Exchanges()
	ents, err := m.list(ex, os.ReadDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || len(ents) == 0 {
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		if !e.IsDir() || !taskdir.IsMail(e.Name()) {
			continue
		}
		if _, cerr := os.Lstat(d.ExchangeClosed(e.Name())); errors.Is(cerr, fs.ErrNotExist) {
			ids = append(ids, e.Name())
		}
	}
	return ids, nil
}

// readFile is read() for the regular file at path, or the value it returned for the Stamp that
// path has now. A file that cannot be stat'ed or is not regular is read as it always was, and a
// read that failed is not remembered.
func readFile[T any](m *memo, path string, read func() (T, error)) (T, error) {
	now := m.clock()
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		delete(m.files, path)
		return read()
	}
	m.used[path] = true
	at := store.StampOf(fi)
	if old, ok := m.files[path]; ok && old.at == at {
		return old.v.(T), nil
	}
	v, err := read()
	if err == nil && at.Settled(now) {
		m.files[path] = memoFile{at, v}
	} else {
		delete(m.files, path)
	}
	return v, err
}

// load is task.Load(e, id), or a copy of the task it returned while task.yaml and layout.yaml
// keep the Stamps they had then. A task either of whose files cannot be stat'ed or is not regular
// is loaded as it always was, and a load that failed is not remembered.
func (m *memo) load(e task.Env, id string) (*task.Task, error) {
	now := m.clock()
	d := task.DirOf(e.Home, id)
	k := d.TaskYAML()
	var at [2]store.Stamp
	for i, p := range []string{k, d.LayoutYAML()} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			delete(m.tasks, k)
			return task.Load(e, id)
		}
		at[i] = store.StampOf(fi)
	}
	m.used[k] = true
	if old, ok := m.tasks[k]; ok && old.at == at {
		return old.t.Clone(), nil
	}
	t, err := task.Load(e, id)
	if err == nil && at[0].Settled(now) && at[1].Settled(now) {
		m.tasks[k] = memoTask{at, t.Clone()}
	} else {
		delete(m.tasks, k)
	}
	return t, err
}

// unacked is t.UnackedMail(seat) for seat's dir d, or the mail it returned while d's inbox and
// ack dir keep their Stamps and the seat's round has ended or not as it had. An ack dir not
// made yet, before the first ack, has the zero Stamp. An inbox or ack dir that cannot be stat'ed
// or is a link is read as it always was, and a failed read is not remembered; neither is an
// empty inbox, which list remembers.
func (m *memo) unacked(t *task.Task, seat string, d taskdir.SeatDir) ([]string, error) {
	now := m.clock()
	in := d.Inbox()
	_, ended := t.EndedRound(seat)
	var at [2]store.Stamp
	for i, p := range []string{in, d.Ack()} {
		fi, err := os.Lstat(p)
		if i == 1 && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !fi.IsDir() {
			delete(m.mail, in)
			return m.unread(t, seat, in)
		}
		at[i] = store.StampOf(fi)
	}
	m.used[in] = true
	if old, ok := m.mail[in]; ok && old.at == at && old.ended == ended {
		return slices.Clone(old.names), nil
	}
	names, err := m.unread(t, seat, in)
	if err == nil && len(names) > 0 && at[0].Settled(now) && (at[1] == store.Stamp{} || at[1].Settled(now)) {
		m.mail[in] = memoMail{at, ended, slices.Clone(names)}
	} else {
		delete(m.mail, in)
	}
	return names, err
}

// unread is t.UnackedIn of seat's inbox in, none without a read while it stays empty.
func (m *memo) unread(t *task.Task, seat, in string) ([]string, error) {
	ents, err := m.list(in, taskdir.SendOrder)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if len(ents) == 0 {
		return nil, err
	}
	return t.UnackedIn(seat, ents), err
}

// prune forgets what no call touched since the last prune.
func (m *memo) prune() {
	for dir := range m.empty {
		if !m.used[dir] {
			delete(m.empty, dir)
		}
	}
	for path := range m.files {
		if !m.used[path] {
			delete(m.files, path)
		}
	}
	for path := range m.tasks {
		if !m.used[path] {
			delete(m.tasks, path)
		}
	}
	for dir := range m.mail {
		if !m.used[dir] {
			delete(m.mail, dir)
		}
	}
	clear(m.used)
}
