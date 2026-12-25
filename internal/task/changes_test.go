package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestChanges lists one hand-in's files by what git did to them and opens one file's diff with
// its line numbers, a name git would read as a pattern taken literally. A path that is not one of
// the listed files is refused beside the listed one that opens; uncommitted files are counted
// apart from the hand-in.
func TestChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	s, err := tk.seat(tk.HandinSeat())
	noErr(t, err)
	tree := s.Tree.Path
	write := func(name, body string) {
		noErr(t, os.MkdirAll(filepath.Dir(filepath.Join(tree, name)), 0o700))
		noErr(t, os.WriteFile(filepath.Join(tree, name), []byte(body), 0o600))
	}
	ctx := context.Background()

	c, err := Changes(ctx, f.e, "t1", "", "")
	noErr(t, err)
	if c.Sha != "" || c.HandIn != nil || len(c.Files) != 0 || !c.Live {
		t.Fatalf("no hand-in yet: %+v", c)
	}
	// A pane seat's last screen is no report of its step.
	noErr(t, tk.Dir().WriteFile(tk.SeatDir(tk.HandinSeat()).Last(), []byte("a screen\n"), 0o600))
	if rec, err := StepRecordsOf(ctx, f.e, "t1", tk.UUID); err != nil || rec.Reply != "" || tk.Headless(tk.HandinSeat()) {
		t.Fatalf("a pane seat with no hand-in: %+v, %v", rec, err)
	}

	// The base holds the files the hand-in deletes and renames.
	write("gone.txt", "bye\n")
	write("becomes-dir", "was a file\n")
	write("becomes-file/inner", "was inside\n")
	write("deeper", "r1\nr2\nr3\nr4\n")
	write("higher/leaf", "h1\nh2\nh3\nh4\n")
	write("moved", "m1\nm2\nm3\nm4\n")
	write("old name.txt", "one\ntwo\nthree\nfour\n")
	git(t, tree, "add", "-A")
	git(t, tree, "commit", "-q", "-m", "base")
	tk.BaseSha = git(t, tree, "rev-parse", "HEAD")
	noErr(t, tk.save())
	noErr(t, os.Remove(filepath.Join(tree, "gone.txt")))
	noErr(t, os.Rename(filepath.Join(tree, "old name.txt"), filepath.Join(tree, "new name.txt")))
	write("new name.txt", "one\ntwo\nthree\nfive\n")
	noErr(t, os.Remove(filepath.Join(tree, "becomes-dir")))
	write("becomes-dir/other", "unrelated addition\n")
	noErr(t, os.RemoveAll(filepath.Join(tree, "becomes-file")))
	write("becomes-file", "now a file\n")
	// A rename to a path under its old one, one back up, and one whose old name turns into a
	// directory of a patch past the cap.
	noErr(t, os.Remove(filepath.Join(tree, "deeper")))
	write("deeper/leaf", "r1\nr2\nr3\nr5\n")
	noErr(t, os.RemoveAll(filepath.Join(tree, "higher")))
	write("higher", "h1\nh2\nh3\nh5\n")
	noErr(t, os.Remove(filepath.Join(tree, "moved")))
	write("zz-moved", "m1\nm2\nm3\nm5\n")
	write("moved/huge", strings.Repeat(strings.Repeat("1", 200)+"\n", HandInDiffCap/201+64))
	write("bin.dat", "a\x00b")
	write(":(glob)x", "magic\n")
	write("*.txt", "star\n")
	write("tab\there", "tab\n")
	write("big.txt", strings.Repeat(strings.Repeat("0", 200)+"\n", HandInDiffCap/201+64))
	write("many.txt", strings.Repeat("x\n", fileDiffLines+10))
	write("long.txt", strings.Repeat("y", fileDiffLine+1)+"\n")
	write("space.txt", "trailing \n\n  \n")
	git(t, tree, "add", "-A")
	git(t, tree, "commit", "-q", "-m", "change")
	sha := git(t, tree, "rev-parse", "HEAD")
	noErr(t, tk.TakeHandin(f.e, sha))
	write("dirty.txt", "not committed\n")

	c, err = Changes(ctx, f.e, "t1", "", "")
	noErr(t, err)
	if c.Sha != sha || c.Latest != sha || c.FilesCut != "" || len(c.Shas) != 1 {
		t.Fatalf("latest hand-in: %+v", c)
	}
	got := map[string]ChangedFile{}
	for _, cf := range c.Files {
		got[cf.Path] = cf
	}
	for _, want := range []ChangedFile{
		{Path: "gone.txt", Status: "deleted", Del: 1},
		{Path: "new name.txt", Old: "old name.txt", Status: "renamed", Add: 1, Del: 1},
		{Path: "bin.dat", Status: "added", Binary: true},
		{Path: ":(glob)x", Status: "added", Add: 1},
		{Path: "*.txt", Status: "added", Add: 1},
		{Path: "tab\there", Status: "added", Add: 1},
	} {
		if got[want.Path] != want {
			t.Errorf("file %q: %+v, want %+v", want.Path, got[want.Path], want)
		}
	}
	if len(c.Uncommitted) != 1 || c.Uncommitted[0].Count != 1 || got["dirty.txt"].Path != "" {
		t.Errorf("uncommitted: %+v", c.Uncommitted)
	}

	// The recorded tree is the seat's to rewrite: a link to another repository is not counted.
	other := filepath.Join(t.TempDir(), "other")
	noErr(t, os.MkdirAll(other, 0o700))
	git(t, other, "init", "-q")
	git(t, other, "commit", "-q", "--allow-empty", "-m", "other")
	noErr(t, os.WriteFile(filepath.Join(other, "private"), nil, 0o600))
	noErr(t, os.Rename(tree, tree+".kept"))
	noErr(t, os.Symlink(other, tree))
	swapped, err := Changes(ctx, f.e, "t1", "", "")
	noErr(t, err)
	if len(swapped.Uncommitted) != 1 || swapped.Uncommitted[0].Count != 0 || swapped.Uncommitted[0].Error == "" {
		t.Errorf("a swapped tree: %+v", swapped.Uncommitted)
	}
	noErr(t, os.Remove(tree))
	noErr(t, os.Rename(tree+".kept", tree))

	diff := func(path string) FileDiff {
		t.Helper()
		d, err := ChangedFileDiff(ctx, f.e, "t1", tk.UUID, sha, path)
		noErr(t, err)
		return d
	}
	text := func(d FileDiff, k string) []string {
		var out []string
		for _, l := range d.Lines {
			if l.K == k {
				out = append(out, l.T)
			}
		}
		return out
	}
	if d := diff("new name.txt"); d.Cut != "" || d.Lines[len(d.Lines)-1] != (DiffLine{K: "add", N: 4, T: "five"}) ||
		d.Lines[len(d.Lines)-2] != (DiffLine{K: "del", O: 4, T: "four"}) {
		t.Errorf("renamed file: %+v", d)
	}
	for path, want := range map[string]string{":(glob)x": "magic", "*.txt": "star", "tab\there": "tab"} {
		if add := text(diff(path), "add"); len(add) != 1 || add[0] != want {
			t.Errorf("diff of %q adds %q, want only %q", path, add, want)
		}
	}
	for path, want := range map[string][2]string{
		"becomes-dir":        {"", "was a file"},
		"becomes-dir/other":  {"unrelated addition", ""},
		"becomes-file":       {"now a file", ""},
		"becomes-file/inner": {"", "was inside"},
	} {
		d := diff(path)
		if add, del := strings.Join(text(d, "add"), "|"), strings.Join(text(d, "del"), "|"); add != want[0] || del != want[1] {
			t.Errorf("diff of %q: adds %q, deletes %q, want %q", path, add, del, want)
		}
	}
	for path, want := range map[string][2]string{"deeper/leaf": {"r5", "r4"}, "higher": {"h5", "h4"}, "zz-moved": {"m5", "m4"}} {
		d := diff(path)
		if add, del := strings.Join(text(d, "add"), "|"), strings.Join(text(d, "del"), "|"); d.File.Status != "renamed" || d.Cut != "" || add != want[0] || del != want[1] {
			t.Errorf("diff of %q (%s, cut %q): adds %q, deletes %q, want %q", path, d.File.Status, d.Cut, add, del, want)
		}
	}
	if add := text(diff("space.txt"), "add"); len(add) != 3 || add[0] != "trailing " || add[2] != "  " {
		t.Errorf("trailing whitespace: %q", add)
	}
	if d := diff("bin.dat"); !d.File.Binary || len(text(d, "add")) != 0 {
		t.Errorf("binary file: %+v", d)
	}
	// A diff past the cap ends on a whole line.
	if d := diff("big.txt"); len(d.Lines) == 0 || d.Lines[len(d.Lines)-1].T != strings.Repeat("0", 200) {
		t.Errorf("big.txt ends %+v", d.Lines[max(0, len(d.Lines)-1):])
	}
	for path, want := range map[string]string{"big.txt": "of a diff over 512 KiB", "many.txt": "the first 5000 lines", "long.txt": "lines over 2000 bytes"} {
		if d := diff(path); !strings.Contains(d.Cut, want) || len(d.Lines) > fileDiffLines {
			t.Errorf("%s: cut %q, %d lines", path, d.Cut, len(d.Lines))
		}
	}

	// The primary's .git naming another repository that holds the same commits is not read, for the
	// list or a diff; restored, it reads again.
	primary := f.e.Config.Projects["p"].Path
	copied := filepath.Join(t.TempDir(), "copy")
	git(t, primary, "clone", "-q", "--mirror", primary, copied)
	dotgit := filepath.Join(primary, ".git")
	noErr(t, os.Rename(dotgit, dotgit+".kept"))
	noErr(t, os.WriteFile(dotgit, []byte("gitdir: "+copied+"\n"), 0o600))
	_, lerr := Changes(ctx, f.e, "t1", "", "")
	_, derr := ChangedFileDiff(ctx, f.e, "t1", tk.UUID, sha, "gone.txt")
	for name, err := range map[string]error{"the list": lerr, "a diff": derr} {
		if !errors.As(err, new(*refusal.Refusal)) {
			t.Errorf("%s through a redirected primary: %v, want a refusal", name, err)
		}
	}
	noErr(t, os.Remove(dotgit))
	noErr(t, os.Rename(dotgit+".kept", dotgit))
	diff("gone.txt")

	for _, c := range []struct{ name, path, uuid, sha, refused string }{
		{"a pathspec that matches listed files", "*", tk.UUID, sha, "not a changed file"},
		{"a parent path", "../new name.txt", tk.UUID, sha, "not a changed file"},
		{"a rename's old name", "old name.txt", tk.UUID, sha, "not a changed file"},
		{"an uncommitted file", "dirty.txt", tk.UUID, sha, "not a changed file"},
		{"the base as a hand-in", "gone.txt", tk.UUID, tk.BaseSha, "is not a hand-in"},
	} {
		_, err := ChangedFileDiff(ctx, f.e, "t1", c.uuid, c.sha, c.path)
		var r *refusal.Refusal
		if !errors.As(err, &r) || !strings.Contains(err.Error(), c.refused) {
			t.Errorf("%s: %v, want a refusal with %q", c.name, err, c.refused)
		}
	}
	if _, err := ChangedFileDiff(ctx, f.e, "t1", NewUUID(), sha, "gone.txt"); err == nil {
		t.Error("another run's uuid opened the diff")
	}
}

// TestHandInCards gives the hand-in seat its hand-ins and every verdict, a reader its own, with
// keys redacted.
func TestHandInCards(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	sha := f.work(tk)
	noErr(t, tk.TakeHandin(f.e, sha))
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundOpen}))
	readers := tk.Readers(1)
	if len(readers) == 0 {
		t.Fatal("the fixture layout has no reader")
	}
	d := tk.SeatDir(readers[0])
	noErr(t, os.MkdirAll(filepath.Dir(d.Verdict()), 0o700))
	noErr(t, d.WriteMark(taskdir.Absent("saw token=abc123def456")))
	// Linux can stamp the verdict's file up to a tick before the hand-in's recorded time.
	events, err := tk.Dir().ReadEvents(0)
	noErr(t, err)
	i := slices.IndexFunc(events, func(ev taskdir.Event) bool { return ev.Kind == taskdir.EventHandinUnreviewed })
	if i < 0 {
		t.Fatalf("no hand-in event: %+v", events)
	}
	at := events[i].Time.Add(time.Second)
	noErr(t, os.Chtimes(d.Verdict(), at, at))
	writer, err := HandInCards(f.e, "t1", tk.UUID, tk.HandinSeat())
	noErr(t, err)
	reader, err := HandInCards(f.e, "t1", tk.UUID, readers[0])
	noErr(t, err)
	if len(writer) != 2 || writer[0].Type != "handin" || writer[0].Sha != sha || writer[0].At.IsZero() ||
		writer[1].Type != "verdict" || writer[1].Round != 1 || writer[1].Seat != readers[0] {
		t.Errorf("hand-in seat: %+v", writer)
	}
	if len(reader) != 1 || strings.Contains(reader[0].Summary, "abc123") || !strings.Contains(reader[0].Summary, "[redacted]") {
		t.Errorf("reader: %+v", reader)
	}

	// A round 2 reader whose directory is a link, out of the task or to another seat, gives no
	// card and leaves the others.
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 2, Sha: sha, Outcome: taskdir.RoundOpen}))
	linked := string(tk.SeatDir(tk.Readers(2)[0]))
	outside := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(outside, filepath.Base(d.Verdict())), []byte("PASS q9\n"), 0o600))
	for name, target := range map[string]string{"out of the task": outside, "to another seat": string(d)} {
		noErr(t, os.RemoveAll(linked))
		if target != outside {
			target, err = filepath.Rel(filepath.Dir(linked), target)
			noErr(t, err)
		}
		noErr(t, os.Symlink(target, linked))
		cards, err := HandInCards(f.e, "t1", tk.UUID, tk.HandinSeat())
		noErr(t, err)
		if len(cards) != 2 || cards[1].Seat != readers[0] {
			t.Errorf("a reader directory linked %s: %+v", name, cards)
		}
	}

	// What a run's lead reads of the step: the writer's text without what only its lead keeps,
	// the failing reader's, and the files, each without controls or keys.
	w := tk.SeatDir(tk.HandinSeat())
	noErr(t, tk.Dir().Mkdir(w.AnsweredHandin()))
	noErr(t, tk.Dir().Mkdir(w.Files()))
	noErr(t, tk.Dir().WriteYAML(filepath.Join(w.AnsweredHandin(), "h1"), taskdir.Answer{Handin: taskdir.Handin{Sha: sha}, Result: "ok"}))
	noErr(t, tk.Dir().WriteFile(w.Body("h1"), []byte("built \x1b[31mit\x1b[0m token=abc123def456\n## Remember\nprivate note\n"), 0o600))
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 3, Sha: sha, Outcome: taskdir.RoundOpen}, taskdir.Round{N: 3, Sha: sha, Outcome: taskdir.RoundFail}))
	rd := tk.SeatDir(tk.Readers(3)[0])
	noErr(t, tk.Dir().Mkdir(rd.Files()))
	noErr(t, rd.WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q"}))
	noErr(t, tk.Dir().WriteFile(rd.Body("q"), []byte("a.go:1 leaks password=hunter2hunter2\x07"), 0o600))
	rec, err := StepRecordsOf(context.Background(), f.e, "t1", tk.UUID)
	noErr(t, err)
	if all := rec.Summary + strings.Join(rec.Reasons, ""); rec.Sha != sha || !strings.Contains(rec.Summary, "built it") || len(rec.Reasons) != 1 || !strings.Contains(rec.Reasons[0], "a.go:1") ||
		strings.ContainsAny(all, "\x1b\x07") || strings.Contains(all, "abc123") || strings.Contains(all, "hunter2") || strings.Contains(all, "private note") || rec.Files == 0 || len(rec.Paths) != rec.Files {
		t.Errorf("step records: %+v", rec)
	}
	// A newer hand-in no round judged yet shows none of the older one's reasons or text.
	s, err := tk.seat(tk.HandinSeat())
	noErr(t, err)
	git(t, s.Tree.Path, "commit", "-q", "--allow-empty", "-m", "more")
	next := git(t, s.Tree.Path, "rev-parse", "HEAD")
	noErr(t, tk.TakeHandin(f.e, next))
	rec, err = StepRecordsOf(context.Background(), f.e, "t1", tk.UUID)
	noErr(t, err)
	if rec.Sha != next || next == sha || len(rec.Reasons) != 0 || rec.Summary != "" {
		t.Errorf("step records of a newer hand-in: %+v", rec)
	}
	// More answered hand-ins than are read for the text: the report says so and goes on.
	for i := range handInsRead {
		noErr(t, tk.Dir().WriteFile(filepath.Join(w.AnsweredHandin(), fmt.Sprintf("x%d", i)), nil, 0o600))
	}
	rec, err = StepRecordsOf(context.Background(), f.e, "t1", tk.UUID)
	noErr(t, err)
	if rec.Sha != next || !slices.ContainsFunc(rec.Partial, func(p string) bool { return strings.Contains(p, "hand-ins, over the") }) {
		t.Errorf("step records past the hand-ins read: %+v", rec)
	}
}
