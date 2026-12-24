package task

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// The kinds of text Search reads. A kind is the record a text is in, not who first wrote it: a
// headless reply handed in is a hand-in or review. SearchConversation is what an agent said or
// showed: transcripts, a headless run's output, saved screens and last replies, the headless
// exit notice, and in any record what follows the first ScreenFrame.
const (
	SearchBrief        = "brief"
	SearchMail         = "mail"
	SearchHandin       = "handin"
	SearchReview       = "review"
	SearchCheck        = "check"
	SearchJournal      = "journal"
	SearchConversation = "conversation"
)

// SearchKinds are every kind a search takes.
var SearchKinds = []string{SearchBrief, SearchMail, SearchHandin, SearchReview, SearchCheck, SearchJournal, SearchConversation}

const (
	// SearchLimit is the hits of a page that asks for none, SearchMax the most it holds.
	SearchLimit = 50
	SearchMax   = 200
	// SearchQueryMin and SearchQueryMax bound a query, in bytes.
	SearchQueryMin = 2
	SearchQueryMax = 200
	// SearchCursorMax is the most bytes of a search cursor.
	SearchCursorMax = 4 << 10
	searchExcerpt   = 320
	searchLead      = 80
	nameBytes       = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"
)

// searchBounds are the most runs and bytes one page reads, and the most bytes of one file and
// entries of one dir.
type searchBounds struct {
	runs, bytes, file, entries int
}

var pageBounds = searchBounds{runs: 500, bytes: 32 << 20, file: 1 << 20, entries: 10_000}

// SearchQuery is what to search for and where. Conversations adds the SearchConversation kind,
// which no search holds without it.
type SearchQuery struct {
	Text, Project, Task string
	Kinds               []string
	Conversations       bool
	Limit               int
	// After is a page's Next, "" for the first page.
	After string
}

// SearchHit is one line that holds the query. Seat is whose text it is, "" for the task's own and
// "munsu" for its notices, and At is zero where no time is known. Excerpt is cut around the match, stripped of escapes and
// redacted; it is still untrusted text.
type SearchHit struct {
	Task    string    `json:"task"`
	UUID    string    `json:"uuid"`
	Project string    `json:"project"`
	Live    bool      `json:"live"`
	Kind    string    `json:"kind"`
	Seat    string    `json:"seat,omitempty"`
	At      time.Time `json:"at,omitzero"`
	Excerpt string    `json:"excerpt"`
}

// SearchPage is one page of hits: live runs by id, then stopped runs newest first. Next reads
// on, "" when the walk is over. Notes say what the page did not read.
type SearchPage struct {
	Hits  []SearchHit `json:"hits"`
	Next  string      `json:"next,omitempty"`
	Notes []string    `json:"notes,omitempty"`
}

// ErrSearchCursor is a cursor munsu did not give for this query and these filters.
var ErrSearchCursor = &refusal.Refusal{Why: "the cursor is not one munsu gave for this query and these filters", Step: "search again without it"}

// The stages a run is read in. A file a later step moves, as a hand-in from rw/done through
// handin/ into files/, moves to a later stage, so a paged walk reads it again rather than never.
const (
	stageBrief = iota
	stageDone
	stageHandin
	stageBody
	stageMail
	stageReview
	stageCheck
	stageJournal
	stageConversation
	stages
)

// searchCursor is where a walk stands. Phase is "live", walking live runs by id, or "done",
// walking tasks/.done from its newest record. Last is the last run of the phase read whole.
// Run, when set, is a run read in part, with its uuid and the stage, item and byte position to
// go on from.
type searchCursor struct {
	Key   string `json:"q"`
	Phase string `json:"p"`
	Last  string `json:"l,omitempty"`
	Run   string `json:"r,omitempty"`
	UUID  string `json:"u,omitempty"`
	Stage int    `json:"s,omitempty"`
	Item  string `json:"i,omitempty"`
	Pos   int64  `json:"o,omitempty"`
}

const (
	phaseLive = "live"
	phaseDone = "done"
)

func (c searchCursor) String() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseSearchCursor(s, key string) (searchCursor, error) {
	var c searchCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(s) > SearchCursorMax || json.Unmarshal(b, &c) != nil || c.Key != key || c.Pos < 0 || c.Stage < 0 || c.Stage >= stages {
		return c, ErrSearchCursor
	}
	run := func(name string) bool {
		if c.Phase == phaseLive {
			return ValidateID(name) == nil
		}
		_, _, ok := doneName(name)
		return ok
	}
	if c.Phase != phaseLive && c.Phase != phaseDone || c.Last != "" && !run(c.Last) || c.Run != "" && (!run(c.Run) || !uuidRE.MatchString(c.UUID)) {
		return c, ErrSearchCursor
	}
	return c, nil
}

func (q SearchQuery) check() error {
	switch {
	case len(q.Text) < SearchQueryMin || len(q.Text) > SearchQueryMax || !utf8.ValidString(q.Text) || strings.ContainsFunc(q.Text, unicode.IsControl):
		return &refusal.Refusal{Why: fmt.Sprintf("a search takes text of %d to %d bytes with no control characters", SearchQueryMin, SearchQueryMax), Step: "search for one word or phrase of one line"}
	case q.Task != "" && ValidateID(q.Task) != nil:
		return &refusal.Refusal{Why: fmt.Sprintf("task %q is not a task id", q.Task), Step: "name one of the ids munsu ls shows"}
	case len(q.Project) > 100:
		return &refusal.Refusal{Why: "project takes a name of at most 100 bytes", Step: "name a project of config.yaml"}
	}
	for _, k := range q.Kinds {
		if !slices.Contains(SearchKinds, k) {
			return &refusal.Refusal{Why: fmt.Sprintf("kind %q is not a search kind", k), Step: "use " + strings.Join(SearchKinds, ", ")}
		}
		if k == SearchConversation && !q.Conversations {
			return &refusal.Refusal{Why: "kind conversation is searched only when conversations are asked for", Step: "add --conversations to munsu search"}
		}
	}
	return nil
}

// key names the query and its filters in a cursor.
func (q SearchQuery) key() string {
	s := sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q %v", q.Text, q.Project, q.Task, slices.Compact(slices.Sorted(slices.Values(q.Kinds))), q.Conversations))
	return hex.EncodeToString(s[:8])
}

func (q SearchQuery) wants(kind string) bool {
	if kind == SearchConversation && !q.Conversations {
		return false
	}
	return len(q.Kinds) == 0 || slices.Contains(q.Kinds, kind)
}

// Search finds q.Text, case aside and within one line, in the records of the live and stopped
// tasks. It writes nothing and takes no lock. A line matches only as redact leaves it, so a
// search tells nothing of a value redact hides.
//
// A paged walk may show a text twice but loses none: a run that was there when the first page
// was read, and is still kept and listed, is read by the time the walk ends.
func Search(ctx context.Context, e Env, q SearchQuery) (SearchPage, error) {
	return search(ctx, e, q, pageBounds)
}

type searcher struct {
	ctx    context.Context
	q      SearchQuery
	bounds searchBounds
	limit  int
	fq     string
	// prefilter is set when no match can come from redact's own text, so a line without the
	// query before redaction has none after it.
	prefilter bool
	page      SearchPage
	runs      int
	bytes     int
	items     int
	seen      map[string]bool
	notes     map[string]bool
}

const maxNotes = 12

func (s *searcher) note(format string, a ...any) {
	n := fmt.Sprintf(format, a...)
	if s.notes[n] {
		return
	}
	s.notes[n] = true
	switch {
	case len(s.page.Notes) < maxNotes:
		s.page.Notes = append(s.page.Notes, n)
	case len(s.page.Notes) == maxNotes:
		s.page.Notes = append(s.page.Notes, "and more texts were cut or skipped")
	}
}

// fold is r as matching reads it: letters that differ only in case fold to one rune.
func fold(r rune) rune { return unicode.ToLower(unicode.ToUpper(r)) }

func search(ctx context.Context, e Env, q SearchQuery, b searchBounds) (SearchPage, error) {
	if err := q.check(); err != nil {
		return SearchPage{}, err
	}
	s := &searcher{ctx: ctx, q: q, bounds: b, limit: q.Limit, fq: strings.Map(fold, q.Text), seen: map[string]bool{}, notes: map[string]bool{},
		page: SearchPage{Hits: []SearchHit{}}}
	if s.limit <= 0 {
		s.limit = SearchLimit
	}
	s.limit = min(s.limit, SearchMax)
	s.prefilter = !strings.ContainsAny(s.fq, "[]") && !strings.Contains("[redacted]", s.fq)
	if err := ctx.Err(); err != nil {
		return SearchPage{}, err
	}
	cur := searchCursor{Key: q.key(), Phase: phaseLive}
	if q.After != "" {
		var err error
		if cur, err = parseSearchCursor(q.After, cur.Key); err != nil {
			return SearchPage{}, err
		}
	}
	if q.Conversations && q.wants(SearchConversation) {
		s.note("conversations: a herdr or Rex seat keeps no transcript, a headless seat keeps its last run only, and a long file is read at its newest end")
	}
	if cur.Phase == phaseLive {
		done, err := s.live(e, &cur)
		if err != nil || !done {
			return s.end(cur, err)
		}
		cur = searchCursor{Key: cur.Key, Phase: phaseDone}
	}
	done, err := s.done(e, &cur)
	if err != nil || !done {
		return s.end(cur, err)
	}
	return s.page, nil
}

func (s *searcher) end(cur searchCursor, err error) (SearchPage, error) {
	if err != nil {
		return SearchPage{}, err
	}
	s.page.Next = cur.String()
	return s.page, nil
}

// live walks the live runs from cur on, by id; done is false when a bound ended the page, with
// cur where it goes on. A run read in part is where it goes on: one that appears before it
// started after the walk passed there.
func (s *searcher) live(e Env, cur *searchCursor) (done bool, err error) {
	ents, err := os.ReadDir(e.Home.Tasks())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	for _, d := range ents {
		id := d.Name()
		if id <= cur.Last || id < cur.Run || s.q.Task != "" && id != s.q.Task || ValidateID(id) != nil || !IsTask(e.Home, id) {
			continue
		}
		done, err := s.run(cur, taskdir.Dir(e.Home.Tasks(id)), id, id, true)
		if err != nil || !done {
			return false, err
		}
	}
	return true, nil
}

// done walks the stopped records from cur on, newest first. A record newer than where it stands
// stopped after the walk passed there, so it was read while live or started after the search.
func (s *searcher) done(e Env, cur *searchCursor) (bool, error) {
	// from is the record the walk stands at: still to read when cur.Run names it, else read.
	from := cmp.Or(cur.Run, cur.Last)
	_, sec, _ := doneName(from)
	at, inclusive := time.Unix(sec, 0).UTC(), cur.Run != ""
	recs, err := doneNewest(e, func(r doneEntry) bool {
		if s.q.Task != "" && r.id != s.q.Task {
			return false
		}
		return from == "" || r.at.Before(at) || r.at.Equal(at) && (r.name < from || inclusive && r.name == from)
	})
	if err != nil {
		s.note("the stopped tasks cannot be read, so none is searched: %s", esc.OneLine(err.Error()))
		return true, nil
	}
	for r := range recs {
		done, err := s.run(cur, taskdir.Dir(e.Home.Done(r.name)), r.name, r.id, false)
		if err != nil || !done {
			return false, err
		}
	}
	return true, nil
}

// searchRun is one run being read: its record's root and what its hits carry.
type searchRun struct {
	s    *searcher
	rt   *os.Root
	name string
	hit  SearchHit
	// dirs are the dirs below the record looked up so far, each a root at a real dir or why it
	// is none, so a path is walked once however many files are read in it.
	dirs map[string]searchDir
}

type searchDir struct {
	rt  *os.Root
	err error
}

// run reads the run in dir, named name in the cursor. done is false when a bound ended the page
// with cur where it goes on; otherwise cur is past it.
func (s *searcher) run(cur *searchCursor, dir taskdir.Dir, name, id string, live bool) (done bool, err error) {
	if err := s.ctx.Err(); err != nil {
		return false, err
	}
	resume := cur.Run == name
	if s.runs >= s.bounds.runs {
		return false, nil
	}
	s.runs++
	s.bytes += 1 << 10
	past := func() (bool, error) {
		*cur = searchCursor{Key: cur.Key, Phase: cur.Phase, Last: name}
		return true, nil
	}
	rt, err := dir.Root()
	if errors.Is(err, fs.ErrNotExist) {
		return past()
	}
	if err != nil {
		s.note("%s cannot be read, so it is left out", esc.Line(name))
		return past()
	}
	r := &searchRun{s: s, rt: rt, name: name, dirs: map[string]searchDir{}}
	defer r.close()
	data, _, _, ok := r.read("task.yaml", false)
	var t Task
	if !ok || store.DecodeYAML(data, &t) != nil || t.ID != id || !uuidRE.MatchString(t.UUID) {
		if _, lerr := rt.Lstat("task.yaml"); lerr == nil {
			s.note("%s has no readable task.yaml, so it is left out", esc.Line(name))
		}
		return past()
	}
	// A run that stopped between its live read and the archive walk is read once a page. One
	// that another run replaced is read whole by that walk.
	if s.seen[t.UUID] || s.q.Project != "" && t.Project != s.q.Project || resume && cur.UUID != t.UUID {
		return past()
	}
	s.seen[t.UUID] = true
	r.hit = SearchHit{Task: id, UUID: t.UUID, Project: t.Project, Live: live}
	from := searchCursor{}
	if resume {
		from = *cur
	}
	seats := r.seats()
	for stage := from.Stage; stage < stages; stage++ {
		for _, it := range r.stage(stage, seats) {
			if stage == from.Stage && it.key < from.Item {
				continue
			}
			pos := int64(0)
			if stage == from.Stage && it.key == from.Item {
				pos = from.Pos
			}
			at := searchCursor{Key: cur.Key, Phase: cur.Phase, Last: cur.Last, Run: name, UUID: t.UUID, Stage: stage, Item: it.key, Pos: pos}
			if err := s.ctx.Err(); err != nil {
				return false, err
			}
			if s.items > 0 && s.bytes >= s.bounds.bytes || len(s.page.Hits) >= s.limit {
				*cur = at
				return false, nil
			}
			s.items++
			s.bytes += 1 << 10
			for _, l := range it.read() {
				if l.pos < pos || !s.q.wants(l.kind) {
					continue
				}
				excerpt, ok := s.match(l.text)
				if !ok {
					continue
				}
				if len(s.page.Hits) >= s.limit {
					at.Pos = l.pos
					*cur = at
					return false, nil
				}
				h := r.hit
				h.Kind, h.Seat, h.At, h.Excerpt = l.kind, cmp.Or(l.seat, it.seat), l.at, excerpt
				s.page.Hits = append(s.page.Hits, h)
			}
		}
	}
	return past()
}

// match is the excerpt of line when, stripped and redacted, it holds the query.
func (s *searcher) match(raw string) (string, bool) {
	// A CR parts a terminal's redraws; stripped, it would glue one to the next, hiding the
	// start of a key from redact.
	line := esc.Strip(strings.ReplaceAll(raw, "\r", " "))
	if s.prefilter && !strings.Contains(strings.Map(fold, line), s.fq) {
		return "", false
	}
	line = redact(line)
	f := strings.Map(fold, line)
	i := strings.Index(f, s.fq)
	if i < 0 {
		return "", false
	}
	// fold maps rune for rune, so the match starts at the same rune of line.
	at := 0
	for range utf8.RuneCountInString(f[:i]) {
		_, n := utf8.DecodeRuneInString(line[at:])
		at += n
	}
	start := max(0, at-searchLead)
	for start < at && !utf8.RuneStart(line[start]) {
		start++
	}
	end := min(len(line), start+searchExcerpt)
	for end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	out := strings.TrimSpace(strings.ReplaceAll(line[start:end], "\t", " "))
	if start > 0 {
		out = "..." + out
	}
	if end < len(line) {
		out += "..."
	}
	return out, true
}

// searchOpenDirs is how many dirs of a run are held open before they are let go.
const searchOpenDirs = 64

func (r *searchRun) close() {
	r.forget()
	r.rt.Close()
}

func (r *searchRun) forget() {
	for _, d := range r.dirs {
		if d.rt != nil {
			d.rt.Close()
		}
	}
	clear(r.dirs)
}

// dir is a root at rel, a dir in the run's record, when it and each dir above it is a real dir,
// so no link leads a read elsewhere in the record.
func (r *searchRun) dir(rel string) (*os.Root, error) {
	if rel == "." {
		return r.rt, nil
	}
	if d, ok := r.dirs[rel]; ok {
		return d.rt, d.err
	}
	var d searchDir
	parent, err := r.dir(path.Dir(rel))
	if err == nil {
		d.rt, err = openSearchDir(parent, path.Base(rel))
	}
	d.err = err
	r.dirs[rel] = d
	return d.rt, d.err
}

// openSearchDir is a root at name in cur when a real dir is there. Ending the path in /. opens
// name as a dir, which a fifo fails rather than blocks, and the dir opened must then be the one
// name is, not one a link there leads to.
func openSearchDir(cur *os.Root, name string) (*os.Root, error) {
	next, err := cur.OpenRoot(name + "/.")
	if err != nil {
		return nil, err
	}
	fi, err := cur.Lstat(name)
	var st fs.FileInfo
	if err == nil {
		st, err = next.Stat(".")
	}
	if err == nil && !os.SameFile(fi, st) {
		err = fmt.Errorf("%s is not a dir", name)
	}
	if err != nil {
		next.Close()
		return nil, err
	}
	return next, nil
}

// in is the root of rel's dir and rel's name in it, for one use: the next call may close it.
func (r *searchRun) in(rel string) (*os.Root, string, error) {
	if len(r.dirs) > searchOpenDirs {
		r.forget()
	}
	d, err := r.dir(path.Dir(rel))
	return d, path.Base(rel), err
}

// open opens the regular file at rel in the run's record, never through a link or blocking.
func (r *searchRun) open(rel string) (*os.File, error) {
	d, base, err := r.in(rel)
	if err != nil {
		return nil, err
	}
	return store.OpenNoFollowAt(d, base, "")
}

func (r *searchRun) skip(rel, why string) {
	r.s.note("%s in %s %s, so it is left out", esc.Line(rel), esc.Line(r.name), why)
}

// read is the first bytes of rel, or with tail its last, at most the file bound: data, the
// offset of data in the file, and its mtime. A cut read holds whole lines only, so it shows no
// piece of a value that redaction hides in the whole line. ok is false for no file.
func (r *searchRun) read(rel string, tail bool) (data []byte, off int64, at time.Time, ok bool) {
	f, err := r.open(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, at, false
	}
	if err != nil {
		r.skip(rel, "is not a readable regular file")
		return nil, 0, at, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		r.skip(rel, "cannot be read")
		return nil, 0, at, false
	}
	size, most := fi.Size(), int64(r.s.bounds.file)
	if tail {
		off = max(0, size-most)
	}
	// One byte before a tail tells whether it starts a line. The read ends where the file did
	// at its stat, so one that grows meanwhile is not cut by the bound mid-line.
	start := max(0, off-1)
	data, err = io.ReadAll(io.NewSectionReader(f, start, min(size-start, off-start+most)))
	if err != nil {
		r.skip(rel, "cannot be read")
		return nil, 0, at, false
	}
	r.s.bytes += len(data)
	if start < off {
		i := strings.IndexByte(string(data), '\n')
		if i < 0 {
			i = len(data) - 1
		}
		data, off = data[i+1:], start+int64(i+1)
		r.s.note("%s in %s is read at its newest %d KiB only", esc.Line(rel), esc.Line(r.name), most>>10)
	}
	if !tail && size > most {
		data = data[:strings.LastIndexByte(string(data), '\n')+1]
		r.s.note("%s in %s is read at its first %d KiB only", esc.Line(rel), esc.Line(r.name), most>>10)
	}
	return data, off, fi.ModTime().UTC(), true
}

// whole is read for a file that only parses whole.
func (r *searchRun) whole(rel string, v any) (time.Time, bool) {
	f, err := r.open(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, false
	}
	if err != nil {
		r.skip(rel, "is not a readable regular file")
		return time.Time{}, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		r.skip(rel, "cannot be read")
		return time.Time{}, false
	}
	if fi.Size() > int64(r.s.bounds.file) {
		r.skip(rel, fmt.Sprintf("is over %d KiB", r.s.bounds.file>>10))
		return time.Time{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(r.s.bounds.file)))
	r.s.bytes += len(data)
	if err != nil || store.DecodeYAML(data, v) != nil {
		r.skip(rel, "does not parse")
		return time.Time{}, false
	}
	return fi.ModTime().UTC(), true
}

// list is the names in dir rel, sorted; none when it is missing.
func (r *searchRun) list(rel string) []string {
	var f *os.File
	d, base, err := r.in(rel + "/.")
	if err == nil {
		f, err = d.Open(base)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.skip(rel, "is not a readable dir")
		return nil
	}
	defer f.Close()
	names, err := f.Readdirnames(r.s.bounds.entries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		r.skip(rel, "cannot be listed")
	}
	if len(names) > r.s.bounds.entries {
		r.s.note("%s in %s holds over %d entries, so some are left out", esc.Line(rel), esc.Line(r.name), r.s.bounds.entries)
		names = names[:r.s.bounds.entries]
	}
	// munsu makes no other name, and a cursor holds one, so this also bounds a cursor.
	names = slices.DeleteFunc(names, func(n string) bool {
		if taskdir.IsTemp(n) {
			return true
		}
		if strings.TrimLeft(n, nameBytes) != "" {
			r.skip(rel+"/"+n, "has a name munsu does not make")
			return true
		}
		return false
	})
	slices.Sort(names)
	return names
}

func (r *searchRun) exists(rel string) bool {
	d, base, err := r.in(rel)
	if err == nil {
		_, err = d.Lstat(base)
	}
	return err == nil
}

func (r *searchRun) seats() []string {
	return slices.DeleteFunc(r.list("seats"), func(n string) bool {
		if _, ok := taskdir.ParseName(n); !ok && n != taskdir.Lead {
			return true
		}
		if _, _, err := r.in("seats/" + n + "/."); err != nil {
			r.skip("seats/"+n, "is not a readable dir")
			return true
		}
		return false
	})
}

// searchLine is one line of a text: its position in its file, body or composed text, its kind,
// when it is from, and for delivered mail the seat that sent it.
type searchLine struct {
	pos  int64
	text string
	kind string
	at   time.Time
	seat string
}

// searchItem is one text of a run: key orders it in its stage, seat is whose it is.
type searchItem struct {
	key, seat string
	read      func() []searchLine
}

// lines splits text from byte from on into lines of kind, those after its first ScreenFrame of
// SearchConversation. base is the position of text's first byte.
func lines(text string, from int, base int64, kind string, at time.Time) []searchLine {
	text = maskSpanning(text)
	frame := strings.Index(text, ScreenFrame)
	var out []searchLine
	for i := from; i < len(text); {
		end := strings.IndexByte(text[i:], '\n')
		if end < 0 {
			end = len(text) - i
		}
		k := kind
		if frame >= 0 && i > frame {
			k = SearchConversation
		}
		if end > 0 {
			out = append(out, searchLine{pos: base + int64(i), text: text[i : i+end], kind: k, at: at})
		}
		i += end + 1
	}
	return out
}

// handinKind is the kind of what seat hands in: a reader's is its verdict.
func handinKind(seat string) string {
	if n, _ := taskdir.ParseName(seat); n.Round > 0 {
		return SearchReview
	}
	return SearchHandin
}

// stage is the texts of one stage of the run, by key. A kind the search does not want is not
// read, unless conversations are wanted, which any text may hold.
func (r *searchRun) stage(stage int, seats []string) []searchItem {
	q := r.s.q
	conv := q.wants(SearchConversation)
	want := func(kind string) bool { return conv || q.wants(kind) }
	var out []searchItem
	add := func(key, seat string, read func() []searchLine) { out = append(out, searchItem{key, seat, read}) }
	switch stage {
	case stageBrief:
		if !want(SearchBrief) {
			break
		}
		add("", "", func() []searchLine {
			data, _, _, _ := r.read("brief.md", false)
			return lines(string(data), r.protocolLen(data), 0, SearchBrief, time.Time{})
		})
		for _, s := range seats {
			rel := "seats/" + s + "/brief.md"
			if !r.exists(rel) {
				continue
			}
			add(s, s, func() []searchLine {
				data, _, _, _ := r.read(rel, false)
				// A seat's brief starts with the task's, which its own item holds.
				from := r.protocolLen(data)
				if task, _, _, ok := r.read("brief.md", false); ok && strings.HasPrefix(string(data), string(task)) {
					from = len(task)
				}
				return lines(string(data), from, 0, SearchBrief, time.Time{})
			})
		}
	case stageDone:
		for _, s := range seats {
			rel, kind := "seats/"+s+"/rw/done", handinKind(s)
			if want(kind) && r.exists(rel) {
				add(s, s, func() []searchLine {
					var h taskdir.Handin
					at, _ := r.whole(rel, &h)
					return lines(h.Body, 0, 0, kind, at)
				})
			}
		}
	case stageHandin, stageBody:
		for _, s := range seats {
			kind, dir := handinKind(s), "seats/"+s+"/handin"
			if stage == stageBody {
				dir = "seats/" + s + "/files"
			}
			if !want(kind) {
				continue
			}
			for _, n := range r.list(dir) {
				rel := dir + "/" + n
				switch {
				case stage == stageBody:
					add(s+"/"+n, s, func() []searchLine {
						data, _, at, _ := r.read(rel, false)
						return lines(string(data), 0, 0, kind, at)
					})
				case taskdir.IsMail(n) && !r.exists("seats/"+s+"/files/"+n+".md"):
					add(s+"/"+n, s, func() []searchLine {
						var h taskdir.Answer
						at, _ := r.whole(rel, &h)
						return lines(h.Body, 0, 0, kind, at)
					})
				}
			}
		}
	case stageMail:
		if want(SearchMail) {
			out = r.mail(seats)
		}
	case stageReview:
		if !want(SearchReview) {
			break
		}
		for _, s := range seats {
			sd := "seats/" + s + "/"
			if r.exists(sd + "verdict") {
				add(s, s, func() []searchLine {
					data, _, at, _ := r.read(sd+"verdict", false)
					return lines(string(data), 0, 0, SearchReview, at)
				})
			}
			dismissal := func(rel string) func() []searchLine {
				return func() []searchLine {
					var x taskdir.Dismissal
					if _, ok := r.whole(rel, &x); !ok {
						return nil
					}
					return lines(strings.TrimSpace("dismissed "+x.Finding)+": "+x.Reason, 0, 0, SearchReview, x.At.UTC())
				}
			}
			if r.exists(sd + "dismissed") {
				add(s+"/dismissed", s, dismissal(sd+"dismissed"))
			}
			for _, n := range r.list(sd + "dismissals") {
				add(s+"/dismissals/"+n, s, dismissal(sd+"dismissals/"+n))
			}
		}
	case stageCheck:
		if !want(SearchCheck) {
			break
		}
		for _, n := range r.list("checks") {
			add(n, "", func() []searchLine { return r.checks("checks/" + n) })
		}
	case stageJournal:
		if q.wants(SearchJournal) && r.exists("events.jsonl") {
			add("", "", r.journal)
		}
	case stageConversation:
		if !conv {
			break
		}
		for _, s := range seats {
			for _, n := range []string{"headless.err", "headless.out", "last.txt", "screen.txt", "transcript"} {
				rel := "seats/" + s + "/" + n
				if !r.exists(rel) {
					continue
				}
				add(s+"/"+n, s, func() []searchLine {
					data, off, _, _ := r.read(rel, true)
					from := 0
					// TrimDiag's cut leaves a piece of a line under its note.
					if n == "headless.err" && strings.HasPrefix(string(data), "[munsu cut the first ") {
						for range 2 {
							if i := strings.IndexByte(string(data[from:]), '\n'); i >= 0 {
								from += i + 1
							} else {
								from = len(data)
							}
						}
					}
					out := lines(string(data), from, off, SearchConversation, time.Time{})
					// headless.out is JSON, whose escapes would hide a key or its label from redact.
					if n == "headless.out" {
						for i := range out {
							out[i].text = unescape.Replace(out[i].text)
						}
					}
					return out
				})
			}
		}
	}
	slices.SortFunc(out, func(a, b searchItem) int { return strings.Compare(a.key, b.key) })
	return out
}

var unescape = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\n`, " ", `\r`, " ", `\t`, " ")

// protocolLen is the length of munsu's seat protocol at the start of a brief, which is munsu's
// text in every task and is not searched.
func (r *searchRun) protocolLen(brief []byte) int {
	if strings.HasPrefix(string(brief), protocol) {
		return len(protocol)
	}
	return 0
}

// mail is each message of the run once: sent mail by its file name, which every dir it moves or
// is linked through keeps, and a notice by its inbox and key. The dirs are listed in the order a
// message moves, so one that moves meanwhile is listed where it went.
func (r *searchRun) mail(seats []string) []searchItem {
	type box struct{ dir, seat string }
	var boxes []box
	each := func(dirs ...string) {
		for _, s := range seats {
			for _, d := range dirs {
				boxes = append(boxes, box{"seats/" + s + "/" + d, s})
			}
		}
	}
	each("rw/outbox", "outbox", "held", "released")
	queues := len(boxes)
	each("inbox")
	type found struct {
		name string
		box  int
	}
	msgs := map[string]found{}
	for i, b := range boxes {
		for _, n := range r.list(b.dir) {
			switch {
			case taskdir.IsMail(n):
				msgs[n] = found{n, i}
			case taskdir.IsNotice(n) && i >= queues:
				msgs[n+"/"+b.seat] = found{n, i}
			}
		}
	}
	var items []searchItem
	for key, m := range msgs {
		it := searchItem{key: key}
		if m.box < queues {
			it.seat = boxes[m.box].seat
		}
		it.read = func() []searchLine {
			// A message that moved since the listing is in a later box.
			for i, b := range boxes[m.box:] {
				rel := b.dir + "/" + m.name
				if !r.exists(rel) {
					continue
				}
				data, _, at, ok := r.read(rel, false)
				if !ok {
					return nil
				}
				out := r.message(m.name, string(data), at)
				if m.box+i >= queues {
					// A delivered message's header names its sender.
					head, _, _ := taskdir.ParseHead(string(data))
					from := strings.TrimPrefix(esc.OneLine(head.From()), r.hit.Task+"/")
					for j := range out {
						out[j].seat = from
					}
				}
				return out
			}
			return nil
		}
		items = append(items, it)
	}
	return items
}

// message is the lines of a message's body. The headless exit notice is conversation whole:
// the reason it gives can quote the agent's output. A notice of an exit that does not start as
// a pane seat's does is taken as that one.
func (r *searchRun) message(name, data string, at time.Time) []searchLine {
	from := 0
	if i := strings.Index(data, "\n\n"); i >= 0 {
		from = i + 2
	}
	kind := SearchMail
	if k, ok := ParseNoticeKey(name); ok && !taskdir.IsMail(name) && k.Kind == NoticeExit {
		if body := data[from:]; !strings.HasPrefix(body, "seat ") && !strings.HasPrefix(body, "the pane of seat ") {
			kind = SearchConversation
		}
	}
	// Positions are counted from the body, as the watcher rewrites a header it stamps.
	return lines(data, from, int64(-from), kind, at)
}

// checks is the lines of a required-check record: each check's name, command and output. A
// line beside the note of output that was cut holds a piece of a line, so it is left out.
func (r *searchRun) checks(rel string) []searchLine {
	var rec taskdir.CheckRecord
	if _, ok := r.whole(rel, &rec); !ok {
		return nil
	}
	var out []searchLine
	base := int64(0)
	for _, c := range rec.Results {
		output := strings.Split(c.Output, "\n")
		for i := range output {
			if strings.HasPrefix(output[i], "... omitting ") {
				for j := max(0, i-1); j < min(len(output), i+2); j++ {
					output[j] = ""
				}
			}
		}
		text := c.Name + ": " + strings.Join(c.Command, " ") + "\n" + strings.Join(output, "\n")
		out = append(out, lines(text, 0, base, SearchCheck, c.At.UTC())...)
		base += int64(len(text)) + 1
	}
	return out
}

// journal is one line per event of the journal's newest part: its kind, seat and detail.
func (r *searchRun) journal() []searchLine {
	data, off, _, _ := r.read("events.jsonl", true)
	var out []searchLine
	for _, l := range lines(string(data), 0, off, SearchJournal, time.Time{}) {
		var ev taskdir.Event
		if json.Unmarshal([]byte(l.text), &ev) != nil || ev.Seq <= 0 {
			continue
		}
		l.text = esc.OneLine(ev.Kind + " " + ev.Seat + " " + ev.Detail)
		l.at = ev.Time.UTC()
		out = append(out, l)
	}
	return out
}
