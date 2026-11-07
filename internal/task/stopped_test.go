package task

import (
	"context"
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
		{"a parent id that climbs out of tasks to a writer seat", "../soldier-1", "", "", false},
		{"a parent seat that climbs out of its dir", "boss/../../x", "", "", false},
		{"a parent seat with a separator", "boss/captain-1/x", "", "", false},
		{"a parent id that is not a task id", "Boss/lead", "", "", false},
		{"an empty parent seat", "boss/", "", "", false},
		{"a parent with no seat", "boss", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tk := &Task{ID: "c1", UUID: "u1", Parent: tc.parent, Layout: &layout.Layout{Council: true}, place: place{dir: taskdir.Dir(t.TempDir())}}
			if err := tk.dir.AppendRounds(taskdir.Round{N: 1, Sha: strings.Repeat("a", 40), Outcome: taskdir.RoundOpen}); err != nil {
				t.Fatal(err)
			}
			name, inbox, ack, ok := tk.CouncilNotice(Env{Home: store.Home{Root: "/h"}})
			if tc.parent == "" {
				tc.inbox, tc.ack = tk.SeatDir("lead").Inbox(), tk.SeatDir("lead").Ack()
			}
			if ok != tc.ok || inbox != tc.inbox || ack != tc.ack || name.String() != "council_c1_u1_1" {
				t.Errorf("CouncilNotice(%q) = %q, %q, %q, %v; want %q, %q, %v", tc.parent, name, inbox, ack, ok, tc.inbox, tc.ack, tc.ok)
			}
		})
	}
}

// TestStopCorruptParent: munsu stop, the step a corrupt-parent refusal names, ends the task.
// With live children it refuses with their --children stop step, which names no root to hand
// them to, and that step ends the task and its children.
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
			if err := tk.save(); err != nil {
				t.Fatal(err)
			}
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
