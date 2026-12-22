package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// tailLines is how many of a check's last recorded output lines the hand-in page shows.
const tailLines = 40

// diffLine is one line of a diff and its kind: add, del, hunk, meta or "" for context.
type diffLine struct{ Kind, Text string }

// diffFile is one file's part of a patch: its path as the new tree names it (the old one for a
// deletion), how git changed it, its added and deleted line counts and its lines.
type diffFile struct {
	Path, Change string
	Add, Del     int
	Lines        []diffLine
}

// Anchor is the file's element id, which the hand-in page's file list links to.
func (f diffFile) Anchor() string { return domID("file", f.Path) }

type checkRow struct {
	Name, Command, Tail, TailNote string
	OK                            bool
	Exit                          int
}

// handinView is one hand-in page.
type handinView struct {
	Evidence task.EvidenceReport
	// Back is the task page of the hand-in's run.
	ID, Back, Base, Sha, Cut string
	Live, HandedIn           bool
	Rounds                   []roundRow
	Stat                     []string
	Files                    []diffFile
	// Checks is nil when no checks record is there; ChecksNote is why it does not bind this run
	// or cannot be read.
	Checks     *checksView
	ChecksNote string
}

type checksView struct {
	Passed bool
	At     string
	Rows   []checkRow
}

// handin is the change of hand-in {sha} of task {id} from the task's base, and its
// required-checks record, as task.HandIn reads them.
func (s *server) handin(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskID(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha")
	title, back := "Hand-in of "+id, "/tasks/"+id
	if !taskdir.ValidSHA(sha) {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a hand-in is named by its full 40-hex commit sha", "open a hand-in from the task page"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	h, err := task.HandIn(r.Context(), e, id, r.URL.Query().Get("uuid"), sha)
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	v := handinView{Evidence: h.Evidence, ID: h.ID, Back: pinned("/tasks/"+url.PathEscape(h.ID), r.URL.Query().Get("uuid")), Base: h.Base, Sha: h.Sha, Cut: h.Cut, Live: h.Live, HandedIn: h.HandedIn}
	for _, rd := range h.Rounds {
		v.Rounds = append(v.Rounds, roundRow{N: rd.N, Sha: rd.Sha, Outcome: string(rd.Outcome), Tone: outcomeTone(rd.Outcome)})
	}
	v.Stat, v.Files = splitDiff(h.Diff)
	switch c := h.Checks; {
	case h.ChecksUnreadable != "":
		v.ChecksNote = "the checks record cannot be read: " + h.ChecksUnreadable
	case c != nil:
		v.Checks = &checksView{Passed: c.Passed, At: c.At.UTC().Format("2006-01-02 15:04:05 UTC")}
		if c.UUID != h.UUID || c.Sha != h.Sha {
			v.ChecksNote = "this record was written for another run or sha (uuid " + c.UUID + ", sha " + c.Sha + "), so the review gate does not count it"
		}
		for _, res := range c.Results {
			row := checkRow{Name: res.Name, OK: res.OK, Exit: res.ExitCode}
			args := make([]string, len(res.Command))
			for i, a := range res.Command {
				args[i] = task.ShellArg(a)
			}
			row.Command = strings.Join(args, " ")
			row.Tail, row.TailNote = tail(res.Output, tailLines)
			v.Checks.Rows = append(v.Checks.Rows, row)
		}
	}
	s.render(w, r, http.StatusOK, handinPage(v))
}

// splitDiff splits git diff --patch-with-stat output into its stat lines and its patch, file by
// file.
func splitDiff(diff string) ([]string, []diffFile) {
	stat, patch := diff, ""
	if strings.HasPrefix(diff, "diff --git ") {
		stat, patch = "", diff
	} else if i := strings.Index(diff, "\ndiff --git "); i >= 0 {
		stat, patch = diff[:i], diff[i+1:]
	}
	var st []string
	for _, l := range strings.Split(strings.Trim(stat, "\n"), "\n") {
		if strings.TrimSpace(l) != "" && l != "---" {
			st = append(st, l)
		}
	}
	var out []diffFile
	meta := false
	for _, l := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if patch == "" {
			break
		}
		if h, ok := strings.CutPrefix(l, "diff --git "); ok || len(out) == 0 {
			out = append(out, diffFile{Path: headerPath(h), Change: "modified"})
		}
		f := &out[len(out)-1]
		k := ""
		switch {
		case strings.HasPrefix(l, "diff --git "):
			k, meta = "meta", true
		case strings.HasPrefix(l, "@@"):
			k, meta = "hunk", false
		case meta:
			k = "meta"
			fileMeta(f, l)
		case strings.HasPrefix(l, "+"):
			k = "add"
			f.Add++
		case strings.HasPrefix(l, "-"):
			k = "del"
			f.Del++
		}
		f.Lines = append(f.Lines, diffLine{k, l})
	}
	return st, out
}

// headerPath is the path of a diff --git header's rest, "a/P b/P" for a file whose name did not
// change; a rename's or a quoted name's header is the whole rest until its meta lines name it.
func headerPath(rest string) string {
	if n := len(rest); n%2 == 1 {
		half := (n - 1) / 2
		if a, b := rest[:half], rest[half+1:]; strings.HasPrefix(a, "a/") && strings.HasPrefix(b, "b/") && a[2:] == b[2:] {
			return a[2:]
		}
	}
	return rest
}

// fileMeta reads one meta line of f's header: how git changed it, and its path from the
// ---/+++ or rename lines.
func fileMeta(f *diffFile, l string) {
	switch {
	case strings.HasPrefix(l, "new file mode"):
		f.Change = "added"
	case strings.HasPrefix(l, "deleted file mode"):
		f.Change = "deleted"
	case strings.HasPrefix(l, "rename to "):
		f.Change, f.Path = "renamed", strings.TrimPrefix(l, "rename to ")
	case strings.HasPrefix(l, "Binary files "):
		f.Change += ", binary"
	case strings.HasPrefix(l, "+++ b/"):
		f.Path = strings.TrimPrefix(l, "+++ b/")
	case strings.HasPrefix(l, "--- a/") && f.Change == "deleted":
		f.Path = strings.TrimPrefix(l, "--- a/")
	}
}

// tail is the last n lines of out, and a note naming how many it leaves out.
func tail(out string, n int) (string, string) {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n"), ""
	}
	return strings.Join(lines[len(lines)-n:], "\n"), "last " + strconv.Itoa(n) + " of " + strconv.Itoa(len(lines)) + " recorded lines"
}
