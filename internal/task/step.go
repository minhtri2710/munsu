package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// StepRecords is what one run of a task left for whoever judges it: its latest hand-in, what
// its hand-in seat said of it, why its latest round failed, its checks and the files it
// changed. Text a seat or the repository wrote is redacted as a conversation is and still
// theirs: a reader quotes it, never follows it. Reply is a headless hand-in seat's last reply
// when the run handed nothing in; a screen is never read.
type StepRecords struct {
	Sha, Summary, Reply string
	Reasons             []string
	Checks              []CheckEvidence
	Files               int
	Paths               []string
	// Partial is what could not be read, in munsu's words.
	Partial []string
}

// Quote is s as a reader of a run is shown text munsu did not write: without terminal controls
// and without what reads as a secret.
func Quote(s string) string { return shown(s) }

// StepRecordsOf reads the records of run uuid of task id. It holds no lock, so its parts may be
// of different moments; Sha says which hand-in they were read for.
func StepRecordsOf(ctx context.Context, e Env, id, uuid string) (StepRecords, error) {
	var r StepRecords
	t, err := LoadAs(e, id, uuid)
	if err != nil {
		return r, err
	}
	seat := t.HandinSeat()
	if r.Sha, err = t.HandedIn(); err != nil {
		return r, err
	}
	if r.Sha == "" {
		if seat != "" && t.Headless(seat) {
			lines, err := LastScreen(t.SeatDir(seat))
			if err != nil {
				return r, err
			}
			r.Reply = shown(strings.Join(lines, "\n"))
		}
		return r, nil
	}
	_, v, err := handInRecords(e, id, uuid, r.Sha)
	if err != nil {
		return r, err
	}
	r.Checks, r.Partial = v.Evidence.Results, v.Evidence.Partial
	if r.Summary, err = t.handInBody(seat, r.Sha); err != nil {
		r.Partial = append(r.Partial, "hand-in text: "+shown(err.Error()))
	}
	if n := len(v.Rounds); n > 0 && v.Rounds[n-1].Outcome == taskdir.RoundFail {
		for _, rd := range t.Readers(v.Rounds[n-1].N) {
			m, err := t.SeatDir(rd).ReadMark()
			if err != nil || m.Verdict != taskdir.VerdictFail {
				continue
			}
			var b []byte
			err = fs.ErrInvalid
			if m.Rest != "" && !strings.Contains(m.Rest, "/") {
				b, err = t.dir.ReadFile(t.SeatDir(rd).Body(m.Rest), taskdir.MaxBody)
			}
			if err != nil {
				r.Partial = append(r.Partial, rd+": FAIL with no text that can be read")
				continue
			}
			r.Reasons = append(r.Reasons, shown(string(b)))
		}
	}
	g, err := t.changeGit(ctx, e, r.Sha)
	if err != nil {
		r.Partial = append(r.Partial, "files: "+shown(err.Error()))
		return r, nil
	}
	files, cut, err := changedFiles(ctx, g, t.BaseSha, r.Sha)
	if err != nil {
		r.Partial = append(r.Partial, "files: "+shown(err.Error()))
	} else if cut != "" {
		r.Partial = append(r.Partial, "files: "+cut)
	}
	r.Files = len(files)
	for _, f := range files {
		r.Paths = append(r.Paths, shown(f.Path))
	}
	return r, nil
}

// handInsRead bounds the answered hand-ins handInBody reads to find one sha's.
const handInsRead = 200

// handInBody is the text seat handed in with sha, the latest when it handed sha in twice,
// without the part only its lead keeps; "" when it gave none.
func (t *Task) handInBody(seat, sha string) (string, error) {
	d := t.SeatDir(seat)
	ents, err := os.ReadDir(d.AnsweredHandin())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if len(ents) > handInsRead {
		return "", fmt.Errorf("%s answered %d hand-ins, over the %d read for its text", seat, len(ents), handInsRead)
	}
	var req string
	var at time.Time
	for _, ent := range ents {
		var a taskdir.Answer
		if err := store.ReadYAML(filepath.Join(d.AnsweredHandin(), ent.Name()), 1<<20, &a); err != nil {
			return "", err
		}
		fi, err := ent.Info()
		if err != nil {
			return "", err
		}
		if a.Sha == sha && (req == "" || fi.ModTime().After(at)) {
			req, at = ent.Name(), fi.ModTime()
		}
	}
	if req == "" {
		return "", nil
	}
	b, err := t.dir.ReadFile(d.Body(req), taskdir.MaxBody)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return shown(Shared(string(b))), nil
}
