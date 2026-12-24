package watch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// A turn a proven Stop ended reads idle though its hook still says busy, so queued mail is rung.
// Any later hook write, another generation or a mark that does not read leaves the seat busy.
func TestRingInterrupted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row, busy string
		mark      bool
		after     func(f *fixture, sd taskdir.SeatDir)
		ring      int
	}{
		{row: "busy, not interrupted", busy: "gen=1 state=busy\n"},
		{row: "interrupted", busy: "gen=1 state=busy\n", mark: true, ring: 1},
		{row: "the same line written again", busy: "gen=1 state=busy\n", mark: true, after: func(f *fixture, sd taskdir.SeatDir) {
			later := time.Now().Add(time.Second)
			noErr(f.t, errors.Join(os.WriteFile(sd.Busy(), []byte("gen=1 state=busy\n"), 0o600), os.Chtimes(sd.Busy(), later, later)))
		}},
		{row: "another generation's line", busy: "gen=2 state=busy\n", mark: true},
		{row: "a link where the mark is", busy: "gen=1 state=busy\n", mark: true, after: func(f *fixture, sd taskdir.SeatDir) {
			kept := filepath.Join(sd.Work(), "..", "kept")
			noErr(f.t, errors.Join(os.Rename(sd.Interrupted(), kept), os.Symlink("kept", sd.Interrupted())))
		}},
		{row: "a link where rw/busy is", busy: "gen=1 state=busy\n", mark: true, after: func(f *fixture, sd taskdir.SeatDir) {
			kept := sd.Busy() + ".kept"
			noErr(f.t, errors.Join(os.Rename(sd.Busy(), kept), os.Symlink(filepath.Base(kept), sd.Busy())))
		}, ring: 0},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			sd := f.sd("t1", "soldier-1")
			noErr(t, os.WriteFile(sd.Busy(), []byte(tc.busy), 0o600))
			f.host.screen["t1/soldier-1"] = []string{"hi"}
			f.panes()
			// The ring is held while the hook reads busy.
			noErr(t, os.WriteFile(filepath.Join(sd.Inbox(), "m"), taskdir.Message("lead", "t1/soldier-1", false, []byte("x")), 0o600))
			f.files()
			if tc.mark {
				data, at, err := sd.HookLine()
				noErr(t, err)
				noErr(t, sd.MarkInterrupted(data, at))
			}
			if tc.after != nil {
				tc.after(f, sd)
			}
			// The next pass after the held ring's wait, with no hook write.
			f.clock = f.clock.Add(time.Minute)
			f.files()
			// A link where rw/busy is reads as no hook state, as it did before any mark: the
			// screen alone then holds a ring, and this fake's screen shows no turn.
			if want := tc.ring; tc.row != "a link where rw/busy is" && len(f.host.rings) != want {
				t.Fatalf("rings %v, want %d", f.host.rings, want)
			}
			if data, err := sd.ReadBusy(); tc.row == "a link where rw/busy is" && (err == nil || data != nil) {
				t.Fatalf("a link was followed: %q %v", data, err)
			}
		})
	}
	// A restart needs no cleanup: the marked line stays of its own generation.
	t.Run("a new generation", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.start("t1", "")
		sd := f.sd("t1", "soldier-1")
		noErr(t, os.WriteFile(sd.Busy(), []byte("gen=1 state=busy\n"), 0o600))
		data, at, err := sd.HookLine()
		noErr(t, err)
		// A line that changed while it was read has no time, and is not marked.
		if err := sd.MarkInterrupted(data, time.Time{}); err == nil {
			t.Error("a line of no time was marked")
		}
		if _, err := os.Lstat(sd.Interrupted()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a refused mark left a file: %v", err)
		}
		noErr(t, sd.MarkInterrupted(data, at))
		got, err := sd.ReadBusy()
		noErr(t, err)
		if h := harness.ParseHookState(got, 2); h != (harness.HookState{}) {
			t.Errorf("generation 2 reads %+v of %q", h, got)
		}
		if h := harness.ParseHookState(got, 1); h.Busy != harness.Idle || h.Ended {
			t.Errorf("generation 1 reads %+v, want idle and no turn end", h)
		}
	})
	// Stopped while a dialog waits: the screen proof clears the flag, then the mail is rung.
	t.Run("a dialog open at the stop", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.start("t1", "")
		sd := f.sd("t1", "soldier-1")
		// The hook wrote before the watcher raised the flag, as it does in a real turn.
		wrote := f.clock.Add(-time.Second)
		noErr(t, errors.Join(os.WriteFile(sd.Busy(), []byte("gen=1 state=input\n"), 0o600), os.Chtimes(sd.Busy(), wrote, wrote)))
		f.w.born = wrote.Add(-time.Minute)
		f.host.screen["t1/soldier-1"] = []string{"DIALOG?"}
		f.panes()
		if got := f.seat("t1", "soldier-1").Attention; got == "" {
			t.Fatal("the dialog raised no flag")
		}
		data, at, err := sd.HookLine()
		noErr(t, err)
		noErr(t, sd.MarkInterrupted(data, at))
		noErr(t, os.WriteFile(filepath.Join(sd.Inbox(), "m"), taskdir.Message("lead", "t1/soldier-1", false, []byte("x")), 0o600))
		f.host.screen["t1/soldier-1"] = []string{"hi"}
		f.panes()
		f.files()
		if len(f.host.rings) != 0 {
			t.Fatalf("rung under the flag: %v", f.host.rings)
		}
		f.clock = f.clock.Add(11 * time.Second)
		f.panes()
		f.clock = f.clock.Add(time.Minute)
		f.files()
		if got := f.seat("t1", "soldier-1").Attention; got != "" || len(f.host.rings) != 1 {
			t.Fatalf("flag %q, rings %v", got, f.host.rings)
		}
	})
}
