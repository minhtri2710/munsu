package watch

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// The outbox's location names the sender, which deliver stamps as its from line.
func (w *watcher) route(t *task.Task, ps *pass) {
	for _, o := range t.Outboxes(w.seatNames(ps, t.ID)) {
		ents, _ := w.memo.list(o.Dir, taskdir.SendOrder)
		for _, d := range ents {
			w.deliver(t, o, filepath.Join(o.Dir, d.Name()))
		}
	}
}

// A message stays inside its sender's seat dir: one in an outbox that is a link is refused
// and never touched. Any other refused message is deleted, and its sender told why. One gone
// before its open, as when munsu stop moved its task, is not refused: route runs without the flock.
func (w *watcher) deliver(t *task.Task, o task.Outbox, p string) {
	name, to := filepath.Base(p), ""
	// A child's message to its parent's lead links across two task dirs, so tasks/ is the root of
	// every write on the message.
	tasks := taskdir.Dir(w.e.Home.Tasks())
	if err := o.Contained(); err != nil {
		w.once(t.ID, key{"message", p}, fmt.Sprintf("message %s refused: %v", p, err))
		return
	}
	refuse := func(why string) {
		w.once(t.ID, key{"message", p}, fmt.Sprintf("message %s refused: %s", p, why))
		w.refusedNotice(t, o.From, name, to, why)
		if tasks.RemoveAll(p) == nil {
			delete(w.logged, key{"message", p})
		}
	}
	if !taskdir.IsMail(name) {
		refuse("its name is not a uuid, so it could take a notice's key")
		return
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		refuse(err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		refuse("not a regular file")
		return
	}
	h, whole, err := taskdir.HeadOf(f)
	if err != nil {
		w.once(t.ID, key{"deliver", p}, err.Error())
		return
	}
	to = h.To()
	b, why := w.check(t, o.From, to)
	if why != "" {
		refuse(why)
		return
	}
	if o.Capped {
		k := o.Sender
		w.sent[k] = slices.DeleteFunc(w.sent[k], func(at time.Time) bool { return w.sys.now().Sub(at) >= time.Minute })
		if len(w.sent[k]) >= MailCap {
			w.hold(t, o.From, p)
			return
		}
	}
	in := w.seatDir(b.t, b.seat).Inbox()
	dst := filepath.Join(in, name)
	if err := w.taskDir(b.t.ID).Mkdir(in); err != nil {
		w.once(t.ID, key{"deliver", p}, err.Error())
		return
	}
	if o.From != taskdir.Lead {
		// Seat-originated mail must never be hard-linked from a seat-writable dir into an inbox:
		// an open writable fd or second hard link in rw/ would let the seat rewrite the message's
		// from: header after delivery. Copy and stamp from the already-open fd into a fresh inode
		// inside the destination inbox instead.
		if err := deliverStamped(tasks, f, dst, fi.ModTime(), o.Sender); err != nil && !errors.Is(err, fs.ErrExist) {
			w.once(t.ID, key{"deliver", p}, err.Error())
			return
		}
	} else {
		// A header that runs past what HeadOf read may hold a from: line it did not see.
		if !h.StampedBy(o.Sender) || !whole {
			if err := tasks.Stamp(p, f, fi.ModTime(), o.Sender); err != nil {
				w.once(t.ID, key{"deliver", p}, err.Error())
				return
			}
		}
		// EEXIST is a pass that linked p and died before it removed p.
		if err := tasks.Link(p, dst); err != nil && !errors.Is(err, fs.ErrExist) {
			w.once(t.ID, key{"deliver", p}, err.Error())
			return
		}
	}
	if o.Capped {
		w.sent[o.Sender] = append(w.sent[o.Sender], w.sys.now())
	}
	tasks.RemoveAll(p)
}

// deliverStamped writes a fresh inode inside dst's dir (contained in tasks), reading from f with
// every header from: line replaced by a single leading "from: <sender>\n", preserving mtime at,
// then links it to dst so an existing dst returns fs.ErrExist untouched.
func deliverStamped(tasks taskdir.Dir, f *os.File, dst string, at time.Time, sender string) error {
	rel, err := filepath.Rel(string(tasks), dst)
	if err != nil {
		return err
	}
	rt, err := tasks.Root()
	if err != nil {
		return err
	}
	defer rt.Close()
	tmp, name, err := store.CreateTempAt(rt, filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer rt.Remove(name)
	r, wr := bufio.NewReader(f), bufio.NewWriter(tmp)
	_, err = wr.WriteString("from: " + sender + "\n")
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	for start, drop := true, false; err == nil; {
		l, rerr := r.ReadSlice('\n')
		if start && string(l) == "\n" {
			if _, err = wr.Write(l); err == nil {
				_, err = io.Copy(wr, r)
			}
			break
		}
		if start {
			drop = bytes.HasPrefix(l, []byte("from: "))
		}
		if !drop {
			_, err = wr.Write(l)
		}
		if rerr == io.EOF {
			break
		}
		start = rerr != bufio.ErrBufferFull
		if start {
			err = cmp.Or(err, rerr)
		}
	}
	if err = cmp.Or(err, wr.Flush(), tmp.Sync(), tmp.Close(), rt.Chtimes(name, at, at)); err != nil {
		return err
	}
	return store.LinkAt(rt, name, rel)
}

// keyPart is name as part of a notice key: a name that is not a uuid is keyed by its sha256, so a
// long or odd name still makes a short, plain key.
func keyPart(name string) string {
	if taskdir.IsMail(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])[:16]
}

// refusedNotice tells from, "lead" or a seat of t, why munsu refused its message name to to,
// "" when unread; a seat that never reads its mail again has its lead told instead. to comes
// from the seat's header and some whys repeat it, so the text cuts name, to and why.
func (w *watcher) refusedNotice(t *task.Task, from, name, to, why string) {
	part := keyPart(name)
	if part != name {
		name = esc.Ends(name, 60, 20)
	}
	k, whose := t.NoticeKey(task.NoticeRefusedMail, from, part), "your"
	if to != "" {
		name += " to " + esc.Ends(to, 60, 20)
	}
	st, _, _ := w.seatDir(t, from).ReadSeat()
	gone := ended(box{t, from}, st) != ""
	if gone {
		whose = seatTag(t, from) + "'s"
	}
	text := esc.OneLine(fmt.Sprintf("munsu refused %s message %s: %s", whose, name, esc.Ends(why, 150, 250)))
	if from == taskdir.Lead || gone {
		w.toLead(t, k, text)
		return
	}
	w.notice(box{t, from}, k, text)
}

// hold moves a seat's message over the cap into seats/<s>/held/, where it waits, undelivered,
// for munsu release; heldNotice tells the root lead.
func (w *watcher) hold(t *task.Task, s, p string) {
	dir := w.seatDir(t, s).Held()
	if err := cmp.Or(w.taskDir(t.ID).Mkdir(dir), w.taskDir(t.ID).Rename(p, filepath.Join(dir, filepath.Base(p)))); err != nil {
		w.once(t.ID, key{"hold", p}, err.Error())
	}
}

// heldNotice gives the root lead, who alone can release, one notice per hold, keyed by a held
// message: it is sent when no message in held/ has its notice, so a watcher that died after
// the move still sends it. The caller holds the flock, which release takes.
func (w *watcher) heldNotice(t *task.Task, s string) {
	dir := w.seatDir(t, s).Held()
	ents, _ := w.memo.list(dir, os.ReadDir)
	if len(ents) == 0 {
		return
	}
	k := t.NoticeKey(task.NoticeHeld, s, ents[0].Name())
	root, err := t.Root(w.e)
	if err != nil {
		w.once(t.ID, key{"notice", k.String()}, fmt.Sprintf("notice %s: no root lead gets it: %v", k, err))
		return
	}
	for _, d := range ents {
		if exists(filepath.Join(w.seatDir(root, taskdir.Lead).Inbox(), t.NoticeKey(task.NoticeHeld, s, d.Name()).String())) {
			return
		}
	}
	w.notice(box{root, taskdir.Lead}, k, fmt.Sprintf("seat %s/%s sent over %d messages in a minute; munsu holds the rest, undelivered, in %s. Read them there, then deliver them with munsu release %s/%s", t.ID, s, MailCap, dir, t.ID, s))
}

// check is the watcher's route check: from is "lead" or a seat of t, to is <id>/<seat>.
func (w *watcher) check(t *task.Task, from, to string) (box, string) {
	id, seat, _ := strings.Cut(to, "/")
	if id == t.ID {
		if ok, why := t.Layout.Route(from, seat); !ok {
			return box{}, why
		}
	} else if c, err := task.Load(w.e, id); err != nil || c.Parent != seatTag(t, from) {
		return box{}, fmt.Sprintf("%s does not lead task %s", from, id)
	} else if r, err := c.Layout.SeatRole(seat); err != nil || c.Layout.Roles[r].Access != layout.AccessWrite {
		return box{}, "a seat acting as a child's lead reaches only that child's writers"
	} else {
		t = c
	}
	if seat == taskdir.Lead {
		b, err := w.leadBox(t)
		if err != nil {
			return box{}, err.Error()
		}
		return b, ""
	}
	if err := t.NotSpawned(seat); err != nil {
		return box{}, err.Error()
	}
	return box{t, seat}, ""
}
