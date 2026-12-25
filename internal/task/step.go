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
	// Handed is what the steps this one needs handed on to its brief.
	Handed  []HandedOn
	Reasons []string
	Checks  []CheckEvidence
	Files   int
	Paths   []string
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
	r.Handed = t.Handed
	if r.Sha, err = t.HandedIn(); err != nil {
		return r, err
	}
	if r.Sha == "" {
		r.Reply, err = t.reply()
		r.Reply = shown(r.Reply)
		return r, err
	}
	_, v, err := handInRecords(e, id, uuid, r.Sha)
	if err != nil {
		return r, err
	}
	r.Checks, r.Partial = v.Evidence.Results, v.Evidence.Partial
	r.Summary, err = t.handInBody(seat, r.Sha)
	if r.Summary = shown(r.Summary); err != nil {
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

// reply is a headless hand-in seat's last reply, "" for any other seat: a screen is never read.
func (t *Task) reply() (string, error) {
	seat := t.HandinSeat()
	if seat == "" || !t.Headless(seat) {
		return "", nil
	}
	lines, err := LastScreen(t.SeatDir(seat))
	return strings.Join(lines, "\n"), err
}

// StepLeft is what a run of a task left for a step that needs it. Unread is that its text is
// there and could not be read.
type StepLeft struct {
	Project, Text string
	Unread        bool
}

// StepText reads what run uuid of task id left: the text its hand-in seat gave with hand-in sha,
// or with no sha its reply when it handed nothing in, as the seat wrote it: Quoted makes it fit
// for a brief. err is a task that cannot be read; a text that cannot is Unread.
func StepText(e Env, id, uuid, sha string) (StepLeft, error) {
	t, err := LoadAs(e, id, uuid)
	if err != nil {
		return StepLeft{}, err
	}
	l := StepLeft{Project: t.Project}
	handed, err := t.HandedIn()
	if err != nil {
		return l, err
	}
	switch {
	case sha != "":
		l.Text, err = t.handInBody(t.HandinSeat(), sha)
	case handed == "":
		l.Text, err = t.reply()
	}
	l.Unread = err != nil
	return l, nil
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
	return Shared(string(b)), nil
}
