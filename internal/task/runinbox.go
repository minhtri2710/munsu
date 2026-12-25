package task

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// RunInbox is where munsu tells the lead of formula run id, and where the lead's acks go.
func RunInbox(h store.Home, id string) (in, ack string) {
	return h.FormulaRuns(id, "inbox"), h.FormulaRuns(id, "ack")
}

// TellRun writes the lead message n of run id. The same n and text again is the same message.
func TellRun(h store.Home, id string, n int, text string) error {
	in, _ := RunInbox(h, id)
	d := taskdir.Dir(h.FormulaRuns(id))
	if err := d.Mkdir(in); err != nil {
		return err
	}
	name := taskdir.NoticeName("run", id, strconv.Itoa(n), fmt.Sprintf("%x", sha256.Sum256([]byte(text)))[:16])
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
		told, err := taskdir.SendOrder(in)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if wait {
			_, moves := os.Lstat(e.Home.FormulaRuns(".active", id))
			if moves != nil && !slices.ContainsFunc(told, func(m os.DirEntry) bool {
				_, err := os.Lstat(filepath.Join(ack, m.Name()))
				return err != nil
			}) {
				continue
			}
		} else if len(told) == 0 {
			continue
		}
		out = append(out, inboxDir{in, ack, id, id, taskdir.Lead, "", taskdir.Dir(e.Home.FormulaRuns(id))})
	}
	return out, err
}
