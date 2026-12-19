package task

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestCouncilNoticeParent: a council child's notice goes to its parent seat; a parent that is
// not a task id and a seat name has no notice, so no path leaves tasks/.
func TestCouncilNoticeParent(t *testing.T) {
	const dir = "/h/tasks/"
	for _, tc := range []struct {
		name, parent, inbox, ack string
		ok                       bool
	}{
		{"no parent", "", "", "", true},
		{"a parent seat", "boss/captain-1", dir + "boss/seats/captain-1/inbox", dir + "boss/seats/captain-1/rw/ack", true},
		{"the parent lead", "boss/lead", dir + "boss/seats/lead/inbox", dir + "boss/seats/lead/ack", true},
		{"a parent id that climbs out of tasks", "../lead", "", "", false},
		{"a parent seat that climbs out of its dir", "boss/../../x", "", "", false},
		{"a parent seat with a separator", "boss/captain-1/x", "", "", false},
		{"a parent id that is not a task id", "Boss/lead", "", "", false},
		{"an empty parent seat", "boss/", "", "", false},
		{"a parent with no seat", "boss", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tk := &Task{ID: "c1", UUID: "u1", Parent: tc.parent, Layout: &layout.Layout{Council: true}, place: place{dir: taskdir.Dir(t.TempDir())}}
			noErr(t, tk.dir.AppendRounds(taskdir.Round{N: 1, Sha: strings.Repeat("a", 40), Outcome: taskdir.RoundOpen}))
			name, inbox, ack, ok, err := tk.CouncilNotice(Env{Home: store.Home{Root: "/h"}})
			noErr(t, err)
			if tc.parent == "" {
				tc.inbox, tc.ack = tk.SeatDir("lead").Inbox(), tk.SeatDir("lead").Ack()
			}
			if ok != tc.ok || inbox != tc.inbox || ack != tc.ack || name.String() != "council_c1_u1_1" {
				t.Errorf("CouncilNotice(%q) = %q, %q, %q, %v; want %q, %q, %v", tc.parent, name, inbox, ack, ok, tc.inbox, tc.ack, tc.ok)
			}
		})
	}
}

func TestStopCorruptParent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		parent string
		kids   bool
		o      StopOpts
		err    string
		not    string // absent from err
	}{
		{"boss/../../x", false, StopOpts{}, "", ""},
		{"../lead", false, StopOpts{}, "", ""},
		{"boss", false, StopOpts{}, "", ""},
		{"gone/captain-1", true, StopOpts{}, "k1 has live children gk; stop them too with munsu stop k1 --children stop", "reparent"},
		{"gone/captain-1", true, StopOpts{Children: "stop"}, "", ""},
		{"boss/Captain-1", true, StopOpts{}, "k1 has live children gk; stop them too with munsu stop k1 --children stop", "reparent"},
		{"boss/Captain-1", true, StopOpts{Children: "reparent"}, `task k1: parent "boss/Captain-1"…is not <task>/<seat>`, ""},
		{"bad id/lead", true, StopOpts{Children: "reparent"}, `task k1: parent "bad id/lead"…is not <task>/<seat>`, ""},
		{"/lead", true, StopOpts{Children: "reparent"}, `task k1: parent "/lead"…is not <task>/<seat>`, ""},
		{"boss/captain-1", true, StopOpts{Children: "reparent"}, "", ""},
	} {
		name := tc.parent
		if tc.kids {
			name += " with live children" + strings.TrimSuffix(", --children "+string(tc.o.Children), ", --children ")
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			id := "t1"
			tk := f.mustStart(id)
			if tc.kids {
				f.boss("children: {layouts: [duo, post], depth: 2}\n")
				f.kid("boss/captain-1", "k1", "post")
				f.kid("k1/captain-1", "gk", "duo")
				id = "k1"
				tk, _ = Load(f.e, id)
			}
			tk.Parent = tc.parent
			noErr(t, tk.save())
			_, err := Stop(context.Background(), f.e, id, tc.o)
			want(t, err, tc.err)
			if tc.err != "" {
				if tc.not != "" && strings.Contains(err.Error(), tc.not) {
					t.Fatalf("err %v has %q", err, tc.not)
				}
				return
			}
			if len(f.stopped(id)) != 1 || (len(f.stopped("gk")) == 1) != (tc.o.Children == "stop") {
				t.Fatalf("done records %v %v", f.stopped(id), f.stopped("gk"))
			}
		})
	}
}

func TestDoneSparseIndex(t *testing.T) {
	t.Parallel()
	t.Run("fallback when unindexed and backfill on first stop", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.stoppedDir("t1.1700000000", "t1", "hooks/h1", "pending-apply.yaml", "seats/lead/inbox/m1")
		recs, err := Records(f.e, "t1")
		noErr(t, err)
		if len(recs) != 1 || filepath.Base(recs[0].Dir) != "t1.1700000000" {
			t.Fatalf("unindexed Records = %+v", recs)
		}
		hooks, err := DoneHooks(f.e)
		noErr(t, err)
		if !slices.Equal(hooks, []string{"t1.1700000000"}) {
			t.Fatalf("unindexed DoneHooks = %v", hooks)
		}
		pend, err := DonePendingApply(f.e)
		noErr(t, err)
		if !slices.Equal(pend, []string{"t1.1700000000"}) {
			t.Fatalf("unindexed DonePendingApply = %v", pend)
		}

		// First Stop creates .indexed and backfills the pre-existing record alongside the new one.
		f.mustStart("t2")
		_, err = Stop(context.Background(), f.e, "t2", StopOpts{Discard: true})
		noErr(t, err)
		if _, err := os.Lstat(f.e.Home.Done(doneIndexedFile)); err != nil {
			t.Fatalf("missing .indexed after Stop: %v", err)
		}
		recs, err = Records(f.e, "t1")
		noErr(t, err)
		if len(recs) != 1 || filepath.Base(recs[0].Dir) != "t1.1700000000" {
			t.Fatalf("indexed Records(t1) after backfill = %+v", recs)
		}
		recs2, err := Records(f.e, "t2")
		noErr(t, err)
		if len(recs2) != 1 {
			t.Fatalf("indexed Records(t2) after stop = %+v", recs2)
		}
		hooks, err = DoneHooks(f.e)
		noErr(t, err)
		if !slices.Equal(hooks, []string{"t1.1700000000"}) {
			t.Fatalf("backfilled DoneHooks = %v", hooks)
		}
		pend, err = DonePendingApply(f.e)
		noErr(t, err)
		if !slices.Equal(pend, []string{"t1.1700000000"}) {
			t.Fatalf("backfilled DonePendingApply = %v", pend)
		}
		ClearDoneHookIndex(f.e, "t1.1700000000")
		hooks, err = DoneHooks(f.e)
		noErr(t, err)
		if len(hooks) != 0 {
			t.Fatalf("DoneHooks after clear = %v", hooks)
		}
		MarkDoneHookIndex(f.e, "t1.1700000000")
		hooks, err = DoneHooks(f.e)
		noErr(t, err)
		if !slices.Equal(hooks, []string{"t1.1700000000"}) {
			t.Fatalf("DoneHooks after mark = %v", hooks)
		}
		ClearDonePendingApplyIndex(f.e, "t1.1700000000")
		pend, err = DonePendingApply(f.e)
		noErr(t, err)
		if len(pend) != 0 {
			t.Fatalf("DonePendingApply after clear = %v", pend)
		}
		MarkDonePendingApplyIndex(f.e, "t1.1700000000")
		pend, err = DonePendingApply(f.e)
		noErr(t, err)
		if !slices.Equal(pend, []string{"t1.1700000000"}) {
			t.Fatalf("DonePendingApply after mark = %v", pend)
		}
	})

	// A stop lists its record before the move, so a crash or a failed write after it cannot leave
	// a pending apply that recover's DonePendingApply never names: an unwritable index refuses
	// the stop with the task still live, and once it is writable the record is listed.
	t.Run("stop lists its record before the move", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
		f.mustStart("t1")
		_, err := ensureDoneIndex(f.e)
		noErr(t, err)
		pend := f.e.Home.Done(donePendingApplyDir)
		noErr(t, os.Chmod(pend, 0o500))
		if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true}); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("Stop with an unwritable index = %v, want permission denied", err)
		}
		if _, err := os.Lstat(f.e.Home.Tasks("t1")); err != nil {
			t.Fatalf("t1 moved past an unwritable index: %v", err)
		}
		noErr(t, os.Chmod(pend, 0o700))
		if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true}); err == nil || !strings.Contains(err.Error(), "remote down") {
			t.Fatalf("Stop = %v, want the forge refusal", err)
		}
		names, err := DonePendingApply(f.e)
		noErr(t, err)
		if len(names) != 1 || !strings.HasPrefix(names[0], "t1.") {
			t.Fatalf("DonePendingApply = %v, want t1's record", names)
		}
	})

	t.Run("multiple records per id and stale entry pruning", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.mustStart("t1")
		_, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
		noErr(t, err)
		f.mustStart("t1")
		_, err = Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
		noErr(t, err)

		recs, err := Records(f.e, "t1")
		noErr(t, err)
		if len(recs) != 2 || !recs[0].At.After(recs[1].At) {
			t.Fatalf("Records(t1) = %+v, want 2 records newest first", recs)
		}
		st, err := Stopped(f.e, "t1")
		noErr(t, err)
		if st == nil || len(st.Older) != 1 || st.Older[0].Dir != recs[1].Dir {
			t.Fatalf("Stopped(t1) = %+v", st)
		}
		// Manually delete the older record; indexed lookup prunes the stale marker.
		noErr(t, os.RemoveAll(recs[1].Dir))
		recs2, err := Records(f.e, "t1")
		noErr(t, err)
		if len(recs2) != 1 || recs2[0].Dir != recs[0].Dir {
			t.Fatalf("Records after stale prune = %+v", recs2)
		}
		if _, err := os.Lstat(f.e.Home.Done(doneByIDDir, "t1", filepath.Base(recs[1].Dir))); !os.IsNotExist(err) {
			t.Fatalf("stale .by-id marker survived: %v", err)
		}
	})

	t.Run("externally moved record found after .indexed exists", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.mustStart("t1")
		_, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
		noErr(t, err)
		if _, err := os.Lstat(f.e.Home.Done(doneIndexedFile)); err != nil {
			t.Fatalf("missing .indexed after Stop: %v", err)
		}
		// Simulate an external move into tasks/.done/ that bypassed task.Stop and .by-id/.
		f.mustStart("ext")
		dir := f.e.Home.Done("ext.1700000000")
		noErr(t, os.Rename(f.e.Home.Tasks("ext"), dir))
		recs, err := Records(f.e, "ext")
		noErr(t, err)
		if len(recs) != 1 || recs[0].Dir != dir {
			t.Fatalf("Records(ext) = %+v, want [%s]", recs, dir)
		}
		st, err := Stopped(f.e, "ext")
		noErr(t, err)
		if st == nil || st.ID != "ext" || string(st.dir) != dir {
			t.Fatalf("Stopped(ext) = %+v, want ext at %s", st, dir)
		}
	})
}
