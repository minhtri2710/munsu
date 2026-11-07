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
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// A message file is its header, a from line, a to line and, for a steered one, Steer, then a
// blank line and the body. Sent mail is named by a uuid; a notice from munsu by its key.
const (
	fromLine = "from: "
	toLine   = "to: "
)

// Steer is the header line of a message sent with send --steer, whose seat's first ring passes
// the busy hold.
const Steer = "steer: yes"

// Message is the message file from from to to with body.
func Message(from, to string, steer bool, body []byte) []byte {
	head := fromLine + from + "\n" + toLine + to + "\n"
	if steer {
		head += Steer + "\n"
	}
	return append([]byte(head+"\n"), body...)
}

var uuidName = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsMail is whether name is the uuid a send gives a message, which no notice key is.
func IsMail(name string) bool { return uuidName.MatchString(name) }

// NoticeName is the name of a notice from munsu, its key: parts joined by `_`, which no task id
// or uuid holds.
func NoticeName(parts ...string) string { return strings.Join(parts, "_") }

// NoticeParts splits a notice's name back into the parts NoticeName joined.
func NoticeParts(name string) []string { return strings.Split(name, "_") }

// IsNotice is whether name is a notice's, a key NoticeName made.
func IsNotice(name string) bool { return strings.Contains(name, "_") }

// Head is a message's header, line by line.
type Head []string

// ParseHead splits message data at its first blank line into its header and body; found is
// whether data has one.
func ParseHead(data string) (h Head, body string, found bool) {
	head, body, found := strings.Cut(data, "\n\n")
	return strings.Split(head, "\n"), body, found
}

// ReadHead is the header of the message at path, read as the watcher's deliver reads it: never
// through a link, and only its first 4 KiB.
func ReadHead(path string) Head {
	f, err := store.OpenNoFollow(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 4<<10))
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

// Steered is whether the header holds Steer.
func (h Head) Steered() bool { return slices.Contains(h, Steer) }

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
// names sender, keeping p's mtime at, which SendOrder reads as its send time. own is the seat
// dir that holds p. The header has no cap, so it is streamed: ReadSlice splits a line longer than
// r's buffer, and a line's first chunk says whether it is a from line.
func Stamp(own, p string, f *os.File, at time.Time, sender string) error {
	tmp, err := Temp(filepath.Dir(p))
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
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
	if err = cmp.Or(err, wr.Flush(), tmp.Sync(), tmp.Close(), os.Chtimes(tmp.Name(), at, at)); err != nil {
		return err
	}
	return store.Rename(own, tmp.Name(), p)
}

// SendOrder lists a mail dir oldest first: a message's mtime is its send time, which the link
// and renames that move it from an outbox to held/, released/ and an inbox keep. Ties go by
// name; an entry gone before its stat is left out.
func SendOrder(dir string) ([]os.DirEntry, error) {
	ents, err := os.ReadDir(dir)
	at := map[string]time.Time{}
	ents = slices.DeleteFunc(ents, func(d os.DirEntry) bool {
		fi, err := d.Info()
		if err == nil {
			at[d.Name()] = fi.ModTime()
		}
		return err != nil
	})
	slices.SortStableFunc(ents, func(x, y os.DirEntry) int { return at[x.Name()].Compare(at[y.Name()]) })
	return ents, err
}
