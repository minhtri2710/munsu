package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

func (a *app) holdCmd() *cobra.Command {
	var off bool
	c := &cobra.Command{Use: "hold [--off] <id>/<seat>", Short: "Stop ringing a seat's pane while you type in it", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			if err := task.Hold(a.e, as[0], !off); err != nil {
				return err
			}
			a.emit(map[string]any{"seat": as[0], "hold": !off}, func(w io.Writer) {
				if off {
					fmt.Fprintf(w, "%s is off hold; the watcher rings it again\n", as[0])
				} else {
					fmt.Fprintf(w, "%s is on hold; its mail waits until munsu hold --off %s\n", as[0], as[0])
				}
			})
			return nil
		}}
	c.Flags().BoolVar(&off, "off", false, "take the seat off hold")
	return c
}

func (a *app) releaseCmd() *cobra.Command {
	return &cobra.Command{Use: "release <id>/<seat>", Short: "Deliver a seat's messages held by the mail cap", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			n, err := task.Release(a.e, as[0])
			if err != nil {
				return err
			}
			a.emit(map[string]any{"seat": as[0], "released": n}, func(w io.Writer) {
				fmt.Fprintf(w, "%d held messages of %s released; the watcher delivers them\n", n, as[0])
			})
			return nil
		}}
}

// transcriptTail is how much of a transcript ls prints, from its end.
const transcriptTail = 1 << 20

// transcript reads the last MiB of a seat's transcript, stripped of control bytes.
func transcript(h store.Home, id, seat string) ([]string, error) {
	p := h.Path("tasks", id, "seats", seat, "transcript")
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("seat %s/%s has no transcript: herdr seats keep none, and a tmux seat has one once it spawns; read its screen with munsu ls %s/%s", id, seat, id, seat)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, cmp.Or(err, fmt.Errorf("%s is not a regular file", p))
	}
	b, err := io.ReadAll(io.NewSectionReader(f, max(0, fi.Size()-transcriptTail), transcriptTail))
	return strings.Split(strings.TrimRight(plugin.Strip(string(b)), "\n"), "\n"), err
}
