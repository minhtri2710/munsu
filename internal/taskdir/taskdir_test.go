package taskdir

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func read(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestFormats pins the bytes of each file taskdir writes, and each reader on them.
func TestFormats(t *testing.T) {
	d := Dir(t.TempDir())
	s := d.Seat("reviewer-1.r2")
	if err := os.MkdirAll(string(s), 0o700); err != nil {
		t.Fatal(err)
	}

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

	out := filepath.Join(string(s), "m")
	if err := os.WriteFile(out, []byte("from: forged\nto: t1/lead\nfrom: again\n\nfrom: body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1700000000, 0)
	err = Stamp(string(s), out, f, at, "t1/reviewer-1.r2")
	f.Close()
	if fi, _ := os.Stat(out); err != nil || !fi.ModTime().Equal(at) {
		t.Fatalf("Stamp: %v, mtime %v", err, fi.ModTime())
	}
	if got, want := read(t, out), "from: t1/reviewer-1.r2\nto: t1/lead\n\nfrom: body\n"; got != want {
		t.Errorf("stamped %q, want %q", got, want)
	}

	if err := d.AppendRounds(Round{N: 1, Sha: "aa", Outcome: RoundOpen}); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendRounds(Round{N: 1, Sha: "aa", Outcome: RoundFail}, Round{N: 2, Sha: "bb", Outcome: RoundOpen}); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, d.Round()), "1 aa open\n1 aa FAIL\n2 bb open\n"; got != want {
		t.Errorf("round file %q, want %q", got, want)
	}
	if err := os.WriteFile(d.Round(), []byte("1 aa open\n1 aa FAIL\n1 aa PASS\n3 cc open\n2 bb open\n2 bb STALLED\n3 cc open\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
		if err := s.WriteMark(tc.m); err != nil {
			t.Fatal(err)
		}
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

	if err := s.KeepExit(3, ExitedOwn); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Exit()); got != "3 "+ExitedOwn+"\n" {
		t.Errorf("exit file %q", got)
	}
	if s.ExitWhy(3) != ExitedOwn || s.ExitWhy(2) != "" {
		t.Errorf("ExitWhy(3) %q, ExitWhy(2) %q", s.ExitWhy(3), s.ExitWhy(2))
	}

	for _, tc := range []struct {
		s    string
		want Name
		ok   bool
	}{
		{"reviewer-1.r2", Name{"reviewer", 1, 2}, true},
		{"soldier-12", Name{"soldier", 12, 0}, true},
		{Lead, Name{}, false},
		{"soldier-0", Name{}, false},
		{"Soldier-1", Name{}, false},
	} {
		if n, ok := ParseName(tc.s); n != tc.want || ok != tc.ok || ok && n.String() != tc.s {
			t.Errorf("ParseName(%q) = %+v %v", tc.s, n, ok)
		}
	}
	if got := ReaderName("reviewer", 1, 2); got != "reviewer-1.r2" {
		t.Errorf("ReaderName = %q", got)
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
	if got := NoticeName("exit", "t1", "soldier-2", "1"); got != "exit_t1_soldier-2_1" || !IsNotice(got) || IsMail(got) {
		t.Errorf("NoticeName = %q", got)
	}
}
