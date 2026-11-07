package task

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestSendText holds one blocking row and its nearest valid row per send text refusal: empty
// after TrimSpace and over the cap. A dry run explains the route of an empty text.
func TestSendText(t *testing.T) {
	t.Parallel()
	const empty = "the message to t1/soldier-1 is empty; give a text, or pipe one with munsu send t1/soldier-1 -"
	over := "the message is over the 256 KiB cap; shorten it, or write it to a file in your tree and send its path"
	for _, tc := range []struct {
		name, body string
		dry        bool
		err        string
	}{
		{"empty text", "", false, empty},
		{"blank text", " \n\t ", false, empty},
		{"one character", "x", false, ""},
		{"empty text on a dry run", "", true, ""},
		{"text over the cap", strings.Repeat("x", taskdir.MaxBody+1), false, over},
		{"text over the cap on a dry run", strings.Repeat("x", taskdir.MaxBody+1), true, over},
		{"text at the cap", strings.Repeat("x", taskdir.MaxBody), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			_, err := Send(f.e, "t1/soldier-1", []byte(tc.body), tc.dry, false)
			want(t, err, tc.err)
			ents, _ := os.ReadDir(tk.SeatDir("lead").Outbox())
			if sent := len(ents) == 1; sent != (tc.err == "" && !tc.dry) {
				t.Fatalf("outbox holds %d files after %v", len(ents), err)
			}
		})
	}
}

// TestStartBrief holds one blocking row and its nearest valid rows for a given brief that is
// empty after TrimSpace: for an id with no task it is refused with the empty-brief wording and
// writes no task, and for an existing task it resumes.
func TestStartBrief(t *testing.T) {
	t.Parallel()
	const empty = "the brief for task t1 is empty; give it text with munsu start t1 -m TEXT"
	for _, tc := range []struct {
		name, brief string
		existing    bool
		err         string
	}{
		{"empty brief", "", false, empty},
		{"blank brief", " \n\t ", false, empty},
		{"one character", "x", false, ""},
		{"blank brief for an existing task", " \n", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.existing {
				f.mustStart("t1")
			}
			_, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: tc.brief, BriefGiven: true, Project: "p"})
			want(t, err, tc.err)
			if _, serr := os.Lstat(f.e.Home.Tasks("t1")); (serr == nil) != (tc.err == "") {
				t.Fatalf("task dir after %v: %v", err, serr)
			}
		})
	}
}
