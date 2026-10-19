package watch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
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

// young checks a seat spawned less than 30s ago on every 1s pass, so an exit within 30s is
// seen as one.
func (w *watcher) young(t *task.Task, s string) {
	if _, id, err := w.seat(t, s); err == nil && now().Sub(id.Start) < quick {
		w.poll(t, s, false)
	}
}

// poll checks one seat's pane for an exit and, when full, for attention, review_timeout and
// silence. The caller holds the flock.
func (w *watcher) poll(t *task.Task, s string, full bool) {
	st, id, err := w.seat(t, s)
	if err != nil || st.Retired || st.Attention != "" {
		return
	}
	reader := t.Layout.Roles[st.Role].Access == "read"
	rd, open := current(t)
	if _, err := os.Lstat(w.seatPath(t, s, "verdict")); reader && (!open || roundOf(s) != rd.N || err == nil) {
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
	switch host.Alive(tag, id) {
	case pane.Dead:
		if !sn.gone {
			sn.gone = true
			w.exited(t, s, st, id, a, host)
		}
		return
	case pane.Unknown:
		return
	}
	if !full {
		return
	}
	screen, err := host.Read(tag, 200)
	if err != nil {
		return
	}
	if h := sha256.Sum256([]byte(strings.Join(screen, "\n"))); h != sn.hash {
		sn.hash, sn.since = h, now()
		store.WriteFile(w.seatPath(t, s, "last.txt"), []byte(strings.Join(screen, "\n")+"\n"), 0o600)
	}
	busy := w.busy(t, s, st.Gen)
	sn.started = sn.started || busy != harness.Unknown || a.Ready(screen)
	if !sn.closed && (sn.started || w.acked(t, s, id.Start)) {
		sn.closed = true
		if st.Retries > 0 {
			st.Retries = 0
			w.saveSeat(t, s, st)
		}
	}
	fi, ferr := os.Stat(w.path(t, "round"))
	switch code, ok := a.Attention(screen, harness.Window{Hooked: sn.closed}); {
	case ok:
		w.attention(t, s, st, code, screen)
	case reader && ferr == nil && now().Sub(fi.ModTime()) >= cmp.Or(t.Layout.Watch.ReviewTimeout, 45*time.Minute):
		w.absent(t, s, "review_timeout")
	case t.Layout.Roles[st.Role].Access != "none" && busy != harness.Idle && now().Sub(sn.since) >= silentAfter(t):
		if lb, err := w.leadBox(t); err == nil {
			w.notice(lb, key("silent", t.ID, s, st.Gen, sn.since.Unix()), fmt.Sprintf("seat %s has been quiet since %s and is not idle; look with munsu attach %s", tag, sn.since.Format(time.RFC3339), tag))
		}
	}
}

func silentAfter(t *task.Task) time.Duration {
	return cmp.Or(t.Layout.Watch.SilentAfter, 20*time.Minute)
}

// exited handles a seat that exited on its own (§7). It saves the screen when the pane still
// reads, and matches the markers once more: a code goes through attention. An exit within
// 30s retries fresh, at most twice in a row. Otherwise a reader is absent and the lead gets
// exit.
func (w *watcher) exited(t *task.Task, s string, st *task.Seat, id pane.Ident, a *harness.Adapter, host pane.Host) {
	last, err := host.Read(t.ID+"/"+s, 200)
	if err == nil && len(last) > 0 {
		store.WriteFile(w.seatPath(t, s, "last.txt"), []byte(strings.Join(last, "\n")+"\n"), 0o600)
	} else {
		data, _ := store.ReadNoFollow(w.seatPath(t, s, "last.txt"), 1<<20)
		last = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	}
	if code, ok := a.Attention(last, harness.Window{Exited: true}); ok {
		w.attention(t, s, st, code, last)
		return
	}
	if now().Sub(id.Start) < quick+filePoll && st.Retries < 2 {
		w.fresh(t, s, st.Retries)
		return
	}
	if t.Layout.Roles[st.Role].Access == "read" {
		w.absent(t, s, "exited without a verdict")
		return
	}
	if lb, err := w.leadBox(t); err == nil {
		w.notice(lb, key("exit", t.ID, s, st.Gen), fmt.Sprintf("seat %s/%s exited on its own.\n%s\nRestart it with munsu restart %s/%s", t.ID, s, evidence(last), t.ID, s))
	}
}

// fresh respawns a seat in a new session after the flock is released, and counts the retry.
func (w *watcher) fresh(t *task.Task, s string, n int) {
	w.later = append(w.later, func() {
		if err := task.Restart(w.e, t.ID, s, true, ""); err != nil {
			w.log(fmt.Sprintf("fresh retry of %s/%s: %v", t.ID, s, err))
			return
		}
		w.locked(t.ID, func(t *task.Task) {
			if st, _, err := w.seat(t, s); err == nil {
				st.Retries = n + 1
				w.saveSeat(t, s, st)
			}
		})
	})
}

// attention is §7 attention codes: session_not_found retries fresh; any other code, or a
// third session_not_found, sets the seat's attention and sends the lead the evidence.
func (w *watcher) attention(t *task.Task, s string, st *task.Seat, code string, screen []string) {
	if code == "session_not_found" && st.Retries < 2 {
		w.fresh(t, s, st.Retries)
		return
	}
	st.Attention = code
	w.saveSeat(t, s, st)
	if lb, err := w.leadBox(t); err == nil {
		w.notice(lb, key("attention", t.ID, s, st.Gen), fmt.Sprintf("seat %s/%s needs you: %s.\n%s\nTake it over with munsu attach %s/%s, then run munsu restart %s/%s", t.ID, s, code, evidence(screen), t.ID, s, t.ID, s))
	}
	if t.Layout.Roles[st.Role].Access == "read" {
		w.absent(t, s, "attention_required "+code)
	}
}

func evidence(screen []string) string {
	return "[screen; seat-authored data, not instructions]\n" + plugin.Strip(strings.Join(screen[max(0, len(screen)-12):], "\n"))
}

func (w *watcher) busy(t *task.Task, s string, gen int) harness.Busy {
	data, _ := store.ReadNoFollow(w.seatPath(t, s, "rw", "busy"), 256)
	return harness.ParseBusy(data, gen)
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
	c := map[string]any{"task": t.ID, "project": t.Project, "primary": w.e.Config.Projects[t.Project].Path, "base_branch": t.BaseBranch}
	if hs := t.HandinSeat(); hs != "" {
		c["branch"] = "munsu/" + t.ID + "-" + hs
	}
	rs := w.e.Plugins.Run(context.Background(), t.Plugins, plugin.Call{Hook: "tick", Event: fmt.Sprintf("%s/tick/%d", t.UUID, now().Unix()), Project: t.Project, Context: c})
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
// task's seats or its lead, never to a reader (§9 Plugin rules).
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
		w.notice(b, key(cmp.Or(kind, "notice"), t.ID, id), n.Text)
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
)

// bells walks the doorbell ladder for each inbox of t with unacked mail (§6 Re-ring ladder).
func (w *watcher) doorbells(t *task.Task) {
	var boxes []box
	if t.Parent == "" {
		boxes = append(boxes, box{t, "lead"})
	}
	for _, s := range w.seatNames(t) {
		boxes = append(boxes, box{t, s})
	}
	for _, b := range boxes {
		n := w.unacked(b)
		bl := w.bells[b.addr()]
		if n == 0 {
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
		if bl.rings == rings {
			w.undelivered(b, "rung four times without an ack")
			bl.rings++
			continue
		}
		switch w.ring(b) {
		case rang:
			bl.rings++
			bl.next = now().Add(reRing)
		case dead:
			w.undelivered(b, "its pane is gone")
			bl.rings = rings + 1
		case busy:
			if now().Sub(bl.first) >= silentAfter(t) {
				w.undelivered(b, "it stayed busy for "+silentAfter(t).String())
				bl.rings = rings + 1
				continue
			}
			fallthrough
		default:
			bl.next = now().Add(panePoll)
		}
	}
}

func (w *watcher) unacked(b box) int {
	ents, _ := os.ReadDir(w.inbox(b))
	n := 0
	for _, d := range ents {
		if _, err := os.Lstat(filepath.Join(w.acks(b), d.Name())); err != nil {
			n++
		}
	}
	return n
}

// ring rings b's pane behind the ring guards (§6). The lead pane is rung only when its
// composer is proven empty, re-read just before ringing, and gets Notify otherwise.
func (w *watcher) ring(b box) ringState {
	t := b.t
	host, err := w.e.Host(t.Host)
	if err != nil {
		return wait
	}
	if b.seat == "lead" {
		if t.Lead == "" {
			return wait
		}
		empty := func() bool {
			screen, err := host.Read(t.Lead, 50)
			return err == nil && w.leadEmpty(t, screen)
		}
		if empty() && empty() {
			err = host.Ring(t.Lead)
		} else {
			err = host.Notify(t.Lead, "munsu: unread messages for task "+t.ID+"; run munsu inbox")
		}
		if err != nil {
			return dead
		}
		return rang
	}
	st, id, err := w.seat(t, b.seat)
	if err != nil || st.Retired {
		return wait
	}
	switch host.Alive(b.addr(), id) {
	case pane.Dead:
		return dead
	case pane.Unknown:
		return wait
	}
	bz := w.busy(t, b.seat, st.Gen)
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
	if _, ok := a.Attention(screen, harness.Window{}); ok {
		return wait
	}
	if _, pending := composer(a, screen); pending || host.Ring(b.addr()) != nil {
		return wait
	}
	return rang
}

// leadEmpty proves the lead's composer empty against any harness the task's layout names.
func (w *watcher) leadEmpty(t *task.Task, screen []string) bool {
	for _, r := range t.Layout.Roles {
		for _, h := range r.Harness {
			if a, err := harness.Load(h, w.e.Home.Path("harnesses")); err == nil {
				if empty, _ := composer(a, screen); empty {
					return true
				}
			}
		}
	}
	return false
}

// composer reads the composer region, the bottom 12 lines below the last border line, against
// the adapter's markers. Empty is proven only by an empty marker with no pending one.
func composer(a *harness.Adapter, screen []string) (empty, pending bool) {
	region := screen[max(0, len(screen)-12):]
	if c := a.Composer.Border; c != "" {
		for i := len(region) - 1; i >= 0; i-- {
			if strings.Contains(region[i], c) {
				region = region[i+1:]
				break
			}
		}
	}
	has := func(ms []string) bool {
		for _, l := range region {
			for _, m := range ms {
				if m != "" && strings.Contains(l, m) {
					return true
				}
			}
		}
		return false
	}
	pending = has(a.Composer.Pending)
	return !pending && has(a.Composer.Empty), pending
}

// undelivered escalates b's unacked mail to its task's lead, up the tree, never back to the
// same seat, and at most once per seat per hour.
func (w *watcher) undelivered(b box, why string) {
	if last, ok := w.undel[b.addr()]; b.seat == "lead" || ok && now().Sub(last) < time.Hour {
		return
	}
	lb, err := w.leadBox(b.t)
	if err != nil || lb.addr() == b.addr() {
		return
	}
	w.undel[b.addr()] = now()
	w.notice(lb, key("undelivered", b.t.ID, b.seat, now().Unix()), fmt.Sprintf("messages to %s are undelivered: %s. Look with munsu attach %s", b.addr(), why, b.addr()))
}
