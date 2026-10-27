package watch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	quick  = 30 * time.Second
	reRing = 90 * time.Second
	rings  = 4 // the first ring and three re-rings
	// mailCap is the messages a seat may send a minute; the rest are held until released.
	mailCap = 10
)

// seen is what the watcher knows of one seat generation.
type seen struct {
	started bool // a hook state or ready marker was seen
	closed  bool // the attention window closed: started, or an ack of this generation
	gone    bool // its exit was handled
	hash    [32]byte
	since   time.Time // the screen last changed
}

// panes is the 30s pass: every seat's pane, the tick hooks, and git gc --auto per primary.
func (w *watcher) panes() {
	gc := map[string][]string{}
	for _, t := range w.tasks() {
		w.locked(t.ID, func(t *task.Task) {
			for _, s := range w.seatNames(t) {
				w.poll(t, s, true)
			}
		})
		w.tick(t)
		p := w.e.Config.Projects[t.Project]
		gc[p.Path] = p.CacheEnv
	}
	for dir, strip := range gc {
		if _, err := w.e.Git(dir, strip).Run(context.Background(), "gc", "--auto"); err != nil {
			w.once("gc "+dir, err.Error())
		}
	}
}

// young checks a seat spawned less than 30s ago on every 1s pass, so the lead gets an exit
// within 30s at once.
func (w *watcher) young(t *task.Task, s string) {
	if _, id, err := w.seat(t, s); err == nil && now().Sub(id.Start) < quick {
		w.poll(t, s, false)
	}
}

// poll checks one seat's pane for an exit and, when full, for attention, review_timeout and
// silence. The caller holds the flock.
func (w *watcher) poll(t *task.Task, s string, full bool) {
	st, id, err := w.seat(t, s)
	if errors.Is(err, fs.ErrNotExist) && st.Role != "" && full && !st.Retired && st.Attention == "" {
		w.lapsed(t, s, "review_timeout")
		return
	}
	if err != nil || st.Retired || st.Attention != "" {
		return
	}
	reader := t.Layout.Roles[st.Role].Access == "read"
	if reader && t.ReaderDone(s) {
		return
	}
	host, err := w.e.Host(t.Host)
	a, aerr := harness.Load(st.Harness, w.e.Home.Path("harnesses"))
	if err = cmp.Or(err, aerr); err != nil {
		w.once("poll "+t.ID+"/"+s, err.Error())
		return
	}
	tag, k := t.ID+"/"+s, fmt.Sprintf("%s/%s.%d", t.ID, s, st.Gen)
	sn := w.seen[k]
	if sn == nil {
		sn = &seen{since: now()}
		w.seen[k] = sn
	}
	if state := host.Alive(tag, id); state != pane.Alive {
		if state == pane.Dead && !sn.gone {
			sn.gone = true
			w.exited(t, s, st, id, a, host)
		}
		if reader && full {
			why := "review_timeout"
			if state == pane.Dead {
				why = "exit"
			}
			w.lapsed(t, s, why)
		}
		return
	}
	if !full {
		return
	}
	screen, err := host.Read(tag, 200)
	if err != nil {
		if reader {
			w.lapsed(t, s, "review_timeout")
		}
		return
	}
	if h := sha256.Sum256([]byte(strings.Join(screen, "\n"))); h != sn.hash {
		sn.hash, sn.since = h, now()
		store.WriteFile(w.seatPath(t, s, "last.txt"), []byte(strings.Join(screen, "\n")+"\n"), 0o600)
	}
	data, _ := store.ReadNoFollow(w.seatPath(t, s, "rw", "busy"), 256)
	busy := harness.ParseBusy(data, st.Gen)
	sn.started = sn.started || busy != harness.Unknown || harness.Ended(data, st.Gen) || a.Ready(screen)
	// The poll that closes the window still matches its own screen (§7).
	hooked := sn.closed
	if !sn.closed && (sn.started || w.acked(t, s, id.Start)) {
		sn.closed = true
	}
	switch code, ok := a.Attention(screen, harness.Window{Hooked: hooked, Ended: harness.Ended(data, st.Gen)}); {
	case ok:
		w.attention(t, s, st, code, screen, false)
	case reader && w.lapsed(t, s, "review_timeout"):
	case t.Layout.Roles[st.Role].Access != "none" && busy != harness.Idle && now().Sub(sn.since) >= silentAfter(t):
		w.toLead(t, t.NoticeKey("silent", s, st.Gen, sn.since.Unix()), fmt.Sprintf("seat %s has been quiet since %s and is not idle; look with munsu attach %s", tag, sn.since.UTC().Format(time.RFC3339), tag))
	}
}

// timesOut is when the round whose file this is passes review_timeout: the file's mtime is the
// round's start.
func timesOut(t *task.Task, round os.FileInfo) time.Time {
	return round.ModTime().Add(t.Layout.Watch.ReviewTimeout)
}

// lapsed marks seat s absent for why when the open round has passed review_timeout, whatever its
// pane: alive, dead or never started (§3). absent ignores a seat that is not a reader of the open
// round, or that has a verdict.
func (w *watcher) lapsed(t *task.Task, s, why string) bool {
	fi, err := os.Stat(w.path(t, "round"))
	if err != nil || now().Before(timesOut(t, fi)) {
		return false
	}
	w.absent(t, s, why)
	return true
}

func silentAfter(t *task.Task) time.Duration {
	return cmp.Or(t.Layout.Watch.SilentAfter, 20*time.Minute)
}

// exited handles a seat that exited on its own (§7). It saves the screen when the pane still
// reads, and matches the markers once more: a code goes through attention. Otherwise the lead
// gets exit, for a reader as for a writer, and restarts it, unless a reader's round has passed
// review_timeout, which makes it absent at once and leaves no restart to offer. Then it closes
// the pane the host kept.
func (w *watcher) exited(t *task.Task, s string, st *task.Seat, id pane.Ident, a *harness.Adapter, host pane.Host) {
	defer func() {
		if err := host.Kill(t.ID+"/"+s, id); err != nil && !errors.Is(err, pane.ErrMismatch) {
			w.once("close "+t.ID+"/"+s, fmt.Sprintf("close the exited pane of %s/%s: %v", t.ID, s, err))
		}
	}()
	last, err := host.Read(t.ID+"/"+s, 200)
	if err == nil && len(last) > 0 {
		store.WriteFile(w.seatPath(t, s, "last.txt"), []byte(strings.Join(last, "\n")+"\n"), 0o600)
	} else {
		data, _ := store.ReadNoFollow(w.seatPath(t, s, "last.txt"), 1<<20)
		last = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	}
	if code, ok := a.Attention(last, harness.Window{Exited: true}); ok {
		w.attention(t, s, st, code, last, true)
		return
	}
	if t.Layout.Roles[st.Role].Access == "read" && w.lapsed(t, s, "exit") {
		return
	}
	text := fmt.Sprintf("seat %s/%s exited on its own.%s\nRestart it with munsu restart %s/%s", t.ID, s, task.Evidence(last), t.ID, s)
	if rd, open := t.CurrentRound(); open && t.Layout.Roles[st.Role].Access == "read" && roundOf(s) == rd.N {
		if fi, err := os.Stat(w.path(t, "round")); err == nil {
			text += fmt.Sprintf("; unless it is restarted, round %d counts it absent at %s", rd.N, timesOut(t, fi).UTC().Format(time.RFC3339))
		}
	}
	w.toLead(t, t.NoticeKey("exit", s, st.Gen), text)
}

// attention is §7 attention codes: the seat's attention is set and the lead gets the
// evidence; munsu never restarts it.
func (w *watcher) attention(t *task.Task, s string, st *task.Seat, code string, screen []string, exited bool) {
	st.Attention = code
	w.saveSeat(t, s, st)
	tag := t.ID + "/" + s
	head, restart := fmt.Sprintf("seat %s is blocked: %s shows %s.", tag, st.Harness, code), "munsu restart "+tag
	if exited {
		head = fmt.Sprintf("seat %s exited while %s showed %s.", tag, st.Harness, code)
	}
	if code == "session_not_found" {
		restart += " --fresh"
	} else if !exited {
		restart += " once it is answered"
	}
	next := "Jump to it with munsu attach " + tag + ", then run " + restart + "."
	if exited {
		next = "Run " + restart + "."
	}
	read := t.Layout.Roles[st.Role].Access == "read"
	if read {
		next = s + " is now absent, and absence is final."
	}
	if read && code == "trust_gate" {
		next += " " + w.trustStep(t, s, st)
	}
	w.toLead(t, t.NoticeKey("attention", s, st.Gen), head+task.Evidence(screen)+"\n"+next)
	if read {
		w.absent(t, s, "attention_required "+code)
	}
}

// trustStep is the Human's way past reader s's trust gate. A git-worktree reader shares the
// primary's repo root, so trusting the primary once covers every later reader of it. A clone is
// its own root, so its role must move to git-worktree, which only a task started after the
// layout edit picks up, since a task keeps the layout it started with. A council has no round
// to review again, so it is stopped and started again.
func (w *watcher) trustStep(t *task.Task, s string, st *task.Seat) string {
	primary := w.e.Config.Projects[t.Project].Path
	trust := fmt.Sprintf("run %s once in %s and accept", st.Harness, primary)
	rerun := "munsu review " + t.ID
	if t.Layout.Council {
		rerun = "end this council with munsu stop " + t.ID + " and start it again with " + councilRerun(t)
	}
	if st.Provider != "clone" {
		return fmt.Sprintf("To pass the trust gate, %s, then %s.", trust, rerun)
	}
	step := fmt.Sprintf("%s runs in a clone, its own repo root, so trusting %s does not cover it: give role %s worktree: git-worktree with munsu layout edit %s --file PATH, PATH holding the whole new layout, or with --editor, %s", s, primary, st.Role, t.Layout.Name, trust)
	if t.Layout.Council {
		return step + ", then " + rerun + "."
	}
	return fmt.Sprintf("%s; the edit reaches tasks started after it, and task %s keeps the layout it started with.", step, t.ID)
}

// councilRerun is how a council runs again: it has no round to review again.
func councilRerun(t *task.Task) string {
	return fmt.Sprintf("munsu start %s --layout %s --project %s -m BRIEF", t.ID, t.Layout.Name, t.Project)
}

// acked reports an ack written since the seat's process started, so an earlier
// generation's acks never close this one's window.
func (w *watcher) acked(t *task.Task, s string, since time.Time) bool {
	ents, _ := os.ReadDir(w.seatPath(t, s, "rw", "ack"))
	for _, d := range ents {
		if fi, err := d.Info(); err == nil && !fi.ModTime().Before(since) {
			return true
		}
	}
	return false
}

func (w *watcher) saveSeat(t *task.Task, s string, st *task.Seat) {
	if err := store.WriteYAML(w.seatPath(t, s, "seat.yaml"), st); err != nil {
		w.log(err.Error())
	}
}

// tick runs a live task's tick hooks; they fail open and are never replayed (§9).
func (w *watcher) tick(t *task.Task) {
	if len(t.Plugins) == 0 {
		return
	}
	rs := w.e.Plugins.Run(context.Background(), t.Plugins, plugin.Call{Hook: "tick", Event: fmt.Sprintf("%s/tick/%d", t.UUID, now().Unix()), Project: t.Project, Context: t.PluginContext(w.e)})
	w.locked(t.ID, func(t *task.Task) {
		for _, r := range rs {
			if r.Failed != nil {
				w.log(r.Failed.Error())
			}
			if r.Status != "" {
				os.MkdirAll(w.path(t, "status"), 0o700)
				store.WriteFile(w.path(t, "status", r.Plugin), []byte(r.Status+"\n"), 0o600)
			}
			w.pluginNotices(t, r)
		}
	})
}

// pluginNotices delivers a hook's notices, framed and capped by the plugin host, to the
// task's seats or its lead, never to a reader (§9 Plugin rules). They are not core notices,
// so they run no notice hook.
func (w *watcher) pluginNotices(t *task.Task, r plugin.Result) {
	for _, n := range r.Notices {
		to := cmp.Or(n.To, "lead")
		sum := sha256.Sum256([]byte(r.Plugin + "\x00" + n.Kind + "\x00" + to + "\x00" + n.Text))
		id := hex.EncodeToString(sum[:6])
		role, err := t.Layout.SeatRole(to)
		if err != nil || t.Layout.Roles[role].Access == "read" {
			w.once("notice "+id, fmt.Sprintf("plugin %s notice to %s refused: notices reach only the task's seats or its lead, never a reader", r.Plugin, to))
			continue
		}
		b := box{t, to}
		if to == "lead" {
			if b, err = w.leadBox(t); err != nil {
				continue
			}
		}
		kind := strings.Map(func(c rune) rune {
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
				return c
			}
			return -1
		}, n.Kind)
		w.post(b, t.NoticeKey(cmp.Or(kind, "notice"), id), task.Defang(n.Text))
	}
}

type bell struct {
	n, rings    int
	first, next time.Time
}

type ringState int

const (
	wait ringState = iota
	rang
	busy
	dead
	retired
)

// doorbells walks the doorbell ladder for each inbox of t with unacked mail (§6 Re-ring
// ladder). A held seat's live pane is never rung, and its ladder starts over when the hold
// ends.
func (w *watcher) doorbells(t *task.Task) {
	var boxes []box
	if t.Parent == "" {
		boxes = append(boxes, box{t, "lead"})
	}
	for _, s := range w.seatNames(t) {
		boxes = append(boxes, box{t, s})
	}
	for _, b := range boxes {
		n := len(b.t.UnackedMail(b.seat))
		bl := w.bells[b.addr()]
		if n == 0 || w.held(b) {
			delete(w.bells, b.addr())
			continue
		}
		if bl == nil || n > bl.n {
			bl = &bell{first: now()}
			w.bells[b.addr()] = bl
		}
		bl.n = n
		if now().Before(bl.next) || bl.rings > rings {
			continue
		}
		if round, ended := b.t.EndedRound(b.seat); ended {
			w.undelivered(b, fmt.Sprintf("it belongs to ended round %d, which never runs again; its mail stays in %s/ and is not carried to a new round, so send it again to the new round's reader", round, w.inbox(b)), false)
			bl.rings = rings + 1
			continue
		}
		if bl.rings == rings {
			_, _, s := w.alive(b)
			w.undelivered(b, "rung four times without an ack", s == pane.Alive)
			bl.rings++
			continue
		}
		switch w.ring(b) {
		case rang:
			bl.rings++
			bl.next = now().Add(reRing)
		case dead:
			w.undelivered(b, "its pane is gone", false)
			bl.rings = rings + 1
		case retired:
			w.undelivered(b, "it is retired", false)
			bl.rings = rings + 1
		case busy:
			if now().Sub(bl.first) >= silentAfter(t) {
				w.undelivered(b, "it stayed busy for "+silentAfter(t).String(), true)
				bl.rings = rings + 1
				continue
			}
			fallthrough
		default:
			bl.next = now().Add(panePoll)
		}
	}
}

// held reports a seat on hold whose pane is neither dead nor retired; those still escalate
// at once (§6).
func (w *watcher) held(b box) bool {
	if _, err := os.Lstat(w.seatPath(b.t, b.seat, "hold")); err != nil {
		return false
	}
	_, st, s := w.alive(b)
	return !st.Retired && s != pane.Dead
}

// ring rings b's pane behind the ring guards (§6). The lead pane is never rung: it gets Notify.
func (w *watcher) ring(b box) ringState {
	t := b.t
	if b.seat == "lead" {
		host, err := w.e.Host(t.Host)
		if err != nil || t.Lead == "" {
			return wait
		}
		if host.Notify(t.Lead, "munsu: unread messages for task "+t.ID+"; run munsu inbox") != nil {
			return dead
		}
		return rang
	}
	host, st, s := w.alive(b)
	switch {
	case st.Retired:
		return retired
	case s == pane.Dead:
		return dead
	case s == pane.Unknown:
		return wait
	}
	data, _ := store.ReadNoFollow(w.seatPath(t, b.seat, "rw", "busy"), 256)
	bz := harness.ParseBusy(data, st.Gen)
	if bz == harness.Working {
		return busy
	}
	a, err := harness.Load(st.Harness, w.e.Home.Path("harnesses"))
	screen, rerr := host.Read(b.addr(), 200)
	if err != nil || rerr != nil || st.Attention != "" {
		return wait
	}
	sn := w.seen[fmt.Sprintf("%s.%d", b.addr(), st.Gen)]
	if !(bz != harness.Unknown || a.Ready(screen) || sn != nil && sn.started) {
		return wait
	}
	if _, ok := a.Attention(screen, harness.Window{Ended: harness.Ended(data, st.Gen)}); ok {
		return wait
	}
	if a.Pending(screen) || host.Ring(b.addr()) != nil {
		return wait
	}
	return rang
}

// alive is the state of seat b's pane; Unknown when its seat or host cannot be read, or the
// seat is retired.
func (w *watcher) alive(b box) (pane.Host, *task.Seat, pane.State) {
	st, id, err := w.seat(b.t, b.seat)
	if err != nil || st.Retired {
		return nil, st, pane.Unknown
	}
	host, err := w.e.Host(b.t.Host)
	if err != nil {
		return nil, st, pane.Unknown
	}
	return host, st, host.Alive(b.addr(), id)
}

// undelivered escalates b's unacked mail to its task's lead, up the tree, never back to the
// same seat, and at most once per seat per hour.
func (w *watcher) undelivered(b box, why string, live bool) {
	if last, ok := w.undel[b.addr()]; b.seat == "lead" || ok && now().Sub(last) < time.Hour {
		return
	}
	lb, err := w.leadBox(b.t)
	if err != nil || lb.addr() == b.addr() {
		return
	}
	w.undel[b.addr()] = now()
	msg := fmt.Sprintf("messages to %s are undelivered: %s.", b.addr(), why)
	if live {
		msg += " Look with munsu ls " + b.addr()
	}
	// The key comes from the mail itself, so a restarted watcher links the same one and runs
	// no notice hook again.
	st, _, _ := w.seat(b.t, b.seat)
	sum := sha256.Sum256([]byte(strings.Join(b.t.UnackedMail(b.seat), "\n")))
	w.notice(lb, b.t.NoticeKey("undelivered", b.seat, st.Gen, hex.EncodeToString(sum[:6])), msg)
}
