package testwait

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Hold is a child that a test's command leaves behind holding the pipes the command gave it, as a
// real child can. Its life is the test's own: it reads a fifo whose only writer is the test, so it
// ends at EOF once Release closes that end, which the test's cleanup does and a killed test does by
// dying; no one signals it. Hold also lets it go by itself after 8s, so code that waits for its EOF
// ends, though past any bound a row sets. Sh opens the fifo in the command itself and starts the
// holder in the background with it; once let go the holder runs then. Block, run in the command's
// own shell, waits there until the release, so the shell is the only process a kill of it has to
// end. Both open the fifo read-write first, so the open waits for no writer, then keep only a read
// end: a command that starts after the release, as a stalled start can once the fallback fires,
// reads EOF at once.
type Hold struct {
	Sh, Block string
	fifo      string
	w         *os.File
	once      sync.Once
}

// NewHold makes a Hold whose holder, once let go, runs then, a shell command.
func NewHold(t testing.TB, then string) *Hold {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "hold")
	if err := mkfifo(fifo); err != nil {
		t.Fatal(err)
	}
	// Read-write, so the open waits for no reader.
	w, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	q := "'" + strings.ReplaceAll(fifo, "'", `'\''`) + "'"
	h := &Hold{fifo: fifo, w: w, Sh: fmt.Sprintf("exec 7<> %[1]s 6< %[1]s 7>&-; : > %[1]s.started; (trap '' PIPE; read x <&6; %[2]s; : > %[1]s.done) & exec 6<&-; ", q, cmp.Or(then, ":"))}
	h.Block = fmt.Sprintf("exec 7<> %[1]s 5< %[1]s 7>&-; read x <&5; exec 5<&-; ", q)
	stop := time.AfterFunc(8*time.Second, h.Release)
	t.Cleanup(func() {
		stop.Stop()
		h.Release()
		if exists(fifo + ".started") {
			Until(t, 5*time.Second, 10*time.Millisecond, func() bool { return exists(fifo + ".done") }, "the holder at %s outlived its release", fifo)
		}
	})
	return h
}

// Release lets the holder go.
func (h *Hold) Release() { h.once.Do(func() { h.w.Close() }) }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
