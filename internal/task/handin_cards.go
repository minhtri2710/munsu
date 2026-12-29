package task

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// cardSummary caps a verdict card's summary.
const cardSummary = 2000

// HandInCard is one hand-in or verdict as a seat's conversation shows it. Summary is stripped
// and redacted, since a seat wrote it.
type HandInCard struct {
	ID        string          `json:"id"`
	At        time.Time       `json:"at"`
	Type      string          `json:"type"`
	Sha       string          `json:"sha"`
	Round     int             `json:"round,omitempty"`
	Seat      string          `json:"seat"`
	Verdict   taskdir.Verdict `json:"verdict,omitempty"`
	Dismissed bool            `json:"dismissed,omitempty"`
	Summary   string          `json:"summary,omitempty"`
}

// HandInCards is what seat of run uuid of task id has to show, oldest first: the hand-in seat
// its hand-ins and every reader's verdict, a reader its own verdict.
func HandInCards(e Env, id, uuid, seat string) ([]HandInCard, error) {
	t, err := changesTask(e, id, uuid)
	if err != nil {
		return nil, err
	}
	writer := seat == t.HandinSeat()
	cards := []HandInCard{}
	if writer {
		events, err := t.dir.ReadEvents(0)
		if err != nil {
			return nil, err
		}
		for _, ev := range events {
			if ev.Kind == taskdir.EventHandinUnreviewed && taskdir.ValidSHA(ev.Detail) {
				cards = append(cards, HandInCard{ID: "handin:" + strconv.FormatInt(ev.Seq, 10), At: ev.Time, Type: "handin", Sha: ev.Detail, Seat: seat})
			}
		}
	}
	rs, err := t.dir.Rounds()
	if err != nil {
		return nil, err
	}
	rt, err := t.dir.Root()
	if err != nil {
		return nil, err
	}
	defer rt.Close()
	for _, rd := range rs {
		for _, reader := range t.Readers(rd.N) {
			if !writer && reader != seat {
				continue
			}
			d := t.SeatDir(reader)
			// A verdict reached through a link is another seat's, or none of the task's: no card.
			at, ok := verdictTime(rt, string(t.dir), d.Verdict())
			if !ok {
				continue
			}
			var gaps []string
			rev := t.reviewEvidence(rd, reader, &gaps)
			c := HandInCard{ID: "verdict:" + reader, At: at, Type: "verdict", Sha: rd.Sha, Round: rd.N, Seat: reader,
				Verdict: rev.Verdict, Dismissed: rev.Dismissed, Summary: t.verdictSummary(reader)}
			cards = append(cards, c)
		}
	}
	slices.SortStableFunc(cards, func(a, b HandInCard) int { return a.At.Compare(b.At) })
	return cards, nil
}

// verdictTime is when the verdict file p of task dir was written. ok is false unless p is a
// regular file reached from dir through real directories only.
func verdictTime(rt *os.Root, dir, p string) (time.Time, bool) {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return time.Time{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for i := range parts {
		fi, err := rt.Lstat(filepath.Join(parts[:i+1]...))
		switch {
		case err != nil:
			return time.Time{}, false
		case i < len(parts)-1:
			if !fi.IsDir() {
				return time.Time{}, false
			}
		case fi.Mode().IsRegular():
			return fi.ModTime().UTC(), true
		}
	}
	return time.Time{}, false
}

// verdictSummary is the body of reader seat's verdict, or why it gave none.
func (t *Task) verdictSummary(seat string) string {
	d := t.SeatDir(seat)
	m, err := d.ReadMark()
	if err != nil {
		return ""
	}
	text := m.Rest
	if m.Verdict == taskdir.VerdictPass || m.Verdict == taskdir.VerdictFail {
		text = ""
		if m.Rest != "" && !strings.Contains(m.Rest, "/") {
			if b, err := t.dir.ReadFile(d.Body(m.Rest), taskdir.MaxBody); err == nil {
				text = string(b)
			}
		}
	}
	// Redacted before the cut, which could otherwise leave a part of a key.
	text = strings.TrimSpace(redact.Text(esc.Strip(text)))
	if len(text) > cardSummary {
		n := cardSummary
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n] + " …"
	}
	return text
}
