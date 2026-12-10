package task

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func (f *fixture) stoppedDir(name, id string, files ...string) string {
	f.t.Helper()
	dir := f.e.Home.Done(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if id != "" {
		if err := store.WriteYAML(filepath.Join(dir, "task.yaml"), Task{ID: id, Host: "fake"}); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, p := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	return dir
}

// TestGC: gc removes only old <id>.<seconds> dirs munsu stopped, and never a pending or running
// apply, another name (the Human's acc1 and dbl1), a dir whose task.yaml names another id, or a
// link. It names each record by its task id and its stop time.
func TestGC(t *testing.T) {
	t.Parallel()
	t.Run(".done is a file", func(t *testing.T) {
		f := newFixture(t)
		if err := os.MkdirAll(f.e.Home.Tasks(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.e.Home.Done(), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, dry := range []bool{false, true} {
			gone, skipped, err := GC(f.e, 0, dry)
			if !errors.Is(err, syscall.ENOTDIR) || len(gone) != 0 || len(skipped) != 0 {
				t.Fatalf("dry=%v: GC = %v, %v, %v; want ENOTDIR and no records", dry, gone, skipped, err)
			}
		}
		if m, err := StoppedMail(f.e); !errors.Is(err, syscall.ENOTDIR) || len(m) != 0 {
			t.Fatalf("StoppedMail = %v, %v; want ENOTDIR", m, err)
		}
	})
	sec := time.Now().Unix()
	now := strconv.FormatInt(sec, 10)
	newAt, old17 := time.Unix(sec, 0).UTC().Format(time.RFC3339), "2023-11-14T22:13:20Z"
	for _, tc := range []struct {
		name  string
		older time.Duration
		dry   bool
		err   string
		gone  []string
		ids   []string
		// linked: tasks/.done is a link to a dir outside the home; dup adds old.1600000000.
		linked, dup bool
	}{
		{"zero --older", 0, false, "", []string{"new." + now, "old.1700000000"}, []string{"new " + newAt, "old " + old17}, false, false},
		{"30 days", 720 * time.Hour, false, "", []string{"old.1700000000"}, []string{"old " + old17}, false, false},
		{"dry run", 720 * time.Hour, true, "", []string{"old.1700000000"}, []string{"old " + old17}, false, false},
		{"two records of one id", 720 * time.Hour, false, "", []string{"old.1600000000", "old.1700000000"},
			[]string{"old 2020-09-13T12:26:40Z", "old " + old17}, false, true},
		{".done is a link", 720 * time.Hour, false, "HOME/tasks/.done/old.1700000000 is not inside HOME/tasks; fix what it names, then run munsu gc again", nil, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.stoppedDir("old.1700000000", "old", "seats/soldier-1/last.txt", "seats/lead/inbox/m1", "seats/lead/inbox/m2", "seats/lead/ack/m2")
			if tc.dup {
				f.stoppedDir("old.1600000000", "old")
			}
			f.stoppedDir("new."+now, "new")
			f.stoppedDir("lost.1700000000.gc", "lost")
			f.stoppedDir("pend.1700000000", "pend", "pending-apply.yaml")
			lf, err := lockFile(taskdir.Dir(f.stoppedDir("run.1700000000", "run", "pending-apply.yaml")).PendingApply())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Unflock(lf)
			f.stoppedDir("acc1", "acc1")
			f.stoppedDir("dbl1", "")
			f.stoppedDir("other.1700000000", "else")
			outside := t.TempDir()
			os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600)
			if err := store.WriteYAML(filepath.Join(outside, "task.yaml"), Task{ID: "link"}); err != nil {
				t.Fatal(err)
			}
			os.Symlink(outside, f.e.Home.Done("link.1700000000"))
			old := time.Unix(1700000000, 0)
			if err := os.Chtimes(f.e.Home.Done("acc1"), old, old); err != nil {
				t.Fatal(err)
			}
			// gc counts old.1700000000's lead mail from its task.yaml alone, and so does stopped mail.
			if m, err := StoppedMail(f.e); err != nil || len(m) != 1 || m[0].Task != "old" || m[0].Unacked != 1 || m[0].Unreadable != "" {
				t.Errorf("stopped mail %+v, want old.1700000000 with 1 unacked", m)
			}
			// A lead inbox that cannot be read may hold mail: stopped mail names it, gc counts nil.
			bad := f.stoppedDir("bad.1700000000", "bad", "seats/lead/inbox")
			m, _ := StoppedMail(f.e)
			dryGone, _, _ := GC(f.e, 0, true)
			i := slices.IndexFunc(dryGone, func(g Removed) bool { return g.Task == "bad" })
			if len(m) != 2 || m[0].Task != "bad" || !strings.Contains(m[0].Unreadable, "not a directory") || i < 0 || dryGone[i].Unacked != nil {
				t.Errorf("stopped mail %+v, gc %+v; want bad unreadable with no count", m, dryGone)
			}
			os.RemoveAll(bad)
			if tc.linked {
				moved := filepath.Join(t.TempDir(), "done")
				os.Rename(f.e.Home.Done(), moved)
				os.Symlink(moved, f.e.Home.Done())
			}
			gone, skipped, err := GC(f.e, tc.older, tc.dry)
			want(t, err, strings.ReplaceAll(tc.err, "HOME", f.e.Home.Root))
			if tc.err == "" && (len(skipped) != 1 || skipped[0].Task != "pend" || skipped[0].At != old17 || skipped[0].Next != "munsu stop pend") {
				t.Errorf("skipped %v, want pend with the step munsu stop pend", skipped)
			}
			// A leftover of an earlier gc is finished at any age, or named and kept by a dry run.
			if _, err := os.Stat(f.e.Home.Done("lost.1700000000.gc")); tc.err == "" && (err == nil) != tc.dry {
				t.Errorf("leftover kept %v, dry run %v", err == nil, tc.dry)
			}
			gone = slices.DeleteFunc(gone, func(g Removed) bool {
				return g.Task == "lost" && g.Note == leftoverNote && (g.Left != "") == (tc.err != "")
			})
			var got []string
			for _, g := range gone {
				got = append(got, g.Task+" "+g.At)
				// old.1700000000 holds one lead mail never acked; no other record holds any.
				if want := strings.HasPrefix(g.Task, "old") && !strings.HasPrefix(g.At, "2020"); (*g.Unacked == 1) != want || *g.Unacked > 1 {
					t.Errorf("%s: %d unacked lead mails, mail expected %v", g.Task, *g.Unacked, want)
				}
			}
			if !slices.Equal(got, tc.ids) {
				t.Fatalf("removed %v, want %v", got, tc.ids)
			}
			ents, _ := os.ReadDir(f.e.Home.Done())
			var left []string
			for _, d := range ents {
				left = append(left, d.Name())
			}
			left = slices.DeleteFunc(left, func(n string) bool { return n == "lost.1700000000.gc" })
			names := []string{"acc1", "dbl1", "link.1700000000", "new." + now, "old.1700000000", "other.1700000000", "pend.1700000000", "run.1700000000"}
			if tc.dup {
				names = append(names, "old.1600000000")
			}
			for _, name := range names {
				if slices.Contains(left, name) == (slices.Contains(tc.gone, name) && !tc.dry) {
					t.Errorf("%s left %v after removing %v", name, left, gone)
				}
			}
			if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
				t.Fatalf("gc followed the link: %v", err)
			}
		})
	}
}
