package task

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestSendText(t *testing.T) {
	t.Parallel()
	const empty = "the message to t1/soldier-1 is empty; give a text, or pipe one with munsu send t1/soldier-1 -"
	over := "the message is over the 256 KiB cap; shorten it, or write it to a file and send its path"
	for _, tc := range []struct {
		name, body string
		dry        bool
		err        string
		seat       string
	}{
		{"empty text", "", false, empty, ""},
		{"blank text", " \n\t ", false, empty, ""},
		{"one character", "x", false, "", ""},
		{"empty text on a dry run", "", true, "", ""},
		{"text over the cap", strings.Repeat("x", taskdir.MaxBody+1), false, over, ""},
		{"text over the cap on a dry run", strings.Repeat("x", taskdir.MaxBody+1), true, over, ""},
		{"text over the cap from a seat", strings.Repeat("x", taskdir.MaxBody+1), false, "write it to a file in your tree and send its path", "soldier-1"},
		{"text at the cap", strings.Repeat("x", taskdir.MaxBody), false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			to, outbox := "t1/soldier-1", tk.SeatDir("lead").Outbox()
			if tc.seat != "" {
				f.e.Task, f.e.Seat, to, outbox = "t1", tc.seat, "t1/lead", tk.SeatDir(tc.seat).Outbox()
			}
			_, err := Send(f.e, to, []byte(tc.body), tc.dry, false)
			want(t, err, tc.err)
			ents, _ := os.ReadDir(outbox)
			if sent := len(ents) == 1; sent != (tc.err == "" && !tc.dry) {
				t.Fatalf("outbox holds %d files after %v", len(ents), err)
			}
		})
	}
}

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
