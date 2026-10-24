package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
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
			tk := &Task{ID: "c1", Parent: tc.parent, Layout: &layout.Layout{Council: &layout.Council{Mode: "vote"}}, dir: t.TempDir()}
			if err := os.WriteFile(filepath.Join(tk.dir, "round"), []byte("1 "+strings.Repeat("a", 40)+" open\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			name, inbox, ack, ok := tk.CouncilNotice(Env{Home: store.Home{Root: "/h"}})
			if tc.parent == "" {
				tc.inbox, tc.ack = tk.seatDir("lead", "inbox"), tk.seatDir("lead", "ack")
			}
			if ok != tc.ok || inbox != tc.inbox || ack != tc.ack || name != "council_c1_1" {
				t.Errorf("CouncilNotice(%q) = %q, %q, %q, %v; want %q, %q, %v", tc.parent, name, inbox, ack, ok, tc.inbox, tc.ack, tc.ok)
			}
		})
	}
}

// TestStopCorruptParent: munsu stop, the step a corrupt-parent refusal names, ends the task.
func TestStopCorruptParent(t *testing.T) {
	for _, parent := range []string{"boss/../../x", "../lead", "boss"} {
		t.Run(parent, func(t *testing.T) {
			f := newFixture(t)
			tk := f.mustStart("t1")
			tk.Parent = parent
			if err := tk.save(); err != nil {
				t.Fatal(err)
			}
			want(t, Stop(f.e, "t1", StopOpts{}), "")
			if len(f.stopped("t1")) != 1 {
				t.Fatalf("done records %v", f.stopped("t1"))
			}
		})
	}
}
