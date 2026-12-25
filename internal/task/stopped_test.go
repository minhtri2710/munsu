package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	// Every reader of tasks/.done reads its index alone: one with records and no index refuses,
	// naming munsu gc, whose SetAsideDone moves it aside, never onto an earlier one and not while
	// a record's stop apply runs, so the next stop starts a new one; one with its index reads them,
	// and SetAsideDone leaves it.
	for _, indexed := range []bool{false, true} {
		t.Run(map[bool]string{false: "records without an index", true: "an indexed home"}[indexed], func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.stoppedDir("t1.1700000000", "t1", "hooks/h1", "pending-apply.yaml", "seats/lead/inbox/m1")
			f.mustStart("t2")
			if !indexed {
				for _, sub := range doneIndexDirs {
					noErr(t, os.RemoveAll(f.e.Home.Done(sub)))
				}
			}
			recs, rerr := Records(f.e, "t1")
			hooks, herr := DoneHooks(f.e)
			pend, perr := DonePendingApply(f.e)
			mail, merr := StoppedMail(f.e)
			_, _, gerr := GC(f.e, 0, true)
			_, serr := Stop(context.Background(), f.e, "t2", StopOpts{Discard: true})
			_, sterr := Start(context.Background(), f.e, StartOpts{ID: "t3", Brief: "do it", Project: "p", Layout: "duo"})
			if !indexed {
				for _, err := range []error{rerr, herr, perr, merr, gerr, serr, sterr} {
					if err == nil || !strings.Contains(err.Error(), "has no index (.by-id/)") || !strings.Contains(err.Error(), "run munsu gc") {
						t.Fatalf("unindexed: err %v, want the no-index refusal", err)
					}
				}
				if _, err := os.Lstat(f.e.Home.Tasks("t2")); err != nil {
					t.Fatalf("t2 moved into an unindexed tasks/.done: %v", err)
				}
				lf, err := lockFile(f.e.Home.Done("t1.1700000000", "pending-apply.yaml"))
				noErr(t, err)
				if dest, err := SetAsideDone(f.e); dest != "" || err == nil || !strings.Contains(err.Error(), "stop apply of") {
					t.Fatalf("SetAsideDone while an apply runs = %q, %v", dest, err)
				}
				store.Unflock(lf)
				noErr(t, os.WriteFile(f.e.Home.Tasks(".done.unindexed"), nil, 0o600))
				dest, err := SetAsideDone(f.e)
				if err != nil || dest != f.e.Home.Tasks(".done.unindexed.2") {
					t.Fatalf("SetAsideDone = %q, %v; want .done.unindexed.2 beside the file it keeps", dest, err)
				}
				if fi, err := os.Lstat(filepath.Join(dest, "t1.1700000000", "task.yaml")); err != nil || !fi.Mode().IsRegular() {
					t.Fatalf("the record did not move with tasks/.done: %v", err)
				}
				if _, err := Stop(context.Background(), f.e, "t2", StopOpts{Discard: true}); err != nil {
					t.Fatal(err)
				}
				if r2, err := Records(f.e, "t2"); err != nil || len(r2) != 1 {
					t.Fatalf("Records(t2) after the move aside and a stop = %+v, %v", r2, err)
				}
				return
			}
			noErr(t, errors.Join(rerr, herr, perr, merr, gerr, serr, sterr))
			if dest, err := SetAsideDone(f.e); dest != "" || err != nil {
				t.Fatalf("SetAsideDone of an indexed tasks/.done = %q, %v", dest, err)
			}
			if len(recs) != 1 || filepath.Base(recs[0].Dir) != "t1.1700000000" || !slices.Equal(hooks, []string{"t1.1700000000"}) ||
				!slices.Equal(pend, []string{"t1.1700000000"}) || len(mail) != 1 || mail[0].Task != "t1" {
				t.Fatalf("Records %+v, DoneHooks %v, DonePendingApply %v, StoppedMail %+v", recs, hooks, pend, mail)
			}
			if r2, _ := Records(f.e, "t2"); len(r2) != 1 {
				t.Fatalf("Records(t2) after its stop = %+v", r2)
			}
			// Archive pages the records newest first and loads only its page's; t1's record, which has
			// no layout.yaml, is listed with why it does not load, never dropped.
			t2, _ := Records(f.e, "t2")
			first, more, aerr := Archive(f.e, 0, 1)
			rest, last, rerr2 := Archive(f.e, 1, 5)
			if aerr != nil || rerr2 != nil || !more || last || len(first) != 1 || first[0].ID != "t2" || first[0].UUID == "" || !first[0].At.Equal(t2[0].At) ||
				first[0].Why != "stopped with munsu stop --discard" || len(rest) != 1 || rest[0].ID != "t1" || rest[0].Err == nil || rest[0].UUID != "" {
				t.Fatalf("Archive pages: %+v more %v %v; %+v more %v %v", first, more, aerr, rest, last, rerr2)
			}
			clearDoneSubIndex(f.e, doneHooksDir, "t1.1700000000")
			ClearDonePendingApplyIndex(f.e, "t1.1700000000")
			hooks, _ = DoneHooks(f.e)
			pend, _ = DonePendingApply(f.e)
			if len(hooks) != 0 || len(pend) != 0 {
				t.Fatalf("after clear: DoneHooks %v, DonePendingApply %v", hooks, pend)
			}
			markDoneSubIndex(f.e, doneHooksDir, "t1.1700000000")
			MarkDonePendingApplyIndex(f.e, "t1.1700000000")
			hooks, _ = DoneHooks(f.e)
			pend, _ = DonePendingApply(f.e)
			if !slices.Equal(hooks, []string{"t1.1700000000"}) || !slices.Equal(pend, []string{"t1.1700000000"}) {
				t.Fatalf("after mark: DoneHooks %v, DonePendingApply %v", hooks, pend)
			}
		})
	}

	// A stop lists its record before the move, so a crash or a failed write after it cannot leave
	// a pending apply that recover's DonePendingApply never names: an unwritable index refuses
	// the stop with the task still live, and once it is writable the record is listed.
	t.Run("stop lists its record before the move", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
		f.mustStart("t1")
		rt, err := ensureDone(f.e)
		noErr(t, err)
		rt.Close()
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

	// What an index is for may land in a record between the look that finds none and the drop of
	// its entry: whoever drops it looks again and puts it back.
	for _, tc := range []struct {
		name, sub, file string
		drop            func(f *fixture, rec string) ([]string, error)
	}{
		{"mail lands as StoppedMail drops the entry", doneMailDir, "seats/lead/inbox/m1", func(f *fixture, rec string) (names []string, err error) {
			mail, err := StoppedMail(f.e)
			for _, g := range mail {
				names = append(names, filepath.Base(g.Path))
			}
			return names, err
		}},
		{"an apply lands as DonePendingApply drops the entry", donePendingApplyDir, "pending-apply.yaml", func(f *fixture, rec string) ([]string, error) { return DonePendingApply(f.e) }},
		{"a marker lands as the last hook's end drops the entry", doneHooksDir, "hooks/h1", func(f *fixture, rec string) ([]string, error) {
			SyncDoneHookIndex(f.e, taskdir.Dir(f.e.Home.Done(rec)))
			return DoneHooks(f.e)
		}},
		{"mail lands as a stop settles the record", doneMailDir, "seats/lead/inbox/m1", func(f *fixture, rec string) ([]string, error) {
			rt, err := openDone(f.e)
			noErr(t, err)
			defer rt.Close()
			settleDone(rt, f.e, "t1", rec)
			return []string{rec}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			const rec = "t1.1700000000"
			f.stoppedDir(rec, "t1")
			once(f.e.Sys, beforeDropEntry, func() {
				f.stoppedDir(rec, "t1", tc.file)
				markDoneSubIndex(f.e, tc.sub, rec)
			})
			names, err := tc.drop(f, rec)
			noErr(t, err)
			if _, err := os.Lstat(f.e.Home.Done(tc.sub, rec)); err != nil || !slices.Equal(names, []string{rec}) {
				t.Fatalf("names %v, entry %v; want %s listed", names, err, rec)
			}
		})
	}

	t.Run("multiple records per id and entries without a record", func(t *testing.T) {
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
		// An entry whose record is not there, as a stop leaves before its move, is skipped and
		// kept; a record the index does not list is not read.
		noErr(t, os.RemoveAll(recs[1].Dir))
		f.mustStart("ext")
		noErr(t, os.Rename(f.e.Home.Tasks("ext"), f.e.Home.Done("ext.1700000000")))
		recs2, err := Records(f.e, "t1")
		noErr(t, err)
		ext, err := Records(f.e, "ext")
		noErr(t, err)
		if len(recs2) != 1 || recs2[0].Dir != recs[0].Dir || len(ext) != 0 {
			t.Fatalf("Records(t1) %+v, Records(ext) %+v; want t1's newest alone and no ext", recs2, ext)
		}
		if _, err := os.Lstat(f.e.Home.Done(doneByIDDir, "t1", filepath.Base(recs[1].Dir))); err != nil {
			t.Fatalf("a reader dropped the entry of a record not yet moved: %v", err)
		}
	})
}

// TestStopDuringGC: a record name is one record's until gc is done with it, so a task of a
// reused id that stops in the same second, while gc removes the older record, stays listed.
func TestStopDuringGC(t *testing.T) {
	t.Parallel()
	const sec = 1700000000
	rec := fmt.Sprintf("x.%d", sec)
	// pin keeps f's clock in second sec, so the names collide whenever the test runs. The clock
	// still moves a nanosecond a read and the stop waits for nothing, as a wait ends by the clock.
	pin := func(f *fixture) {
		var reads atomic.Int64
		f.e.Sys.now = func() time.Time { return time.Unix(sec, reads.Add(1)) }
		f.e.Sys.hangupWait, f.e.Sys.cwdWait = 0, 0
	}
	for _, tc := range []struct {
		name string
		// left: the old record is a <record>.gc dir an earlier gc could not delete.
		left bool
		// at is the index removal of the gc the stop runs before, of 4 for each record.
		at int
	}{
		{"before the first entry", false, 1},
		{"before the second entry", false, 2},
		{"before the last entry", false, 4},
		// a.<sec> sorts before x.<sec>, so gc has finished the leftover and not yet passed its name.
		{"after a leftover is unindexed", true, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			old := f.stoppedDir(rec, "x")
			if tc.left {
				noErr(t, os.Rename(old, old+trashSuffix))
				f.stoppedDir(fmt.Sprintf("a.%d", sec), "a")
			}
			tk := f.mustStart("x")
			inbox := tk.dir.Seat(taskdir.Lead).Inbox()
			noErr(t, os.MkdirAll(inbox, 0o700))
			noErr(t, os.WriteFile(filepath.Join(inbox, "m1"), nil, 0o600))
			pin(f)
			n := 0
			at(f.e.Sys, beforeUnindex, func() {
				if n++; n == tc.at {
					_, err := Stop(context.Background(), f.e, "x", StopOpts{})
					noErr(t, err)
				}
			})
			_, _, err := GC(f.e, 0, false)
			noErr(t, err)
			if n < tc.at {
				t.Fatalf("gc removed %d entries, so x never stopped", n)
			}

			recs, err := Records(f.e, "x")
			noErr(t, err)
			if len(recs) != 1 {
				t.Fatalf("Records(x) = %+v, want the new record", recs)
			}
			name := filepath.Base(recs[0].Dir)
			r, err := Stopped(f.e, "x")
			if err != nil || r == nil || r.UUID != tk.UUID {
				t.Fatalf("Stopped(x) = %+v, %v; want task %s", r, err, tk.UUID)
			}
			page, _, err := Archive(f.e, 0, 10)
			if err != nil || len(page) != 1 || page[0].UUID != tk.UUID {
				t.Fatalf("Archive = %+v, %v; want only task %s", page, err, tk.UUID)
			}
			if names, err := DoneNames(f.e); err != nil || !slices.Equal(names, []string{name}) {
				t.Fatalf("DoneNames = %v, %v; want %s", names, err, name)
			}
			if m, err := StoppedMail(f.e); err != nil || len(m) != 1 || m[0].Path != recs[0].Dir || m[0].Unacked != 1 {
				t.Fatalf("StoppedMail = %+v, %v; want 1 unacked in %s", m, err, name)
			}
			if _, err := os.Lstat(old + trashSuffix); !os.IsNotExist(err) {
				t.Fatalf("gc kept the old record: %v", err)
			}
		})
	}

	// gc removes an id's empty .by-id dir with no lock a stop holds.
	t.Run("the id dir goes while a stop lists its record", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.mustStart("x")
		once(f.e.Sys, beforeEntryWrite, func() { noErr(t, os.Remove(f.e.Home.Done(doneByIDDir, "x"))) })
		_, err := Stop(context.Background(), f.e, "x", StopOpts{})
		noErr(t, err)
		if recs, err := Records(f.e, "x"); err != nil || len(recs) != 1 {
			t.Fatalf("Records(x) = %+v, %v; want the record", recs, err)
		}
	})

	t.Run("a listed name with no dir is passed over", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.indexDone(rec)
		f.mustStart("x")
		pin(f)
		_, err := Stop(context.Background(), f.e, "x", StopOpts{})
		noErr(t, err)
		recs, err := Records(f.e, "x")
		if want := f.e.Home.Done(fmt.Sprintf("x.%d", sec+1)); err != nil || len(recs) != 1 || recs[0].Dir != want {
			t.Fatalf("Records(x) = %+v, %v; want %s", recs, err, want)
		}
	})
}
