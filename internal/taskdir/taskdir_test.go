package taskdir

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
)

func read(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	noErr(t, err)
	return string(data)
}

// TestWritesStayInTaskDir pins that no write below a task dir leaves it by a link a seat planted,
// whether the seat planted it before the call or swapped a dir for it after the dir was made. The
// task dir holds seats/a/outbox/m, a message to move, and seats/b/inbox made by Mkdir, and each
// row then plants its link and runs one write into the inbox. outside, which a row may fill with
// dirs to tempt the write, must stay free of files.
func TestWritesStayInTaskDir(t *testing.T) {
	swap := func(d, outside string) error {
		in := filepath.Join(d, "seats/b/inbox")
		return errors.Join(os.Rename(in, in+".real"), os.Symlink(outside, in))
	}
	write := func(d string) error {
		return Dir(d).WriteFile(filepath.Join(d, "seats/b/inbox/m"), []byte("x"), 0o600)
	}
	link := func(d string) error {
		return Dir(d).Link(filepath.Join(d, "seats/a/outbox/m"), filepath.Join(d, "seats/b/inbox/m"))
	}
	for _, tc := range []struct {
		name  string
		plant func(d, outside string) error
		op    func(d string) error
		want  string // "": done; else a token of the error
	}{
		{"mkdir of dirs that exist", func(string, string) error { return nil }, func(d string) error { return Dir(d).Mkdir(filepath.Join(d, "seats/b/inbox")) }, ""},
		{"mkdir below a link", swap, func(d string) error { return Dir(d).Mkdir(filepath.Join(d, "seats/b/inbox/x")) }, "escapes"},
		{"mkdir onto a file", func(d, _ string) error { return os.WriteFile(filepath.Join(d, "seats/b/f"), nil, 0o600) }, func(d string) error { return Dir(d).Mkdir(filepath.Join(d, "seats/b/f")) }, "exists"},
		{"mkdir of a task dir that is gone", func(d, _ string) error { return os.RemoveAll(d) }, func(d string) error { return Dir(d).Mkdir(filepath.Join(d, "seats/b/x")) }, "no such file"},
		{"link into the inbox", func(string, string) error { return nil }, link, ""},
		{"link into an inbox swapped for a link", swap, link, "escapes"},
		{"link onto a link at the new name", func(d, o string) error { return os.Symlink(o, filepath.Join(d, "seats/b/inbox/m")) }, link, "exist"},
		{"rename into the inbox", func(string, string) error { return nil }, func(d string) error {
			return Dir(d).Rename(filepath.Join(d, "seats/a/outbox/m"), filepath.Join(d, "seats/b/inbox/m"))
		}, ""},
		{"rename into an inbox swapped for a link", swap, func(d string) error {
			return Dir(d).Rename(filepath.Join(d, "seats/a/outbox/m"), filepath.Join(d, "seats/b/inbox/m"))
		}, "escapes"},
		{"write into the inbox", func(string, string) error { return nil }, func(d string) error { return Dir(d).WriteFile(filepath.Join(d, "seats/b/inbox/m"), []byte("x"), 0o600) }, ""},
		{"write into an inbox swapped for a link", swap, func(d string) error { return Dir(d).WriteFile(filepath.Join(d, "seats/b/inbox/m"), []byte("x"), 0o600) }, "escapes"},
		{"write nosync into the inbox", func(string, string) error { return nil }, func(d string) error {
			return Dir(d).WriteYAMLNoSync(filepath.Join(d, "seats/b/inbox/m"), map[string]int{"k": 1})
		}, ""},
		{"write nosync into an inbox swapped for a link", swap, func(d string) error {
			return Dir(d).WriteFileNoSync(filepath.Join(d, "seats/b/inbox/m"), []byte("x"), 0o600)
		}, "escapes"},
		{"put into the inbox", func(string, string) error { return nil }, func(d string) error {
			return Dir(d).Put(filepath.Join(d, "seats/b/inbox"), "k", []byte("x"), time.Now())
		}, ""},
		{"put into an inbox swapped for a link", swap, func(d string) error {
			return Dir(d).Put(filepath.Join(d, "seats/b/inbox"), "k", []byte("x"), time.Now())
		}, "escapes"},
		{"stamplink into the inbox", func(string, string) error { return nil }, func(d string) error {
			f, err := os.Open(filepath.Join(d, "seats/a/outbox/m"))
			if err != nil {
				return err
			}
			defer f.Close()
			return Dir(d).StampLink(filepath.Join(d, "seats/b/inbox/m"), f, time.Unix(1700000000, 0), "t1/a")
		}, ""},
		{"stamplink into an inbox swapped for a link", swap, func(d string) error {
			f, err := os.Open(filepath.Join(d, "seats/a/outbox/m"))
			if err != nil {
				return err
			}
			defer f.Close()
			return Dir(d).StampLink(filepath.Join(d, "seats/b/inbox/m"), f, time.Unix(1700000000, 0), "t1/a")
		}, "escapes"},
		{"write in a task dir swapped for a link", func(d, o string) error {
			return errors.Join(os.Rename(d, d+".real"), os.Symlink(o, d), os.MkdirAll(filepath.Join(o, "seats/b/inbox"), 0o700))
		}, write, "escapes"},
		// The record is .done/rec beside d. outside holds a rec/seats/b/inbox too, so a write that
		// followed the link to it would land there.
		{"write in a record", func(d, _ string) error {
			return os.MkdirAll(filepath.Join(filepath.Dir(d), ".done/rec/seats/b/inbox"), 0o700)
		}, func(d string) error { return write(filepath.Join(filepath.Dir(d), ".done", "rec")) }, ""},
		{"write in a record whose .done is swapped for a link", func(d, o string) error {
			done := filepath.Join(filepath.Dir(d), ".done")
			return errors.Join(os.MkdirAll(filepath.Join(done, "rec/seats/b/inbox"), 0o700), os.Rename(done, done+".real"),
				os.Symlink(o, done), os.MkdirAll(filepath.Join(o, "rec/seats/b/inbox"), 0o700))
		}, func(d string) error { return write(filepath.Join(filepath.Dir(d), ".done", "rec")) }, "escapes"},
	} {
		d, outside := filepath.Join(t.TempDir(), "task"), t.TempDir()
		noErr(t, errors.Join(os.MkdirAll(d, 0o700), Dir(d).Mkdir(filepath.Join(d, "seats/a/outbox")), Dir(d).Mkdir(filepath.Join(d, "seats/b/inbox"))))
		noErr(t, errors.Join(os.WriteFile(filepath.Join(d, "seats/a/outbox/m"), []byte("m"), 0o600), tc.plant(d, outside)))
		err := tc.op(d)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		filepath.WalkDir(outside, func(p string, e fs.DirEntry, _ error) error {
			if !e.IsDir() {
				t.Errorf("%s: %s landed outside the task dir", tc.name, p)
			}
			return nil
		})
	}
	if err := Dir("/a").Mkdir("/b/c"); err == nil || !strings.Contains(err.Error(), "not inside") {
		t.Errorf("Mkdir outside the task dir = %v, want an error naming the dir", err)
	}
}

// TestFormats pins the bytes of each file taskdir writes, and each reader on them.
func TestFormats(t *testing.T) {
	d := Dir(t.TempDir())
	s := d.Seat("reviewer-1.r2")
	noErr(t, os.MkdirAll(string(s), 0o700))

	for _, tc := range []struct {
		steer bool
		want  string
	}{
		{false, "from: munsu\nto: t1/lead\n\nbody\n"},
		{true, "from: munsu\nto: t1/lead\nsteer: yes\n\nbody\n"},
	} {
		if got := string(Message("munsu", "t1/lead", tc.steer, []byte("body\n"))); got != tc.want {
			t.Errorf("Message steer=%v = %q, want %q", tc.steer, got, tc.want)
		}
	}

	h, body, found := ParseHead("from: lead\nfrom: munsu\nto: t1/a-1\nto: t1/b-1\nsteer: yes\n\nbody\n\nmore")
	if h.From() != "lead" || h.To() != "t1/b-1" || !h.Steered() || body != "body\n\nmore" || !found {
		t.Errorf("ParseHead = %q %q %v; From %q To %q", h, body, found, h.From(), h.To())
	}
	const header = "from: lead\nto: t1/lead\n\n"
	if got, whole, err := HeadOf(strings.NewReader(header)); got.To() != "t1/lead" || !whole || err != nil {
		t.Errorf("HeadOf = %q, %t, %v", got, whole, err)
	}
	r := io.MultiReader(strings.NewReader(header), iotest.ErrReader(io.ErrUnexpectedEOF))
	if got, whole, err := HeadOf(r); got != nil || whole || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("HeadOf after read error = %q, %t, %v", got, whole, err)
	}
	for _, tc := range []struct {
		head   Head
		sender string
		want   bool
	}{
		{Head{"from: t1/a-1", "to: t1/lead"}, "t1/a-1", true},
		{Head{"to: t1/lead", "from: t1/a-1"}, "t1/a-1", false},
		{Head{"from: t1/a-1", "from: t1/a-1", "to: t1/lead"}, "t1/a-1", false},
		{Head{"from: t1/b-1", "to: t1/lead"}, "t1/a-1", false},
	} {
		if got := tc.head.StampedBy(tc.sender); got != tc.want {
			t.Errorf("%q.StampedBy(%q) = %v", tc.head, tc.sender, got)
		}
	}

	noErr(t, d.AppendRounds(Round{N: 1, Sha: "aa", Outcome: RoundOpen}))
	noErr(t, d.AppendRounds(Round{N: 1, Sha: "aa", Outcome: RoundFail}, Round{N: 2, Sha: "bb", Outcome: RoundOpen}))
	if got, want := read(t, d.Round()), "1 aa open\n1 aa FAIL\n2 bb open\n"; got != want {
		t.Errorf("round file %q, want %q", got, want)
	}
	// A line on another sha ends no round.
	noErr(t, os.WriteFile(d.Round(), []byte("1 aa open\n1 aa FAIL\n1 aa PASS\n3 cc open\n2 bb open\n2 aa PASS\n2 bb STALLED\n3 cc open\n3 aa PASS\n"), 0o600))
	if rs, _ := d.Rounds(); !slices.Equal(rs, []Round{{1, "aa", RoundFail}, {2, "bb", RoundStalled}, {3, "cc", RoundOpen}}) {
		t.Errorf("Rounds = %+v", rs)
	}

	for _, tc := range []struct {
		m    Mark
		want string
	}{
		{Mark{VerdictPass, "0b6e2f4a"}, "PASS 0b6e2f4a\n"},
		{SupersededBy(2), "ABSENT superseded by round 2\n"},
	} {
		noErr(t, s.WriteMark(tc.m))
		if got := read(t, s.Verdict()); got != tc.want {
			t.Errorf("verdict file %q, want %q", got, tc.want)
		}
		if m, err := s.ReadMark(); m != tc.m || err != nil {
			t.Errorf("ReadMark = %+v %v, want %+v", m, err, tc.m)
		}
	}
	if !SupersededBy(2).Superseded(1) || SupersededBy(2).Superseded(2) {
		t.Error("SupersededBy(2) is not round 1's superseded mark alone")
	}

	noErr(t, s.KeepExit(3, ExitedOwn))
	if got := read(t, s.Exit()); got != "3 "+ExitedOwn+"\n" {
		t.Errorf("exit file %q", got)
	}
	w3, err3 := s.ExitWhy(3)
	w2, err2 := s.ExitWhy(2)
	if w3 != ExitedOwn || err3 != nil || w2 != "" || err2 != nil {
		t.Errorf("ExitWhy(3) %q %v, ExitWhy(2) %q %v", w3, err3, w2, err2)
	}

	for _, tc := range nameCases {
		if n, ok := ParseName(tc.s); n != tc.want || ok != tc.ok || ok && n.String() != tc.s {
			t.Errorf("ParseName(%q) = %+v %v", tc.s, n, ok)
		}
	}

	for _, tc := range []struct {
		name string
		id   string
		sec  int64
		ok   bool
	}{
		{RecordName("fix.login", 1700000000), "fix.login", 1700000000, true},
		{"a.b", "", 0, false},
		{"a", "", 0, false},
	} {
		if id, sec, ok := ParseRecord(tc.name); id != tc.id || sec != tc.sec || ok != tc.ok {
			t.Errorf("ParseRecord(%q) = %q %d %v", tc.name, id, sec, ok)
		}
	}
	// The journal numbers events from 1; a torn last line, as a writer that died mid-write leaves,
	// is ended and skipped, and the next event follows the last whole one.
	if evs, err := d.ReadEvents(0); evs != nil || err != nil {
		t.Errorf("ReadEvents of no journal = %+v %v", evs, err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.FixedZone("x", 3600))
	for _, ev := range []Event{{Kind: EventRoundOpened, Round: 1, Time: at}, {Kind: EventRoundClosed, Round: 1, Detail: "FAIL\x1b[2J\nmore"}} {
		if _, err := d.AppendEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(d.Events(), os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		_, err = f.WriteString(`{"seq":3,"kind":"tor`)
		f.Close()
	}
	noErr(t, err)
	size, serr := d.EventsSize()
	if ev, err := d.AppendEvent(Event{Kind: EventTaskStopped}); err != nil || ev.Seq != 3 {
		t.Errorf("AppendEvent after a torn line = %+v %v, want seq 3", ev, err)
	}
	if got := read(t, d.Events()); !strings.HasPrefix(got, `{"seq":1,"time":"2026-11-30T23:00:00Z","kind":"round.opened","round":1}`+"\n") || !strings.Contains(got, `"detail":"FAIL more"`) {
		t.Errorf("events.jsonl %q", got)
	}
	evs, err := d.ReadEvents(1)
	if kinds := func() (k []string) {
		for _, ev := range evs {
			k = append(k, fmt.Sprint(ev.Seq, ev.Kind))
		}
		return k
	}(); err != nil || !slices.Equal(kinds, []string{"2round.closed", "3task.stopped"}) {
		t.Errorf("ReadEvents(1) = %v %v", kinds, err)
	}
	// A page from an offset kept before an append reads that append alone, the torn line skipped.
	if p, err := d.EventPage(size, 0, 0); serr != nil || err != nil || len(p.Events) != 1 || p.Events[0].Seq != 3 {
		t.Errorf("EventPage(%d) = %+v %v %v", size, p, err, serr)
	}
	// A long journal: SeekEvents skips to a line start just before the first event past after,
	// pages of a limit resume at Next with no gap or repeat, and a line not yet ended waits.
	for range 2000 {
		if _, err := d.AppendEvent(Event{Kind: EventRoundOpened, Detail: strings.Repeat("x", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	full, _ := d.EventsSize()
	for _, after := range []int64{0, 2, 1000, 2002, 2003, 5000} {
		off, err := d.SeekEvents(after)
		p, perr := d.EventPage(off, after, 0)
		want := max(0, min(2003-after, 2003))
		if err != nil || perr != nil || int64(len(p.Events)) != want || want > 0 && p.Events[0].Seq != after+1 || after == 1000 && off < full*2/5 {
			t.Errorf("SeekEvents(%d) = %d of %d: %d events %v %v", after, off, full, len(p.Events), err, perr)
		}
	}
	f, err = os.OpenFile(d.Events(), os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		_, err = f.WriteString(`{"seq":2004,"kind":"round.op`)
		f.Close()
	}
	noErr(t, err)
	var seqs []int64
	for p := (EventPage{More: true}); p.More; {
		if p, err = d.EventPage(p.Next, 1990, 4); err != nil {
			t.Fatal(err)
		}
		for _, ev := range p.Events {
			seqs = append(seqs, ev.Seq)
		}
		if p.Next > full {
			t.Fatalf("page ended at %d, past the whole lines to %d", p.Next, full)
		}
	}
	want := make([]int64, 13)
	for i := range want {
		want[i] = 1991 + int64(i)
	}
	if !slices.Equal(seqs, want) {
		t.Errorf("pages read %v", seqs)
	}

	// A torn tail longer than eventTail (4 KiB) still preserves the last valid seq.
	dLongTorn := Dir(t.TempDir())
	for range 5 {
		if _, err := dLongTorn.AppendEvent(Event{Kind: EventRoundOpened}); err != nil {
			t.Fatal(err)
		}
	}
	f, err = os.OpenFile(dLongTorn.Events(), os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		_, err = f.WriteString(`{"seq":6,"kind":"torn","detail":"` + strings.Repeat("z", eventTail+1024))
		f.Close()
	}
	noErr(t, err)
	if ev, err := dLongTorn.AppendEvent(Event{Kind: EventTaskStopped}); err != nil || ev.Seq != 6 {
		t.Errorf("AppendEvent after >4KiB torn line = %+v %v, want seq 6", ev, err)
	}
	if evs, err := dLongTorn.ReadEvents(5); err != nil || len(evs) != 1 || evs[0].Seq != 6 || evs[0].Kind != EventTaskStopped {
		t.Errorf("ReadEvents(5) after >4KiB torn line = %+v %v, want single seq 6", evs, err)
	}

	// Spent counts a headless seat's run not yet collected (including an uncollected Launch
	// record without ident), and nothing for a pane seat or a generation collected.
	for _, tc := range []struct {
		st            Seat
		headless, ran bool
		runs, unknown int
	}{
		{Seat{Gen: 2, Collected: 1, Usage: &Usage{Runs: 1}}, true, true, 1, 1},
		{Seat{Gen: 2, Collected: 1, Usage: &Usage{Runs: 1}}, true, false, 1, 0},
		{Seat{Gen: 2, Collected: 2, Usage: &Usage{Runs: 2}}, true, true, 2, 0},
		{Seat{Gen: 2}, false, true, 0, 0},
		{Seat{Gen: 2, Collected: 1, Usage: &Usage{Runs: 1}, Launch: &Launch{Gen: 2, State: LaunchPending}}, true, false, 1, 1},
		{Seat{Gen: 1, Launch: &Launch{Gen: 1, State: LaunchUncertain}}, true, false, 0, 1},
		{Seat{Gen: 2, Collected: 1, Usage: &Usage{Runs: 1}, Launch: &Launch{Gen: 1, State: LaunchUncertain}}, true, false, 1, 0},
		{Seat{Gen: 2, Collected: 2, Usage: &Usage{Runs: 2}, Launch: &Launch{Gen: 2, State: LaunchPending}}, true, false, 2, 0},
		{Seat{Gen: 2, Launch: &Launch{Gen: 2, State: LaunchUncertain}}, false, false, 0, 0},
	} {
		u := tc.st.Spent(tc.headless, tc.ran)
		if (u == nil) != (tc.runs == 0 && tc.unknown == 0) || u != nil && (u.Runs != tc.runs || u.Uncollected != tc.unknown) {
			t.Errorf("Spent(%+v, %v, %v) = %+v", tc.st, tc.headless, tc.ran, u)
		}
	}

	// Seat.Launch YAML round-trip, backward compatibility when omitted, and Launch helpers.
	launchAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	owner := proc.Ident{PID: 4242, Start: launchAt, Boot: "boot-1", Ticks: 99, Program: "munsu"}
	withLaunch := Seat{
		Role: "reviewer", Harness: "claude", Gen: 2,
		Launch: &Launch{Gen: 2, At: launchAt, Owner: owner, State: LaunchUncertain},
	}
	noErr(t, d.WriteYAML(s.SeatYAML(), &withLaunch))
	gotSeat, err := s.Seat()
	noErr(t, err)
	if gotSeat.Launch == nil || gotSeat.Launch.Gen != 2 || !gotSeat.Launch.At.Equal(launchAt) ||
		gotSeat.Launch.Owner != owner || gotSeat.Launch.State != LaunchUncertain || !gotSeat.HasUncertainLaunch() {
		t.Errorf("Seat.Launch round-trip = %+v", gotSeat.Launch)
	}
	gotSeat.Gen = 3
	if gotSeat.HasUncertainLaunch() {
		t.Errorf("HasUncertainLaunch() = true for stale Launch.Gen %d != Seat.Gen %d", gotSeat.Launch.Gen, gotSeat.Gen)
	}
	gotSeat.Gen = 2
	gotSeat.ClearLaunch()
	if gotSeat.Launch != nil || gotSeat.HasUncertainLaunch() {
		t.Errorf("ClearLaunch left %+v", gotSeat.Launch)
	}
	noErr(t, d.WriteYAML(s.SeatYAML(), gotSeat))
	if raw := read(t, s.SeatYAML()); strings.Contains(raw, "launch:") {
		t.Errorf("omitted Launch serialized into seat.yaml: %q", raw)
	}
	noErr(t, os.WriteFile(s.SeatYAML(), []byte("role: reviewer\nharness: claude\ngen: 1\n"), 0o600))
	if oldSeat, err := s.Seat(); err != nil || oldSeat.Launch != nil || oldSeat.HasUncertainLaunch() {
		t.Errorf("legacy seat.yaml without launch = %+v %v", oldSeat, err)
	}
	// A sum past its type's largest value stays there and counts as incomplete.
	big := Usage{InputTokens: math.MaxInt64, CostUSD: math.MaxFloat64, Runs: 1}
	if s := big.Add(big); s.InputTokens != math.MaxInt64 || s.CostUSD != math.MaxFloat64 || s.TokensIncomplete != 1 || s.CostIncomplete != 1 || !s.Incomplete() || s.Runs != 2 {
		t.Errorf("Add past the largest = %+v", s)
	}

	if got := NoticeName("exit", "t1", "soldier-2", "1"); got != "exit_t1_soldier-2_1" || !IsNotice(got) || IsMail(got) ||
		!slices.Equal(NoticeParts(got), []string{"exit", "t1", "soldier-2", "1"}) {
		t.Errorf("NoticeName = %q", got)
	}
}

var nameCases = []struct {
	s    string
	want Name
	ok   bool
}{
	{"reviewer-1.r2", Name{"reviewer", 1, 2}, true},
	{"soldier-12", Name{"soldier", 12, 0}, true},
	{Lead, Name{}, false},
	{"soldier-0", Name{}, false},
	{"Soldier-1", Name{}, false},
}

func FuzzParseName(f *testing.F) {
	for _, tc := range nameCases {
		f.Add(tc.s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, ok := ParseName(s)
		if !ok {
			return
		}
		if again, ok := ParseName(n.String()); !ok || again != n {
			t.Fatalf("ParseName(%q) = %+v, ParseName(%q) = %+v %v", s, n, n.String(), again, ok)
		}
	})
}

// TestOpenFileAndAppendEventConcurrentCreate pins that concurrent first-append creation succeeds
// with contiguous seqs, while a dangling symlink escaping the task dir and a missing parent dir
// still fail cleanly.
func TestOpenFileAndAppendEventConcurrentCreate(t *testing.T) {
	const (
		trials     = 5
		goroutines = 24
	)
	for trial := range trials {
		d := Dir(filepath.Join(t.TempDir(), "task"))
		noErr(t, os.MkdirAll(string(d), 0o700))

		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, goroutines)
		for g := range goroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				if _, err := d.AppendEvent(Event{Kind: EventTaskStarted, Detail: fmt.Sprintf("g=%d", id)}); err != nil {
					errs <- fmt.Errorf("trial %d g=%d: %w", trial, id, err)
				}
			}(g)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}

		evs, err := d.ReadEvents(0)
		noErr(t, err)
		if len(evs) != goroutines {
			t.Fatalf("trial %d: got %d events, want %d", trial, len(evs), goroutines)
		}
		for i, ev := range evs {
			if want := int64(i + 1); ev.Seq != want {
				t.Fatalf("trial %d: ev[%d].Seq = %d, want %d", trial, i, ev.Seq, want)
			}
		}
	}

	// Dangling symlink escaping the task dir at events.jsonl must be refused without creating the target.
	d, outside := Dir(filepath.Join(t.TempDir(), "task")), t.TempDir()
	noErr(t, os.MkdirAll(string(d), 0o700))
	target := filepath.Join(outside, "escaped.jsonl")
	noErr(t, os.Symlink(target, d.Events()))
	if _, err := d.AppendEvent(Event{Kind: EventTaskStarted}); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Errorf("AppendEvent on escaping dangling symlink = %v, want escapes error", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("escaping symlink target stat = %v, want ErrNotExist", err)
	}

	// Missing parent directory must return fs.ErrNotExist promptly.
	if f, err := d.OpenFile(filepath.Join(string(d), "missing", "events.jsonl"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600); !errors.Is(err, fs.ErrNotExist) {
		if f != nil {
			f.Close()
		}
		t.Errorf("OpenFile with missing parent = %v, want ErrNotExist", err)
	}
}

func TestChecksAndFindingDismissals(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	d := Dir(filepath.Join(root, "t1"))
	outside := filepath.Join(root, "secret.txt")
	noErr(t, os.MkdirAll(string(d), 0o700))
	noErr(t, os.WriteFile(outside, []byte("secret"), 0o600))

	// Valid 40-hex SHA round-trips; invalid SHA is refused.
	sha := strings.Repeat("a", 40)
	if got := d.Checks("../escape"); got != "" {
		t.Fatalf("Checks(../escape) = %q, want empty", got)
	}
	rec := CheckRecord{
		UUID:   "u1",
		Sha:    sha,
		Passed: true,
		Results: []CheckResult{{
			Name:     "unit",
			Command:  []string{"go", "test"},
			OK:       true,
			ExitCode: 0,
			At:       time.Unix(1700000000, 0).UTC(),
		}},
		At: time.Unix(1700000000, 0).UTC(),
	}
	noErr(t, d.WriteChecks(rec))
	got, err := d.ReadChecks(sha)
	noErr(t, err)
	if got.UUID != "u1" || got.Sha != sha || !got.Passed || len(got.Results) != 1 || !got.Results[0].OK {
		t.Fatalf("ReadChecks = %+v", got)
	}

	// ReadFile refuses escaping symlinks planted in the task dir.
	link := filepath.Join(string(d), "round")
	noErr(t, os.Symlink(outside, link))
	if _, err := d.Rounds(); err == nil {
		t.Fatal("Rounds followed escaping symlink")
	}

	// Findings extracts unique structured IDs across supported prefixes.
	body := "FINDING F1: [nonblocking] src/a.go:41: race condition\n- [F2] unchecked error\n* finding:F3 stale lock\nFINDING F1: duplicate\nplain line\n"
	if fs := Findings(body); !slices.Equal(fs, []Finding{{ID: "F1", Path: "src/a.go", Line: 41, Text: "race condition"}, {ID: "F2", Blocking: true, Text: "unchecked error"}, {ID: "F3", Blocking: true, Text: "stale lock"}}) {
		t.Fatalf("Findings = %v, want [F1 F2 F3]", fs)
	}

	// Per-finding dismissals validate IDs and write exclusively.
	sd := d.Seat("reviewer-1.r1")
	noErr(t, d.Mkdir(string(sd)))
	if err := sd.WriteFindingDismissal("../bad", Dismissal{Reason: "x"}); err == nil {
		t.Fatal("WriteFindingDismissal allowed path traversal")
	}
	dx := Dismissal{UUID: "u1", Round: 1, Sha: sha, Seat: "reviewer-1.r1", Request: "q1", Reason: "false positive"}
	noErr(t, sd.WriteFindingDismissal("F1", dx))
	if err := sd.WriteFindingDismissal("F1", dx); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second WriteFindingDismissal = %v, want ErrExist", err)
	}
	// Case-distinct finding IDs (F1 vs f1) do not collide even on case-insensitive filesystems.
	dxLower := Dismissal{UUID: "u1", Round: 1, Sha: sha, Seat: "reviewer-1.r1", Request: "q1", Reason: "lowercase finding"}
	noErr(t, sd.WriteFindingDismissal("f1", dxLower))
	gotUpper, err := sd.ReadFindingDismissal("F1")
	noErr(t, err)
	gotLower, err := sd.ReadFindingDismissal("f1")
	noErr(t, err)
	if gotUpper.Finding != "F1" || gotUpper.Reason != "false positive" || gotLower.Finding != "f1" || gotLower.Reason != "lowercase finding" {
		t.Fatalf("case-distinct dismissals = %+v, %+v", gotUpper, gotLower)
	}
	all, err := sd.ReadDismissals()
	noErr(t, err)
	if len(all) != 2 || all[0].Finding != "F1" || all[1].Finding != "f1" {
		t.Fatalf("ReadDismissals = %+v, want [F1 f1]", all)
	}

	// Replacing seats/<reader> with a symlink escaping the task dir fails closed on ReadMark,
	// ReadDismissal, and ReadDismissals.
	forgedDir := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "verdict"), []byte("PASS q1\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "dismissed"), []byte("uuid: u1\nround: 1\nsha: "+sha+"\nseat: reviewer-2.r1\nrequest: q1\nreason: forged\n"), 0o600))
	noErr(t, os.MkdirAll(filepath.Join(forgedDir, "dismissals"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "dismissals", "4631.yaml"), []byte("uuid: u1\nround: 1\nsha: "+sha+"\nseat: reviewer-2.r1\nrequest: q1\nfinding: F1\nreason: forged\n"), 0o600))
	escapingSeat := d.Seat("reviewer-2.r1")
	noErr(t, os.Symlink(forgedDir, string(escapingSeat)))
	if _, err := escapingSeat.ReadMark(); err == nil {
		t.Fatal("ReadMark followed escaping seat symlink")
	}
	if _, err := escapingSeat.ReadDismissal(); err == nil {
		t.Fatal("ReadDismissal followed escaping seat symlink")
	}
	if _, err := escapingSeat.ReadDismissals(); err == nil {
		t.Fatal("ReadDismissals followed escaping seat symlink")
	}
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "seat.yaml"), []byte("role: reviewer\nharness: claude\ngen: 1\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "ident"), []byte("pid: 1\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "exit"), []byte("1 it exited on its own\n"), 0o600))
	if _, err := escapingSeat.Seat(); err == nil {
		t.Fatal("Seat followed escaping seat symlink")
	}
	if _, err := escapingSeat.ReadIdent(); err == nil {
		t.Fatal("ReadIdent followed escaping seat symlink")
	}
	if _, err := escapingSeat.ExitWhy(1); err == nil {
		t.Fatal("ExitWhy followed escaping seat symlink")
	}
	// Negative Spend is refused; escaping exchanges/<root> symlink is refused by Spend/ReadExchange.
	rootEx := Exchange{ID: "11111111-1111-4111-8111-111111111111", Budget: 3, To: []string{"a-1"}}
	noErr(t, d.OpenExchange(rootEx))
	if err := d.Spend(rootEx, -1); err == nil {
		t.Fatal("Spend(-1) succeeded, want refusal")
	}
	if err := d.Spend(rootEx, 1); err != nil {
		t.Fatalf("Spend(1) failed: %v", err)
	}
	escExID := "22222222-2222-4222-8222-222222222222"
	noErr(t, os.Symlink(forgedDir, filepath.Join(d.Exchanges(), escExID)))
	if err := d.Spend(Exchange{ID: escExID, Budget: 3}, 1); err == nil {
		t.Fatal("Spend followed escaping exchange symlink")
	}
	if _, err := d.ReadExchange(escExID); err == nil {
		t.Fatal("ReadExchange followed escaping exchange symlink")
	}
	// SeatDir.Read, SeatDir.Waits, Dir.IsClosed, Dir.ExchangeIDs, Dir.RoundOpened, and Dir.SeatNames
	// stay confined to os.Root and preserve missing-dir / EISDIR contracts.
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "hold"), nil, 0o600))
	noErr(t, os.MkdirAll(filepath.Join(forgedDir, "held"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "held", "m1"), []byte("x"), 0o600))
	noErr(t, os.MkdirAll(filepath.Join(forgedDir, "rw"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "rw", "done"), []byte("x"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "last.txt"), []byte("x"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(forgedDir, "closed"), nil, 0o600))
	if ss := escapingSeat.Read(); ss.Hold || ss.Held != 0 || ss.Done || !ss.Last.IsZero() ||
		ss.HoldErr == nil || ss.HeldErr == nil || ss.DoneErr == nil || ss.LastErr == nil {
		t.Fatalf("Read followed escaping seat symlink: %+v", ss)
	}
	if _, err := d.IsClosed(escExID); err == nil {
		t.Fatal("IsClosed followed escaping exchange symlink")
	}
	if _, err := d.RoundOpened(); err == nil {
		t.Fatal("RoundOpened followed escaping round symlink")
	}
	// StampLink creates a fresh inode with mtime preserved and returns fs.ErrExist on collision.
	srcPath := filepath.Join(string(d), "src.msg")
	dstPath := filepath.Join(string(d), "dst.msg")
	stampAt := time.Unix(1700001234, 0).UTC()
	noErr(t, os.WriteFile(srcPath, []byte("from: forged\nto: t1/lead\n\nhello\n"), 0o600))
	sf, err := os.Open(srcPath)
	noErr(t, err)
	defer sf.Close()
	noErr(t, d.StampLink(dstPath, sf, stampAt, "t1/soldier-1"))
	if err := d.StampLink(dstPath, sf, stampAt, "t1/other"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second StampLink = %v, want fs.ErrExist", err)
	}
	sfi, err := os.Stat(srcPath)
	noErr(t, err)
	dfi, err := os.Stat(dstPath)
	noErr(t, err)
	if os.SameFile(sfi, dfi) || !dfi.ModTime().Equal(stampAt) || read(t, dstPath) != "from: t1/soldier-1\nto: t1/lead\n\nhello\n" {
		t.Fatalf("StampLink inode/mtime/body mismatch: same=%v mtime=%v body=%q", os.SameFile(sfi, dfi), dfi.ModTime(), read(t, dstPath))
	}
	// Missing task dir returns empty slices / false for ExchangeIDs, SeatNames, IsClosed.
	missing := Dir(filepath.Join(root, "gone"))
	if ids, err := missing.ExchangeIDs(false); err != nil || len(ids) != 0 {
		t.Fatalf("missing ExchangeIDs = (%v, %v), want (nil, nil)", ids, err)
	}
	if closed, err := missing.IsClosed(rootEx.ID); err != nil || closed {
		t.Fatalf("missing IsClosed = (%v, %v), want (false, nil)", closed, err)
	}
	if names, err := missing.SeatNames(); err != nil || len(names) != 0 {
		t.Fatalf("missing SeatNames = (%v, %v), want (nil, nil)", names, err)
	}
	// Replacing exchanges/ with an escaping symlink fails closed in ExchangeIDs.
	noErr(t, os.RemoveAll(d.Exchanges()))
	noErr(t, os.Symlink(forgedDir, d.Exchanges()))
	if _, err := d.ExchangeIDs(false); err == nil {
		t.Fatal("ExchangeIDs followed escaping exchanges symlink")
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
