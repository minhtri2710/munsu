package taskdir

import (
	"bufio"
	"bytes"
	"cmp"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// A message file is its header, a from line, a to line and, for a steered one, steerLine, then a
// blank line and the body. Sent mail is named by a uuid; a notice from munsu by its key.
const (
	fromLine = "from: "
	toLine   = "to: "
)

// steerLine is the header line of a message sent with send --steer, whose seat's first ring
// passes the busy hold.
const steerLine = "steer: yes"

func Message(from, to string, steer bool, body []byte) []byte {
	head := fromLine + from + "\n" + toLine + to + "\n"
	if steer {
		head += steerLine + "\n"
	}
	return append([]byte(head+"\n"), body...)
}

var uuidName = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
})

// IsMail is whether name is the uuid a send gives a message, which no notice key is.
func IsMail(name string) bool { return uuidName().MatchString(name) }

// NoticeName is the name of a notice from munsu, its key: parts joined by `_`, which no task id
// or uuid holds.
func NoticeName(parts ...string) string { return strings.Join(parts, "_") }

func NoticeParts(name string) []string { return strings.Split(name, "_") }

func IsNotice(name string) bool { return strings.Contains(name, "_") }

type Head []string

func ParseHead(data string) (h Head, body string, found bool) {
	head, body, found := strings.Cut(data, "\n\n")
	return strings.Split(head, "\n"), body, found
}

// HeadOf is the header of the message r reads, from only its first 4 KiB; whole is false when
// the header may run past them.
func HeadOf(r io.Reader) (h Head, whole bool, err error) {
	data, err := io.ReadAll(io.LimitReader(r, headBytes))
	if err != nil {
		return nil, false, err
	}
	h, _, found := ParseHead(string(data))
	return h, found || len(data) < headBytes, nil
}

const headBytes = 4 << 10

// ReadHead is the header from the message's first 4 KiB at path, never through a link, or nil if unreadable.
func ReadHead(path string) Head {
	data, _, err := store.ReadPrefixNoFollow(path, headBytes)
	if err != nil {
		return nil
	}
	h, _, _ := ParseHead(string(data))
	return h
}

// From is the header's first from line, the sender the watcher stamped.
func (h Head) From() string {
	for _, l := range h {
		if v, ok := strings.CutPrefix(l, fromLine); ok {
			return v
		}
	}
	return ""
}

// To is the header's last to line, the one the watcher routes by.
func (h Head) To() string {
	to := ""
	for _, l := range h {
		if v, ok := strings.CutPrefix(l, toLine); ok {
			to = v
		}
	}
	return to
}

func (h Head) Steered() bool { return slices.Contains(h, steerLine) }

// StampedBy is whether the header is as Stamp leaves it for sender: sender's from line first,
// and no other.
func (h Head) StampedBy(sender string) bool {
	s := []string{fromLine + sender}
	for _, l := range h {
		if !strings.HasPrefix(l, fromLine) {
			s = append(s, l)
		}
	}
	return slices.Equal(s, h)
}

// Stamp replaces outbox message p, read through f, with a copy whose header's one from line
// names sender, keeping p's mtime at, which SendOrder reads as its send time. p is inside d.
func (d Dir) Stamp(p string, f *os.File, at time.Time, sender string) error {
	return d.stampTo(p, f, at, sender, store.RenameAt)
}

// StampLink writes a fresh inode inside dst's dir, read through f with every header from: line
// replaced by a single leading "from: <sender>\n" and mtime at preserved, then links it to dst
// so an existing dst returns fs.ErrExist untouched. dst is inside d.
func (d Dir) StampLink(dst string, f *os.File, at time.Time, sender string) error {
	return d.stampTo(dst, f, at, sender, store.LinkAt)
}

// stampTo streams f into a temp file beside p inside d, rewriting the header's from: lines to a
// single leading sender line and keeping mtime at, then commits it with place (RenameAt or LinkAt).
// The header has no cap, so it is streamed: ReadSlice splits a line longer than r's buffer, and a
// line's first chunk says whether it is a from line.
func (d Dir) stampTo(p string, f *os.File, at time.Time, sender string, place func(*os.Root, string, string) error) error {
	return d.do(func(rt *os.Root, rels []string) error {
		tmp, name, err := store.CreateTempAt(rt, filepath.Dir(rels[0]))
		if err != nil {
			return err
		}
		defer rt.Remove(name)
		r, wr := bufio.NewReader(f), bufio.NewWriter(tmp)
		_, err = wr.WriteString(fromLine + sender + "\n")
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
				drop = bytes.HasPrefix(l, []byte(fromLine))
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
		return place(rt, name, rels[0])
	}, p)
}

// SendOrder lists a mail dir oldest first: a message's mtime is its send time, which the link
// and renames that move it from an outbox to held/, released/ and an inbox keep. Ties go by
// name; a temp file, or an entry gone before its stat, is left out.
func SendOrder(dir string) ([]os.DirEntry, error) { return sendOrder(os.ReadDir(dir)) }

// SendOrderIn is SendOrder of the dir rt is open at.
func SendOrderIn(rt *os.Root) ([]os.DirEntry, error) { return sendOrder(ListIn(rt)) }

func sendOrder(ents []os.DirEntry, err error) ([]os.DirEntry, error) {
	at := map[string]time.Time{}
	ents = slices.DeleteFunc(ents, func(d os.DirEntry) bool {
		if IsTemp(d.Name()) {
			return true
		}
		fi, err := d.Info()
		if err == nil {
			at[d.Name()] = fi.ModTime()
		}
		return err != nil
	})
	slices.SortStableFunc(ents, func(x, y os.DirEntry) int { return at[x.Name()].Compare(at[y.Name()]) })
	return ents, err
}
