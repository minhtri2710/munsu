package task

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// The limits of the files attached to a task's messages. The per-task ones count every file in
// the task's attachment dir, sent or not.
const (
	AttachmentMax       = 10 << 20
	AttachmentsPerSend  = 10
	AttachmentsPerTask  = 50
	AttachmentTaskBytes = 100 << 20
)

// An upload is part-<name> while it arrives, new-<name> until a message takes it, then <name>.
// One of the first two older than uploadLife is abandoned and removed.
const (
	attachDir    = "attachments"
	partPrefix   = "part-"
	unsentPrefix = "new-"
	uploadLife   = time.Hour
)

// Attachment is a file taken for a message that has yet to be sent. Name is munsu's own, Label
// the cleaned name the sender gave. Keep the record where no seat can write it: a send takes
// the file only while it still has this size and digest.
type Attachment struct {
	UUID, Seat  string
	Name, Label string
	Size        int64
	Sum         [sha256.Size]byte
}

var extRE = regexp.MustCompile(`^\.[a-z0-9]{1,8}$`)

// lockRun locks task id while it is the run uuid and seat is one of its spawned seats.
func lockRun(e Env, id, seat, uuid string) (*Task, *store.Lock, error) {
	if err := leadTerminal(e); err != nil {
		return nil, nil, err
	}
	if err := ValidateID(id); err != nil {
		return nil, nil, err
	}
	lk, err := tryLockTask(e.Home, id)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil, &refusal.Refusal{Why: "task " + id + " is busy, so nothing was done", Step: "try again"}
	}
	if err != nil {
		return nil, nil, err
	}
	t, err := runSeat(e, id, seat, uuid)
	if err != nil {
		lk.Unlock()
		return nil, nil, err
	}
	return t, lk, nil
}

// tryLockTask takes task id's flock, waiting out a holder for 100 ms at most.
func tryLockTask(h store.Home, id string) (*store.Lock, error) {
	lk, err := store.TryLockTasks(h, []string{id})
	for end := time.Now().Add(100 * time.Millisecond); errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
		lk, err = store.TryLockTasks(h, []string{id})
	}
	return lk, err
}

func runSeat(e Env, id, seat, uuid string) (*Task, error) {
	t, err := load(e, id, true)
	if errors.As(err, new(*store.NoTask)) || err == nil && t.UUID != uuid {
		return nil, &refusal.Refusal{Why: "this run of task " + id + " is stopped", Step: "reload the page", Cause: ErrStopped}
	}
	if err != nil {
		return nil, err
	}
	if _, _, rerr := t.role(seat); rerr != nil || seat == taskdir.Lead {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("task %s has no seat %s", id, seat), Step: "list its seats with munsu ls " + id}
	}
	if err := t.NotSpawned(seat); err != nil {
		return nil, err
	}
	return t, nil
}

// SaveAttachment streams body, the file the sender calls label, into the attachment dir of the
// run uuid of task id, for a later message to seat.
func SaveAttachment(e Env, id, seat, uuid, label string, body io.Reader) (a Attachment, err error) {
	t, lk, err := lockRun(e, id, seat, uuid)
	if err != nil {
		return a, err
	}
	defer func() {
		if lk != nil {
			lk.Unlock()
		}
	}()
	rt, err := t.dir.OpenReal(filepath.Join(string(t.dir), attachDir), true)
	if err != nil {
		return a, err
	}
	defer rt.Close()
	// Each upload still arriving may yet be a whole file, so as many run at once as would fit.
	if err := attachRoom(rt, e, id, "", AttachmentMax, 0); err != nil {
		return a, err
	}
	a = Attachment{UUID: uuid, Seat: seat, Label: cleanLabel(label)}
	a.Name = strings.ToLower(rand.Text())
	if ext := strings.ToLower(filepath.Ext(a.Label)); extRE.MatchString(ext) {
		a.Name += ext
	}
	part := partPrefix + a.Name
	f, err := rt.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return a, err
	}
	// Gone once renamed; left by any failure.
	defer func() { _ = rt.Remove(part) }()
	lk.Unlock()
	lk = nil
	sum := sha256.New()
	a.Size, err = io.Copy(io.MultiWriter(f, sum), io.LimitReader(body, AttachmentMax+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return a, fmt.Errorf("the upload did not arrive whole: %w", err)
	}
	if a.Size > AttachmentMax {
		return a, &refusal.Refusal{Why: fmt.Sprintf("%s is over the %d MiB cap of one file", a.Label, AttachmentMax>>20), Step: "attach a smaller file", Cause: ErrTooLarge}
	}
	copy(a.Sum[:], sum.Sum(nil))
	if _, lk, err = lockRun(e, id, seat, uuid); err != nil {
		return a, err
	}
	if err := attachRoom(rt, e, id, part, 0, a.Size); err != nil {
		return a, err
	}
	return a, store.RenameAt(rt, part, unsentPrefix+a.Name)
}

// ErrTooLarge is the cause of a refusal of an upload over a limit.
var ErrTooLarge = errors.New("over an attachment limit")

// attachRoom removes abandoned uploads and refuses a file of size bytes that does not fit beside
// the rest, but skip. An upload still arriving counts as at least arriving bytes.
func attachRoom(rt *os.Root, e Env, id, skip string, arriving, size int64) error {
	ents, err := taskdir.ListIn(rt)
	if err != nil {
		return err
	}
	n, total, now := 0, int64(0), e.Sys.now()
	for _, d := range ents {
		name := d.Name()
		if name == skip {
			continue
		}
		fi, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if (strings.HasPrefix(name, partPrefix) || strings.HasPrefix(name, unsentPrefix)) && now.Sub(fi.ModTime()) > uploadLife {
			if err := rt.RemoveAll(name); err != nil {
				return err
			}
			continue
		}
		n++
		if strings.HasPrefix(name, partPrefix) {
			total += max(fi.Size(), arriving)
		} else {
			total += fi.Size()
		}
	}
	if n >= AttachmentsPerTask || total+size > AttachmentTaskBytes || arriving > 0 && total >= AttachmentTaskBytes {
		return &refusal.Refusal{Why: fmt.Sprintf("task %s holds %s of %d allowed, of %d MiB in all, unsent uploads included", id, Count(n, "attached file"), AttachmentsPerTask, AttachmentTaskBytes>>20), Step: "an unsent upload is removed after an hour, and sent files with the task", Cause: ErrTooLarge}
	}
	return nil
}

func cleanLabel(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = s[strings.LastIndexAny(s, `/\`)+1:]
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s))
	for utf8.RuneCountInString(s) > 80 {
		// Keep the end, which holds the extension.
		_, n := utf8.DecodeRuneInString(s)
		s = s[n:]
	}
	if s == "" || s == "." || s == ".." {
		return "file"
	}
	return s
}

// SendAt is Send from the lead to seat of the run uuid of task id, under the task flock, with
// the paths of files added to the text. A refusal or failure sends nothing and leaves files
// unsent.
func SendAt(e Env, id, seat, uuid string, text []byte, files []Attachment, steer bool) (why string, err error) {
	t, lk, err := lockRun(e, id, seat, uuid)
	if err != nil {
		return "", err
	}
	defer lk.Unlock()
	to := id + "/" + seat
	if len(files) == 0 {
		return Send(e, to, text, false, steer)
	}
	if len(files) > AttachmentsPerSend {
		return "", &refusal.Refusal{Why: fmt.Sprintf("a message takes at most %d files", AttachmentsPerSend), Step: "send the rest in another message"}
	}
	dir := filepath.Join(string(t.dir), attachDir)
	rt, err := t.dir.OpenReal(dir, false)
	if err != nil {
		return "", err
	}
	defer rt.Close()
	var list strings.Builder
	if len(bytes.TrimSpace(text)) > 0 {
		list.Write(text)
		list.WriteString("\n\n")
	}
	list.WriteString("Attached files:\n")
	for _, a := range files {
		if a.UUID != uuid || a.Seat != seat {
			return "", &refusal.Refusal{Why: a.Label + " was attached for another seat", Step: "attach it again"}
		}
		if err := a.unchanged(rt, filepath.Join(dir, unsentPrefix+a.Name)); err != nil {
			return "", err
		}
		fmt.Fprintf(&list, "- %s (%s)\n", filepath.Join(dir, a.Name), a.Label)
	}
	var moved []string
	back := func() {
		for _, name := range moved {
			_ = rt.Rename(name, unsentPrefix+name)
		}
	}
	for _, a := range files {
		if err := store.RenameAt(rt, unsentPrefix+a.Name, a.Name); err != nil {
			back()
			return "", err
		}
		moved = append(moved, a.Name)
	}
	if why, err = Send(e, to, []byte(list.String()), false, steer); err != nil {
		back()
	}
	return why, err
}

// unchanged refuses the unsent file of a that is not, byte for byte, what was uploaded.
func (a Attachment) unchanged(rt *os.Root, full string) error {
	changed := &refusal.Refusal{Why: a.Label + " changed or was removed since it was attached, so nothing was sent", Step: "attach it again"}
	f, err := store.OpenNoFollowAt(rt, unsentPrefix+a.Name, full)
	if errors.Is(err, fs.ErrNotExist) {
		return changed
	}
	if err != nil {
		return errors.Join(changed, err)
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(f, a.Size+1))
	if err != nil {
		return err
	}
	if n != a.Size || [sha256.Size]byte(sum.Sum(nil)) != a.Sum {
		return changed
	}
	return nil
}

// The bounds of a file lookup: how much of git's list it reads and how many paths it returns.
const (
	fileListMax = 4 << 20
	fileHits    = 50
)

// SeatFiles lists the files git tracks in seat's own tree whose path holds q, in the run uuid,
// and reports whether it left some out.
func SeatFiles(ctx context.Context, e Env, id, seat, uuid, q string) (files []string, cut bool, err error) {
	t, lk, err := lockRun(e, id, seat, uuid)
	if err != nil {
		return nil, false, err
	}
	lk.Unlock()
	s, err := t.seat(seat)
	if err != nil {
		return nil, false, err
	}
	none := &refusal.Refusal{Why: "seat " + t.tag(seat) + " has no tree, so it has no files to name", Step: "name a path in your text"}
	if s.Tree.Path == "" || e.Config == nil {
		return nil, false, none
	}
	tree, err := t.owned(ctx, e, seat, s)
	if err != nil {
		return nil, false, err
	}
	if tree.Path == "" {
		return nil, false, none
	}
	_, p, err := t.provider(e, s.Provider, seat, t.deliver(e))
	if err != nil {
		return nil, false, err
	}
	env := e.Config.Projects[t.Project].CacheEnv
	if tree, err = worktree.VerifyFast(ctx, e.Git("", env), p, tree.Path); err != nil {
		return nil, false, refusal.Lead("seat "+t.tag(seat)+" tree failed adoption: ", err, "")
	}
	out, cut, err := e.Git(tree.Path, env).RunRaw(ctx, fileListMax, "--no-optional-locks", "ls-files", "-z", "--cached")
	if err != nil {
		return nil, false, err
	}
	// The last element is what follows the last NUL: nothing, or a path the cap cut.
	all := strings.Split(out, "\x00")
	all = all[:len(all)-1]
	q = strings.ToLower(q)
	for _, f := range all {
		if !filepath.IsLocal(f) || !utf8.ValidString(f) || strings.ContainsFunc(f, unicode.IsControl) || !strings.Contains(strings.ToLower(f), q) {
			continue
		}
		if len(files) == fileHits {
			return files, true, nil
		}
		files = append(files, f)
	}
	return slices.Clip(files), cut, nil
}
