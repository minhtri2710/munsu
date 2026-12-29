package task

import (
	"cmp"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Activity reads the journals of many runs at once. A run is a task id's one start, named by its
// uuid; its events are ordered by their seq alone. Activity merges runs newest first by time,
// ties broken by uuid then seq, for reading: across runs that order is not causal.
const (
	// ActivityMax is the most events one page holds.
	ActivityMax = 200
	// activityWindow is the most journal events one page reads of each run.
	activityWindow = 500
	// activityRuns is the most runs one read covers.
	activityRuns = 64
	// activityStopped is how many of the newest stopped runs a read covers besides the live ones;
	// a task filter covers that many of its own.
	activityStopped = 20
	// activityLinger is how long after its stop a run stays in a cursor, for the task.stopped
	// event a stop appends just after it moves the run into its record.
	activityLinger = 10 * time.Second
	activityQ      = 200
)

// ActivityFilter is what an activity read keeps: events of a project, of a task id, of kinds, and
// whose task, seat, exchange, kind or detail holds Q, case aside.
type ActivityFilter struct {
	Project, Task, Q string
	Kinds            []string
}

// ParseActivity is the filter of query q: project, task, kind (repeated or comma-separated) and
// q; a value no filter can take is a refusal naming it.
func ParseActivity(q url.Values) (ActivityFilter, error) {
	f := ActivityFilter{Project: q.Get("project"), Task: q.Get("task"), Q: strings.TrimSpace(q.Get("q"))}
	for _, k := range q["kind"] {
		for _, k := range strings.Split(k, ",") {
			if k = strings.TrimSpace(k); k != "" && !slices.Contains(f.Kinds, k) {
				f.Kinds = append(f.Kinds, k)
			}
		}
	}
	switch {
	case f.Task != "" && ValidateID(f.Task) != nil:
		return f, fmt.Errorf("task %q is not a task id", f.Task)
	case len(f.Project) > 100:
		return f, errors.New("project takes a name of at most 100 bytes")
	case len(f.Q) > activityQ:
		return f, fmt.Errorf("q takes at most %d bytes", activityQ)
	}
	for _, k := range f.Kinds {
		if !slices.Contains(taskdir.EventKinds, k) {
			return f, fmt.Errorf("kind %q is not an event kind; kinds: %s", k, strings.Join(taskdir.EventKinds, ", "))
		}
	}
	return f, nil
}

// key names the filter in a cursor, so a cursor read under one filter is not followed under
// another, which would skip or repeat events.
func (f ActivityFilter) key() string {
	h := fnv.New32a()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s", f.Project, f.Task, f.Q, strings.Join(slices.Sorted(slices.Values(f.Kinds)), ","))
	return fmt.Sprintf("%08x", h.Sum32())
}

func (f ActivityFilter) run(r activityRun) bool {
	return (f.Project == "" || r.Project == f.Project) && (f.Task == "" || r.ID == f.Task)
}

func (f ActivityFilter) event(r activityRun, ev taskdir.Event) bool {
	if len(f.Kinds) > 0 && !slices.Contains(f.Kinds, ev.Kind) {
		return false
	}
	if f.Q == "" {
		return true
	}
	q := strings.ToLower(f.Q)
	return slices.ContainsFunc([]string{r.ID, ev.Kind, ev.Seat, ev.Exchange, ev.Detail}, func(s string) bool {
		return strings.Contains(strings.ToLower(s), q)
	})
}

// ActivityEvent is a journal event with the run it is of.
type ActivityEvent struct {
	Task    string `json:"task"`
	UUID    string `json:"uuid"`
	Project string `json:"project"`
	Live    bool   `json:"live"`
	taskdir.Event
	// Cursor is where a follow stands just past this event, which its stream sends as the
	// event's id.
	Cursor string `json:"-"`
}

type activityRun struct {
	ID, UUID, Project string
	Live              bool
	// At is when a stopped run stopped.
	At  time.Time
	Dir taskdir.Dir
}

// ErrCursor is a cursor munsu did not give for this filter: the reader drops it and reads again
// without it, which resyncs.
var ErrCursor = errors.New("the cursor is not one munsu gave for these filters; drop it and read again without it to resync")

// cursor is a position in each of some runs, the seq a read stands at, under filter key, and
// when it was minted.
type cursor struct {
	since int64
	key   string
	at    map[string]cursorRun
}

type cursorRun struct {
	id  string
	seq int64
}

var cursorUUID = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)

// CursorUUID reports whether s can stand for a run's uuid in a cursor: short, and of letters, digits
// and dashes only. It takes more than ValidUUID does.
func CursorUUID(s string) bool { return cursorUUID.MatchString(s) }

// String is the cursor as text: the mint time in UTC seconds, the filter key, then id:uuid:seq
// per run, by uuid. It names at most activityRuns runs, so it stays under CursorMax bytes.
func (c cursor) String() string {
	parts := []string{strconv.FormatInt(c.since, 10), c.key}
	for _, u := range slices.Sorted(maps.Keys(c.at)) {
		parts = append(parts, c.at[u].id+":"+u+":"+strconv.FormatInt(c.at[u].seq, 10))
	}
	return strings.Join(parts, "~")
}

// CursorMax is the most bytes of a cursor munsu takes.
const CursorMax = 8 << 10

func parseCursor(s string, f ActivityFilter) (cursor, error) {
	parts := strings.Split(s, "~")
	if len(s) > CursorMax || len(parts) < 2 || len(parts) > activityRuns+2 || parts[1] != f.key() {
		return cursor{}, ErrCursor
	}
	since, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || since < 0 {
		return cursor{}, ErrCursor
	}
	c := cursor{since: since, key: parts[1], at: map[string]cursorRun{}}
	for _, p := range parts[2:] {
		f := strings.Split(p, ":")
		if len(f) != 3 || ValidateID(f[0]) != nil || !CursorUUID(f[1]) {
			return cursor{}, ErrCursor
		}
		seq, err := strconv.ParseInt(f[2], 10, 64)
		if _, dup := c.at[f[1]]; err != nil || seq < 0 || dup {
			return cursor{}, ErrCursor
		}
		c.at[f[1]] = cursorRun{f[0], seq}
	}
	return c, nil
}

// activityRuns is the runs a read covers: each live task, then the newest stopped runs, of f's
// project and task; notes say what it leaves out.
func activityRunsOf(e Env, f ActivityFilter) (runs []activityRun, notes []string, err error) {
	ts, bad, err := Scan(e)
	if err != nil {
		return nil, nil, err
	}
	if len(bad) > 0 {
		notes = append(notes, fmt.Sprintf("%d task dirs do not load, so their events are left out; munsu doctor names the step", len(bad)))
	}
	seen := map[string]bool{}
	for _, t := range ts {
		r := activityRun{ID: t.ID, UUID: t.UUID, Project: t.Project, Live: true, Dir: t.Dir()}
		if f.run(r) && t.UUID != "" && !seen[t.UUID] {
			seen[t.UUID] = true
			runs = append(runs, r)
		}
	}
	add := func(a Archived) {
		r := activityRun{ID: a.ID, UUID: a.UUID, Project: a.Project, At: a.At, Dir: a.Dir}
		if a.Err == nil && f.run(r) && a.UUID != "" && !seen[a.UUID] {
			seen[a.UUID] = true
			runs = append(runs, r)
		}
	}
	if f.Task != "" {
		recs, rerr := Records(e, f.Task)
		if rerr != nil {
			notes = append(notes, "the stopped runs of "+f.Task+" cannot be read: "+rerr.Error())
		}
		for i := range recs[:min(len(recs), activityStopped)] {
			if r, lerr := record(e, f.Task, recs, i); lerr == nil {
				add(Archived{ID: r.ID, UUID: r.UUID, Project: r.Project, At: r.At, Dir: r.dir})
			}
		}
		if len(recs) > activityStopped {
			notes = append(notes, fmt.Sprintf("only the newest %d stopped runs of %s are covered", activityStopped, f.Task))
		}
	} else {
		page, more, aerr := Archive(e, 0, activityStopped)
		if aerr != nil {
			notes = append(notes, "tasks/.done cannot be read, so stopped runs are left out: "+aerr.Error())
		}
		for _, a := range page {
			add(a)
		}
		if more {
			notes = append(notes, fmt.Sprintf("only the newest %d stopped runs are covered; filter by task for an older one", activityStopped))
		}
	}
	if len(runs) > activityRuns {
		notes = append(notes, fmt.Sprintf("only %d runs are covered", activityRuns))
		runs = runs[:activityRuns]
	}
	return runs, notes, nil
}

// ActivityPage is one page of activity, newest first. Before reads the next older page, "" when
// none is left; After is where a follow starts so it neither repeats nor skips what this read
// saw. Gaps are events a cursor points at that are gone; Notes are what the read leaves out.
type ActivityPage struct {
	Events []ActivityEvent `json:"events"`
	Before string          `json:"before,omitempty"`
	After  string          `json:"after"`
	Gaps   []string        `json:"gaps,omitempty"`
	Notes  []string        `json:"notes,omitempty"`
}

// ActivityHistory is the page of up to limit events of f before cursor before, the newest when it
// is "". It reads at most activityWindow events of each run's journal, from its end or its
// place in before, so a page costs the same however long the journals are; a run with no match
// in its window moves its place past it, so the next page goes on.
func ActivityHistory(e Env, f ActivityFilter, before string, limit int, now time.Time) (ActivityPage, error) {
	limit = min(max(limit, 1), ActivityMax)
	var cur cursor
	if before != "" {
		var err error
		if cur, err = parseCursor(before, f); err != nil {
			return ActivityPage{}, err
		}
	}
	runs, notes, err := activityRunsOf(e, f)
	if err != nil {
		return ActivityPage{}, err
	}
	p := ActivityPage{Events: []ActivityEvent{}, Notes: notes}
	after := cursor{since: now.Unix(), key: f.key(), at: map[string]cursorRun{}}
	next := cursor{since: cur.since, key: f.key(), at: map[string]cursorRun{}}
	if before == "" {
		next.since = now.Unix()
	}
	type lane struct {
		run activityRun
		evs []taskdir.Event
		hi  int64
		lo  int64
	}
	var lanes []*lane
	covered := map[string]bool{}
	for _, r := range runs {
		covered[r.UUID] = true
		last, _, lerr := r.Dir.LastSeq()
		if lerr != nil {
			p.Gaps = append(p.Gaps, "the journal of "+r.ID+" ("+r.UUID+") cannot be read: "+lerr.Error())
			continue
		}
		if r.Live || now.Sub(r.At) < activityLinger {
			after.at[r.UUID] = cursorRun{r.ID, last}
		}
		hi := last + 1
		if before != "" {
			c, ok := cur.at[r.UUID]
			if !ok {
				// The run began after the first page: a follow shows it, not an older page.
				continue
			}
			if c.seq > hi {
				p.Gaps = append(p.Gaps, fmt.Sprintf("the journal of %s (%s) ends at seq %d, before the cursor's %d: it was replaced; reading from its end", r.ID, r.UUID, last, c.seq-1))
			} else {
				hi = c.seq
			}
		}
		lo := max(0, hi-1-activityWindow)
		l := &lane{run: r, hi: hi, lo: lo}
		if hi-1 > lo {
			off, serr := r.Dir.SeekEvents(lo)
			var pg taskdir.EventPage
			if serr == nil {
				pg, serr = r.Dir.EventPage(off, lo, int(hi-1-lo))
			}
			if serr != nil {
				p.Gaps = append(p.Gaps, "the journal of "+r.ID+" ("+r.UUID+") cannot be read: "+serr.Error())
				continue
			}
			for _, ev := range pg.Events {
				if ev.Seq < hi && f.event(r, ev) {
					l.evs = append(l.evs, ev)
				}
			}
		}
		lanes = append(lanes, l)
	}
	for u, c := range cur.at {
		if !covered[u] {
			p.Gaps = append(p.Gaps, fmt.Sprintf("run %s (%s) is no longer covered: gc removed its record, or newer stopped runs pushed it out; filter by task %s to read it", c.id, u, c.id))
		}
	}
	// Merge the lanes newest first: each yields its events by seq, from its newest, so what a page
	// takes of a run is always the newest part of what is left of it.
	for len(p.Events) < limit {
		var pick *lane
		for _, l := range lanes {
			if len(l.evs) == 0 {
				continue
			}
			a := l.evs[len(l.evs)-1]
			if pick == nil {
				pick = l
				continue
			}
			b := pick.evs[len(pick.evs)-1]
			if newer(a, l.run.UUID, b, pick.run.UUID) {
				pick = l
			}
		}
		if pick == nil {
			break
		}
		ev := pick.evs[len(pick.evs)-1]
		pick.evs = pick.evs[:len(pick.evs)-1]
		pick.hi = ev.Seq
		p.Events = append(p.Events, ActivityEvent{Task: pick.run.ID, UUID: pick.run.UUID, Project: pick.run.Project, Live: pick.run.Live, Event: ev})
	}
	more := false
	for _, l := range lanes {
		// A lane with no match left has had its window read through: the next page goes on below it.
		hi := l.hi
		if len(l.evs) == 0 {
			hi = l.lo + 1
		}
		next.at[l.run.UUID] = cursorRun{l.run.ID, max(hi, 1)}
		more = more || hi > 1
	}
	if more {
		p.Before = next.String()
	}
	p.After = after.String()
	return p, nil
}

// Follower reads the new events of the runs a follow covers, from a cursor on: each live run of
// its filter, a run that starts while it follows, and a stopped run until its task.stopped.
type Follower struct {
	e    Env
	f    ActivityFilter
	runs map[string]*followed
	// since is when the follower last swept tasks/.done for runs that started and stopped
	// between two reads.
	since time.Time
	ticks int
	// gone are the stopped runs the follower read to their end, by when they stopped, so a sweep
	// does not read them again; one that stopped before since is dropped, as no sweep takes it.
	gone map[string]time.Time
}

type followed struct {
	run  activityRun
	seq  int64
	off  int64
	seek bool
	done bool
}

// Follow is a follower of f from cursor after, from now on when after is "". A run the cursor
// names that is gone, and a journal shorter than the cursor, are gaps, which it says once.
func Follow(e Env, f ActivityFilter, after string, now time.Time) (*Follower, []string, error) {
	// The runs Follow reads are the archive the first Next would sweep, so that sweep waits for
	// its period.
	fw := &Follower{e: e, f: f, runs: map[string]*followed{}, gone: map[string]time.Time{}, ticks: 1}
	var gaps []string
	runs, _, err := activityRunsOf(e, f)
	if err != nil {
		return nil, nil, err
	}
	byUUID := map[string]activityRun{}
	for _, r := range runs {
		byUUID[r.UUID] = r
	}
	if after == "" {
		fw.since = now
		for _, r := range runs {
			if last, _, err := r.Dir.LastSeq(); err == nil && (r.Live || now.Sub(r.At) < activityLinger) {
				fw.runs[r.UUID] = &followed{run: r, seq: last, seek: true}
			}
		}
		return fw, nil, nil
	}
	cur, err := parseCursor(after, f)
	if err != nil {
		return nil, nil, err
	}
	fw.since = time.Unix(cur.since, 0)
	for u, c := range cur.at {
		r, ok := byUUID[u]
		if !ok && (f.Task == "" || f.Task == c.id) {
			if rec, _ := StoppedAs(e, c.id, u); rec != nil {
				r, ok = activityRun{ID: rec.ID, UUID: u, Project: rec.Project, At: rec.At, Dir: rec.dir}, true
			}
		}
		if !ok {
			gaps = append(gaps, fmt.Sprintf("run %s (%s) is gone: gc removed its record, so its events after seq %d are lost", c.id, u, c.seq))
			continue
		}
		last, _, lerr := r.Dir.LastSeq()
		seq := c.seq
		if lerr == nil && last < seq {
			gaps = append(gaps, fmt.Sprintf("the journal of %s (%s) ends at seq %d, before the cursor's %d: it was replaced; following from its end", r.ID, u, last, seq))
			seq = last
		}
		fw.runs[u] = &followed{run: r, seq: seq, seek: true}
	}
	// A run the cursor does not name began after it was minted: it is read from its start.
	for _, r := range runs {
		if _, ok := fw.runs[r.UUID]; !ok && (r.Live || r.At.Unix() >= cur.since) {
			fw.runs[r.UUID] = &followed{run: r}
		}
	}
	return fw, gaps, nil
}

// Next reads what is new: each run from where it stands, at most max events of each, and the
// live tasks, for runs that began since. Events are by time, ties by uuid then seq; each carries
// the cursor just past it. more says a run has more than max waiting.
func (fw *Follower) Next(now time.Time, max int) (evs []ActivityEvent, gaps []string, more bool, err error) {
	ts, _, err := Scan(fw.e)
	if err != nil {
		return nil, nil, false, err
	}
	live := map[string]*Task{}
	for _, t := range ts {
		live[t.UUID] = t
		r := activityRun{ID: t.ID, UUID: t.UUID, Project: t.Project, Live: true, Dir: t.Dir()}
		if _, ok := fw.runs[t.UUID]; !ok && t.UUID != "" && fw.f.run(r) && len(fw.runs) < activityRuns {
			fw.runs[t.UUID] = &followed{run: r}
		}
	}
	// A run that left the live set stopped: its journal moved into its record. Every so often, and
	// whenever one stops, the newest records show runs that began and stopped between reads.
	sweep := fw.ticks%30 == 0
	fw.ticks++
	for u, fr := range fw.runs {
		if fr.run.Live && live[u] == nil {
			sweep = true
			rec, _ := StoppedAs(fw.e, fr.run.ID, u)
			if rec == nil {
				gaps = append(gaps, fmt.Sprintf("run %s (%s) is gone: gc removed its record, so its events after seq %d are lost", fr.run.ID, u, fr.seq))
				delete(fw.runs, u)
				continue
			}
			fr.run.Live, fr.run.At, fr.run.Dir = false, rec.At, rec.dir
		}
	}
	if sweep {
		if page, _, aerr := Archive(fw.e, 0, activityStopped); aerr == nil {
			for _, a := range page {
				r := activityRun{ID: a.ID, UUID: a.UUID, Project: a.Project, At: a.At, Dir: a.Dir}
				_, done := fw.gone[a.UUID]
				if _, ok := fw.runs[a.UUID]; !ok && !done && a.Err == nil && a.UUID != "" && !a.At.Before(fw.since.Truncate(time.Second)) && fw.f.run(r) {
					fw.runs[a.UUID] = &followed{run: r}
				}
			}
		}
		fw.since = now
		maps.DeleteFunc(fw.gone, func(_ string, at time.Time) bool { return at.Before(now.Add(-time.Minute)) })
	}
	pos := cursor{since: now.Unix(), key: fw.f.key(), at: map[string]cursorRun{}}
	for u, fr := range fw.runs {
		pos.at[u] = cursorRun{fr.run.ID, fr.seq}
	}
	var lanes [][]ActivityEvent
	for u, fr := range fw.runs {
		if fr.seek {
			if fr.off, err = fr.run.Dir.SeekEvents(fr.seq); err != nil {
				gaps = append(gaps, "the journal of "+fr.run.ID+" ("+u+") cannot be read: "+err.Error())
				continue
			}
			fr.seek = false
		}
		pg, rerr := fr.run.Dir.EventPage(fr.off, fr.seq, max)
		if rerr != nil {
			gaps = append(gaps, "the journal of "+fr.run.ID+" ("+u+") cannot be read: "+rerr.Error())
			continue
		}
		fr.off, more = pg.Next, more || pg.More
		var lane []ActivityEvent
		for _, ev := range pg.Events {
			fr.seq = ev.Seq
			fr.done = fr.done || ev.Kind == taskdir.EventTaskStopped
			if fw.f.event(fr.run, ev) {
				lane = append(lane, ActivityEvent{Task: fr.run.ID, UUID: u, Project: fr.run.Project, Live: fr.run.Live, Event: ev})
			}
		}
		if len(lane) > 0 {
			lanes = append(lanes, lane)
		}
		if !fr.run.Live && !pg.More && (fr.done || now.Sub(fr.run.At) >= activityLinger) {
			delete(fw.runs, u)
			fw.gone[u] = fr.run.At
		}
	}
	// Merge the runs oldest first, each in its seq order, so each event's cursor moves only its
	// own run forward: a reconnect from any event's cursor repeats and skips nothing.
	for {
		pick := -1
		for i, l := range lanes {
			if len(l) > 0 && (pick < 0 || newer(lanes[pick][0].Event, lanes[pick][0].UUID, l[0].Event, l[0].UUID)) {
				pick = i
			}
		}
		if pick < 0 {
			break
		}
		ev := lanes[pick][0]
		lanes[pick] = lanes[pick][1:]
		pos.at[ev.UUID] = cursorRun{ev.Task, ev.Seq}
		ev.Cursor = pos.String()
		evs = append(evs, ev)
	}
	return evs, gaps, more, nil
}

// newer is whether event a of run ua sorts after event b of run ub: by time, then by uuid. Within
// one run seq orders events; across runs this order is for reading, not cause.
func newer(a taskdir.Event, ua string, b taskdir.Event, ub string) bool {
	return cmp.Or(a.Time.Compare(b.Time), strings.Compare(ua, ub)) > 0
}

// Cursor is where the follower stands: past every event it read, kept or filtered out.
func (fw *Follower) Cursor(now time.Time) string {
	c := cursor{since: now.Unix(), key: fw.f.key(), at: map[string]cursorRun{}}
	for u, fr := range fw.runs {
		c.at[u] = cursorRun{fr.run.ID, fr.seq}
	}
	return c.String()
}
