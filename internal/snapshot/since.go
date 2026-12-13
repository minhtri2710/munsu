package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// Changes is ls <id> --since: the sections of a task's compact view that changed since the read
// that gave the cursor. Each section in Changed replaces the one the reader holds, so a field it
// leaves out is empty now; a section not in it is as it was. Reset names why every section
// follows instead; Unchanged is a read where nothing changed.
type Changes struct {
	Unchanged   bool         `json:"unchanged,omitempty"`
	Reset       string       `json:"reset,omitempty"`
	Changed     []string     `json:"changed,omitempty"`
	Watcher     string       `json:"watcher,omitempty"`
	ConfigError string       `json:"config_error,omitempty"`
	Steps       []string     `json:"steps,omitempty"`
	Task        *CompactTask `json:"task,omitempty"`
	Cursor      string       `json:"cursor"`
}

// The sections of a compact task: head is the watcher, config error and steps; task is the rest
// but the round, exchanges and seats, each seat its own section.
const (
	secHead      = "head"
	secTask      = "task"
	secRound     = "round"
	secExchanges = "exchanges"
	secSeat      = "seat "
)

// A cursor is the hash of the task's uuid, then a key hash and a value hash per section, then a
// checksum of the rest; it holds no state a reader could act on, only what tells a change.
const (
	idLen, keyLen, valLen, sumLen = 6, 4, 6, 4
	maxSections                   = 1024
)

// maxCursor bounds the --since text munsu decodes.
var maxCursor = base64.RawURLEncoding.EncodedLen(idLen + maxSections*(keyLen+valLen) + sumLen)

func sum(n int, parts ...string) []byte {
	h := sha256.New()
	for _, p := range parts {
		binary.Write(h, binary.BigEndian, uint32(len(p)))
		io.WriteString(h, p)
	}
	return h.Sum(nil)[:n]
}

// sections is c's one task cut into its sections, each as JSON.
func sections(c Compact) map[string]string {
	t := c.Tasks[0]
	out := map[string]string{}
	put := func(k string, v any) {
		b, _ := json.Marshal(v)
		out[k] = string(b)
	}
	put(secHead, []any{c.Watcher, c.ConfigError, c.Steps})
	head := t
	head.Rounds, head.Round, head.Exchanges, head.Seats = 0, nil, nil, nil
	put(secTask, head)
	put(secRound, []any{t.Rounds, t.Round})
	put(secExchanges, t.Exchanges)
	for _, s := range t.Seats {
		put(secSeat+s.Name, s)
	}
	return out
}

// Cursor is the cursor of c, a view of one task.
func Cursor(c Compact) string {
	secs := sections(c)
	b := sum(idLen, c.Tasks[0].UUID)
	for _, k := range slices.Sorted(maps.Keys(secs)) {
		b = append(append(b, sum(keyLen, k)...), sum(valLen, secs[k])...)
	}
	return base64.RawURLEncoding.EncodeToString(append(b, sum(sumLen, string(b))...))
}

// Since is c, a view of one task, as the changes since the read that gave cursor.
func Since(c Compact, cursor string) Changes {
	t := c.Tasks[0]
	ch := Changes{Cursor: Cursor(c), Task: &CompactTask{ID: t.ID}}
	secs := sections(c)
	full := func(why string) Changes {
		ch.Reset, ch.Changed, ch.Task = why, slices.Sorted(maps.Keys(secs)), &t
		ch.Watcher, ch.ConfigError, ch.Steps = c.Watcher, c.ConfigError, c.Steps
		return ch
	}
	held, why := decode(cursor)
	switch {
	case why != "":
		return full(why)
	case !bytes.Equal(held.id, sum(idLen, t.UUID)):
		return full("the cursor is of another task, or of an earlier task with id " + t.ID)
	}
	byKey := map[string]string{}
	for k := range secs {
		byKey[string(sum(keyLen, k))] = k
	}
	for k := range held.vals {
		if _, ok := byKey[k]; !ok {
			return full("a section the cursor holds is gone, such as a seat")
		}
	}
	for _, k := range slices.Sorted(maps.Keys(secs)) {
		if v, ok := held.vals[string(sum(keyLen, k))]; ok && v == string(sum(valLen, secs[k])) {
			continue
		}
		ch.Changed = append(ch.Changed, k)
		switch {
		case k == secHead:
			ch.Watcher, ch.ConfigError, ch.Steps = c.Watcher, c.ConfigError, c.Steps
		case k == secTask:
			seats, rounds, round, xs := ch.Task.Seats, ch.Task.Rounds, ch.Task.Round, ch.Task.Exchanges
			*ch.Task = t
			ch.Task.Seats, ch.Task.Rounds, ch.Task.Round, ch.Task.Exchanges = seats, rounds, round, xs
		case k == secRound:
			ch.Task.Rounds, ch.Task.Round = t.Rounds, t.Round
		case k == secExchanges:
			ch.Task.Exchanges = t.Exchanges
		default:
			i := slices.IndexFunc(t.Seats, func(s CompactSeat) bool { return secSeat+s.Name == k })
			ch.Task.Seats = append(ch.Task.Seats, t.Seats[i])
		}
	}
	if len(ch.Changed) == 0 {
		ch.Unchanged, ch.Task = true, nil
	}
	return ch
}

type held struct {
	id   []byte
	vals map[string]string
}

// decode reads a cursor, or says why it is not one munsu gave.
func decode(cursor string) (held, string) {
	const bad = "the cursor is not one munsu ls --compact printed"
	if len(cursor) > maxCursor {
		return held{}, bad
	}
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(b) < idLen+sumLen || (len(b)-idLen-sumLen)%(keyLen+valLen) != 0 {
		return held{}, bad
	}
	body := b[:len(b)-sumLen]
	if !bytes.Equal(b[len(body):], sum(sumLen, string(body))) {
		return held{}, bad
	}
	h := held{id: body[:idLen], vals: map[string]string{}}
	for p := body[idLen:]; len(p) > 0; p = p[keyLen+valLen:] {
		h.vals[string(p[:keyLen])] = string(p[keyLen : keyLen+valLen])
	}
	return h, ""
}

// RenderChanges prints ch: unchanged, or why it resets, then the sections that changed.
func RenderChanges(w io.Writer, ch Changes) {
	switch {
	case ch.Unchanged:
		fmt.Fprintln(w, "unchanged")
	case ch.Reset != "":
		fmt.Fprintln(w, "reset: "+ch.Reset)
	default:
		fmt.Fprintln(w, "changed: "+strings.Join(ch.Changed, ", "))
	}
	if slices.Contains(ch.Changed, secHead) {
		fmt.Fprintf(w, "watcher %s\n", ch.Watcher)
		if ch.ConfigError != "" {
			fmt.Fprintln(w, "! "+ConfigDoesNotLoad+": "+ch.ConfigError)
		}
		for _, s := range ch.Steps {
			fmt.Fprintln(w, "→ "+s)
		}
	}
	if ch.Task != nil {
		renderTask(w, *ch.Task)
	}
	fmt.Fprintln(w, "cursor "+ch.Cursor)
}
