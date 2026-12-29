package task

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// RunInbox is where munsu tells the lead of formula run id, and where the lead's acks go.
func RunInbox(h store.Home, id string) (in, ack string) {
	return h.FormulaRuns(id, "inbox"), h.FormulaRuns(id, "ack")
}

// TellRun writes lead, a text AdoptLead gave, message n of run id of project, and owes him a ring
// for it. The same n and text again is the same message, with no ring of its own. The ring is owed
// first, and none goes out before its message is there, so a crash between the two loses neither.
func TellRun(e Env, id, project, lead string, n int, text string) error {
	in, _ := RunInbox(e.Home, id)
	d := taskdir.Dir(e.Home.FormulaRuns(id))
	if err := d.Mkdir(in); err != nil {
		return err
	}
	name := taskdir.NoticeName("run", id, strconv.Itoa(n), fmt.Sprintf("%x", sha256.Sum256([]byte(text)))[:16])
	if _, err := os.Lstat(filepath.Join(in, name)); err == nil {
		return nil
	}
	r := RunRing{ID: id, Host: e.Config.Host(project)}
	if err := r.Lead.UnmarshalText([]byte(lead)); err != nil {
		return err
	}
	if c := r.Lead.Chat(); c != "" {
		if err := store.WriteFile(runChat(e.Home, id), []byte(c), 0o600); err != nil {
			return err
		}
	}
	if !r.Lead.IsZero() {
		if err := os.MkdirAll(e.Home.FormulaRuns(".ring"), 0o700); err != nil {
			return err
		}
		if err := store.WriteYAML(owedRing(e.Home, name), r); err != nil {
			return err
		}
	}
	if err := d.Put(in, name, taskdir.Message("munsu", taskdir.Lead, false, []byte(text)), time.Now()); !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// runBoxes are the lead's boxes of the formula runs, one for each run munsu told of, or with wait
// one for each that still moves or holds an unacked message.
func runBoxes(e Env, wait bool) ([]inboxDir, error) {
	ents, err := os.ReadDir(e.Home.FormulaRuns())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []inboxDir
	for _, d := range ents {
		id := d.Name()
		if !taskdir.IsMail(id) {
			continue
		}
		in, ack := RunInbox(e.Home, id)
		if wait {
			unacked, err := UnackedRun(e.Home, id)
			if err != nil {
				return nil, err
			}
			if _, moves := os.Lstat(e.Home.FormulaRuns(".active", id)); moves != nil && unacked == 0 {
				continue
			}
		} else if _, err := os.Lstat(in); err != nil {
			continue
		}
		// A run whose chat cannot be read is nobody's to take, as that chat is woken for its mail.
		chat, err := store.ReadNoFollow(runChat(e.Home, id), 64)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		out = append(out, inboxDir{in, ack, id, id, taskdir.Lead, "", string(chat), taskdir.Dir(e.Home.FormulaRuns(id)), ""})
	}
	return out, err
}
