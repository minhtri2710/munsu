package watch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// consumed is a consumed request in seats/<s>/req/, a record only the watcher writes: the
// request as the watcher read it, which the watcher writes again with Acting set once its action
// begins. Its answer, with the result, is its copy in answered/req/. The seat's own file is
// never kept, so nothing a seat writes can make a record act.
type consumed struct {
	Request string `yaml:"request,omitempty"`
	Acting  bool   `yaml:"acting,omitempty"`
	Result  string `yaml:"result"`
}

// reqDir opens dir, one of seat s's request dirs, at the real dir at its path, made first when
// mk is set: a seat can swap any of them for a link, and every read, write and remove of a
// request then stays in the dir that is the seat's, never in one the link led to.
func (w *watcher) reqDir(t *task.Task, dir string, mk bool) (*os.Root, error) {
	return w.taskDir(t.ID).OpenReal(dir, mk)
}

// settle answers consumed request name of seat s with result: the record, with the request as
// its req/ record holds it, is written to answered/req/, and the record in req/ removed. A
// record that cannot be read is named by its error, never recorded as empty; one that cannot be
// written is logged.
func (w *watcher) settle(t *task.Task, s, name, result string) consumed {
	sd := w.seatDir(t, s)
	a := filepath.Join(sd.AnsweredReq(), name)
	c := consumed{Result: result}
	req, err := w.reqDir(t, sd.Req(), true)
	if err == nil {
		defer req.Close()
		var r consumed
		err = store.ReadYAMLAt(req, name, 1<<20, &r)
		c.Request = r.Request
	}
	if err != nil {
		c.Request = "[the request cannot be read: " + esc.OneLine(err.Error()) + "]"
	}
	ans, err := w.reqDir(t, sd.AnsweredReq(), true)
	if err == nil {
		defer ans.Close()
		err = store.WriteYAMLAt(ans, name, c)
	}
	if err != nil {
		w.once(t.ID, key{"record", a}, fmt.Sprintf("record %s: %v", a, err))
		return c
	}
	if req != nil {
		req.RemoveAll(name)
	}
	return c
}

// has is whether name is in the dir rt is open at, as exists reads a path.
func has(rt *os.Root, name string) bool {
	_, err := rt.Lstat(name)
	return !errors.Is(err, fs.ErrNotExist)
}

// requests validates each rw/req file, consumes it under the flock by publishing its record and
// then removing the file, and runs a valid one as a job. Requests are taken in the order the seat wrote them,
// and every answer to the seat is posted by its task's jobs, after the flock, in that order.
// Once Run's ctx ended none is consumed, so the shutdown starts no act: the next watcher does.
func (w *watcher) requests(t *task.Task, s string, ps *pass) {
	if w.ctx.Err() != nil {
		return
	}
	st := w.readSeat(ps, t, s).st
	sd := w.seatDir(t, s)
	var in *os.Root
	ents, err := w.memo.list(sd.ReqIn(), func(string) ([]os.DirEntry, error) {
		var err error
		if in, err = w.reqDir(t, sd.ReqIn(), false); err != nil {
			return nil, err
		}
		return taskdir.SendOrderIn(in)
	})
	if in != nil {
		defer in.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"request", sd.ReqIn()}, fmt.Sprintf("%s/%s: its requests are not read: %v", t.ID, s, err))
	}
	if len(ents) == 0 {
		return
	}
	req, rerr := w.reqDir(t, sd.Req(), true)
	ans, aerr := w.reqDir(t, sd.AnsweredReq(), true)
	for _, rt := range []*os.Root{req, ans} {
		if rt != nil {
			defer rt.Close()
		}
	}
	if err := cmp.Or(rerr, aerr); err != nil {
		w.once(t.ID, key{"request", sd.Req()}, fmt.Sprintf("%s/%s: its requests are not consumed: %v", t.ID, s, err))
		return
	}
	for _, d := range ents {
		name := d.Name()
		src := filepath.Join(sd.ReqIn(), name)
		// Never clobber an in-flight consumed request (which may carry Acting: true) or replay
		// an already-answered request with the same name.
		if has(req, name) {
			continue
		}
		if has(ans, name) {
			in.RemoveAll(name)
			continue
		}
		act, q, text, why := w.validate(t, s, name, in)
		// The record, written whole from what validate read, is published before the seat's file
		// goes: a crash between them leaves a record that does not act, and the file, which no
		// pass reads once the record exists, is removed with it. A descriptor a seat kept open
		// reaches only that file.
		if err := store.WriteYAMLAt(req, name, consumed{Request: text}); err != nil {
			w.once(t.ID, key{"request", src}, err.Error())
			continue
		}
		// An input that cannot be removed is not consumed: the record is retracted, so a later
		// pass finds the input again and nothing was answered.
		if err := in.RemoveAll(name); err != nil {
			req.Remove(name)
			w.once(t.ID, key{"request", src}, err.Error())
			continue
		}
		data := []byte(text)
		cmd := ""
		if why == nil {
			cmd = q.LeadCommand(t.Project)
		}
		if _, ok := reqUUID(name); ok && st.Retired {
			w.unacted(t, s, name, cmd, nil)
			continue
		}
		if why != nil {
			w.must(t.UUID, func() {
				w.locked(context.WithoutCancel(w.ctx), t, func(t *task.Task) {
					st, _ := w.seatDir(t, s).Seat()
					if _, ok := reqUUID(name); ok && st.Retired {
						w.unacted(t, s, name, "", nil)
						return
					}
					w.answer(t, s, name, task.NoticeRefused, "", why)
				})
			})
			continue
		}
		w.must(t.UUID, func() { w.act(t, s, name, cmd, data, false, act) })
	}
}

// act, a job, writes consumed request name of seat s acting in place in req/, under the flock,
// then runs its action and answers it. A replay, whose record already says its action began,
// does not write it again, so a failed rewrite cannot claim the action never ran. The action's
// plugin calls run on Run's ctx without its cancel, bounded only by each hook's timeout, so a
// signal never turns a consumed request into a refusal: an act that starts or runs after it is
// served. A request belongs to the task that queued it: once a later task holds the id, an
// earlier request's hook having stopped t, it is not acted on, and an action that ran is not
// answered; the watcher log names either.
func (w *watcher) act(t *task.Task, s, name, cmd string, data []byte, replayed bool, act func(ctx context.Context) (result task.NoticeKind, detail string, err error)) {
	acting, held := false, false
	w.locked(context.WithoutCancel(w.ctx), t, func(t *task.Task) {
		held = true
		if replayed {
			acting = true
			return
		}
		// No action runs unless the record says it began: a crash after it replays, one before
		// it refuses, so an action never runs unrecorded.
		req, err := w.reqDir(t, w.seatDir(t, s).Req(), false)
		if err == nil {
			err = store.WriteYAMLAt(req, name, consumed{Request: string(data), Acting: true})
			req.Close()
		}
		if err != nil {
			w.log(fmt.Sprintf("request %s of %s/%s not acted on: its Acting record was not written: %v", name, t.ID, s, err))
			if st, _ := w.seatDir(t, s).Seat(); st.Retired {
				w.unacted(t, s, name, cmd, nil)
				return
			}
			w.answer(t, s, name, task.NoticeRefused, "", errors.New("munsu could not record that it began, so it acted on nothing"))
			return
		}
		acting = true
	})
	if !acting {
		if !held {
			w.log(fmt.Sprintf("request %s of %s/%s dropped: task %s is no longer the task %s that queued it", name, t.ID, s, t.ID, t.UUID))
		}
		return
	}
	result, detail, err := act(context.WithoutCancel(w.ctx))
	answered := false
	w.locked(context.WithoutCancel(w.ctx), t, func(t *task.Task) {
		answered = true
		st, _ := w.seatDir(t, s).Seat()
		switch {
		// The seat may retire while the action runs, and a restart may revive it after.
		case errors.Is(err, task.ErrRetired), err != nil && st.Retired:
			w.unacted(t, s, name, cmd, err)
		case err != nil:
			w.answer(t, s, name, task.NoticeRefused, "", err)
		default:
			w.answer(t, s, name, result, detail, nil)
		}
	})
	if !answered {
		word := result.String()
		if err != nil {
			word, detail = "refused:", esc.OneLine(err.Error())
		}
		w.log(fmt.Sprintf("request %s of %s/%s unanswered, %s %s: task %s is no longer the task %s that queued it", name, t.ID, s, word, detail, t.ID, t.UUID))
	}
}

func reqUUID(name string) (string, bool) {
	n, ok := strings.CutSuffix(name, ".yaml")
	return n, ok && taskdir.IsMail(n)
}

// unacted records a consumed request of a retired seat, named <uuid>.yaml, as undelivered, and
// tells the lead of its task, as mail to a retired seat is undelivered. cause
// is the error of an action that failed once the seat retired; it may have run in part. The pane
// lead gets cmd, its own command for the request, or the step to read the kept file when the
// request derives none; a seat leading the task gets no step.
func (w *watcher) unacted(t *task.Task, s, name, cmd string, cause error) {
	st, _ := w.seatDir(t, s).Seat()
	n, _ := reqUUID(name)
	p := filepath.Join(w.seatDir(t, s).Req(), name)
	why, line := "so munsu acted on nothing", fmt.Sprintf("request %s undelivered: the seat is retired", taskdir.Answered(p))
	switch {
	case errors.As(cause, new(began)):
		why = "and its action began before a crash and may have run"
		line += ", " + why
		if !errors.Is(cause, task.ErrRetired) {
			line += fmt.Sprintf(": %v", cause)
		}
	case cause != nil && !errors.Is(cause, task.ErrRetired):
		why = "and its action failed, perhaps partway; the watcher log has the cause"
		line += fmt.Sprintf(", and its action failed: %v", cause)
	}
	w.log(line)
	c := w.settle(t, s, name, "undelivered: the seat is retired, "+why)
	step := ""
	switch {
	case t.Parent != "":
	case cmd != "":
		step = "; to act on it yourself, run " + cmd
	default:
		step = "; read it there before you act on it yourself"
	}
	w.toLead(t, t.NoticeKey(task.NoticeUndelivered, s, st.Gen, n),
		fmt.Sprintf("request %q of %s/%s is %s; it is kept in %s%s", name, t.ID, s, c.Result, taskdir.Answered(p), step))
}

// validate reads request name of seat s once from in, its rw/req, and returns its text, which
// the record keeps; one that cannot be read gives a text that names why, and is never valid.
func (w *watcher) validate(t *task.Task, s, name string, in *os.Root) (act func(ctx context.Context) (result task.NoticeKind, detail string, err error), q task.Request, text string, why error) {
	data, err := store.ReadNoFollowAt(in, name, taskdir.MaxRequest)
	if err != nil {
		return nil, q, "[the request cannot be read: " + esc.OneLine(err.Error()) + "]", err
	}
	q = task.DecodeRequest(data)
	act, why = w.action(t, s, name, q, false)
	return act, q, string(data), why
}

// action checks request name's name, then q as Validate does, and returns the action a valid
// one runs as a job, holding mu but not the flock. A replay checks the request its consumed file
// holds here too, and its start only resumes.
func (w *watcher) action(t *task.Task, s, name string, q task.Request, replay bool) (act func(ctx context.Context) (result task.NoticeKind, detail string, err error), why error) {
	req, ok := reqUUID(name)
	if !ok {
		return nil, errors.New("the file name is not <uuid>.yaml")
	}
	if r := q.Validate(w.e, t, s); r != nil {
		return nil, r
	}
	switch q.Kind {
	case task.RequestSpawn:
		q := q.Spawn
		return func(ctx context.Context) (task.NoticeKind, string, error) {
			e, seat, err := w.e, "", error(nil)
			w.off(func() { seat, err = task.Spawn(ctx, e, q.ID, q.Role, q.Text, s, strings.TrimSuffix(name, ".yaml")) })
			if seat != "" && err != nil {
				// The seat is recorded and respawns on resume, so it is spawned, not refused.
				w.locked(ctx, t, func(t *task.Task) { w.spawnFailed(t, t, seat, err) })
				return task.NoticeSpawned, q.ID + "/" + seat + "; it did not start, and the lead has the cause and the step", nil
			}
			return task.NoticeSpawned, q.ID + "/" + seat, err
		}, nil
	case task.RequestStart:
		q := q.Start
		return func(ctx context.Context) (task.NoticeKind, string, error) {
			e, by := w.e, seatTag(t, s)
			var c *task.Task
			var err error
			if replay {
				w.off(func() { c, err = task.ResumeChild(ctx, e, by, q.ID) })
			} else {
				// A read council at the id is stopped first, and its lead told what went unread; a
				// refused stop refuses the start.
				if k, err := task.Load(e, q.ID); err == nil {
					var r task.StopResult
					w.off(func() { r, err = k.Retire(ctx, e) })
					w.afterStop(k, r)
					if err != nil {
						return task.NoticeStarted, "", err
					}
				}
				w.off(func() {
					c, err = task.Child(ctx, e, by, task.StartOpts{ID: q.ID, Brief: q.Text, BriefGiven: q.BriefGiven, Layout: q.Layout, Project: q.Project, Harness: q.Harness})
				})
			}
			if c != nil && err != nil {
				// The child is recorded and its seats respawn on resume.
				return task.NoticeStarted, q.ID + "; " + w.seatsFailed(t, req, q.ID, w.rounds(q.ID), err), nil
			}
			return task.NoticeStarted, q.ID, err
		}, nil
	}
	if q.Kind == task.RequestPlan {
		return func(context.Context) (task.NoticeKind, string, error) {
			detail, err := w.plan(t, s, req, q.Plan)
			return task.NoticePlanned, detail, err
		}, nil
	}
	m := q.Manage
	return func(ctx context.Context) (task.NoticeKind, string, error) {
		detail, err := w.manage(ctx, t, s, req, m)
		return task.NoticeManaged, detail, err
	}, nil
}

// plan serves plan request req of seat s of t, for t's project and as that seat of this run of
// t, both read from the task and never from the request. A write gives the plan's name and
// digest. A run makes the plan's one run, whose id is the plan's, so a replay or a second
// request finds that run and answers with it.
func (w *watcher) plan(t *task.Task, s, req string, p task.PlanReq) (string, error) {
	e, by := w.e, &formula.Supervisor{Task: t.ID, UUID: t.UUID, Seat: s}
	st, err := w.seatDir(t, s).Seat()
	if err != nil {
		return "", err
	}
	if p.Do == task.PlanWrite {
		var d formula.Definition
		w.off(func() {
			d, err = plan.Write(e, plan.Request{ID: req, Project: t.Project, Goal: p.Goal, Text: []byte(p.Text), Name: p.Name, Digest: p.Digest, By: by})
		})
		return fmt.Sprintf("%s digest %s", d.Name, d.Digest), err
	}
	var r *formula.Run
	var d formula.Definition
	w.off(func() {
		if d, err = formula.Load(e.Home, p.Name); err != nil {
			return
		}
		r, err = formula.Instantiate(e, p.Name, nil, formula.RunOptions{Digest: p.Digest, CheckHarness: true, Supervisor: by,
			StartOpts: task.StartOpts{Project: t.Project, Harness: st.Harness}})
	})
	if errors.Is(err, formula.ErrRunExists) && d.Plan != nil {
		return "run " + d.Plan.ID + " of " + p.Name + ", which already ran", nil
	}
	if err != nil {
		return "", err
	}
	return "run " + r.ID + " of " + p.Name, nil
}

// rounds is how many rounds task id has, which keys its fail notices; a round file that cannot be
// read is logged once and counts none.
func (w *watcher) rounds(id string) (n int) {
	if k, err := task.Load(w.e, id); err == nil {
		w.locked(context.WithoutCancel(w.ctx), k, func(t *task.Task) {
			rs, err := t.Dir().Rounds()
			if err != nil {
				w.unread(t, err)
			}
			n = len(rs)
		})
	}
	return n
}

// manage runs the lead command's own code, off mu, for a valid manage request by seat s of task
// by. Its detail names what it acted on; a review's names the round it opened, and the one it
// ended. A review that opened a round and then failed answers managed, since the round is
// recorded and its readers respawn on resume. A retire is logged, as the watcher acted. name is
// the request's file name's uuid.
func (w *watcher) manage(ctx context.Context, by *task.Task, s, name string, m task.ManageReq) (string, error) {
	e, req := w.e, seatTag(by, s)
	id, seat := m.TaskSeat()
	switch m.Verb {
	case layout.VerbReview:
		var n int
		var sup taskdir.Round
		var err error
		w.off(func() { n, sup, err = task.Review(ctx, e, id, req) })
		if n == 0 {
			return "", err
		}
		detail := fmt.Sprintf("review of %s: round %d opened", id, n)
		if sup.N > 0 {
			detail = fmt.Sprintf("review of %s: round %d ended %s, superseded by round %d", id, sup.N, sup.Outcome, n)
		}
		if err != nil {
			return detail + "; " + w.seatsFailed(by, name, id, n, err), nil
		}
		return detail, nil
	case layout.VerbRestart:
		var err error
		w.off(func() { err = task.Restart(ctx, e, id, seat, m.Fresh, m.Harness, req) })
		if len(task.SpawnFailures(err)) > 0 {
			return "", errors.New(w.seatsFailed(by, name, id, w.rounds(id), err))
		}
		return "restart of " + id + "/" + seat, err
	case layout.VerbStop:
	default:
		return "", fmt.Errorf("verb %s is not review, restart or stop", m.Verb)
	}
	k, kerr := task.Load(e, id)
	var r task.StopResult
	var err error
	w.off(func() { r, err = task.Stop(ctx, e, id, task.StopOpts{Seat: m.Seat, Requester: req}) })
	if kerr != nil {
		k = r.Moved
	}
	if k != nil {
		w.afterStop(k, r)
	}
	what := id
	if m.Seat != "" {
		what += "/" + m.Seat
	}
	// A task in its record is stopped, so a failed apply, the one failure after the move, is
	// part of the answer: its step, munsu stop again, is the seat's own.
	var pend string
	if r.Moved != nil && err != nil {
		pend, err = esc.OneLine(err.Error()), nil
		w.log(fmt.Sprintf("managed stop of %s by %s: %s", id, req, pend))
	}
	if r.Already {
		did := "stop of " + what + ": already stopped"
		if len(r.Applied) > 0 {
			did += "; the pending stop apply of " + strings.Join(r.Applied, ", ") + " ran"
		}
		return did, err
	}
	if m.Seat != "" && err == nil {
		w.log(fmt.Sprintf("seat %s retired at %s's request", what, req))
	}
	did := slices.Concat([]string{"stop of " + what}, r.Branches(), r.Unpassed)
	if r.Switched != "" {
		did = append(did, r.Switched)
	}
	if r.Moved != nil {
		did = append(did, "its record is "+string(r.Moved.Dir()))
	}
	if pend != "" {
		did = append(did, pend)
	}
	return strings.Join(did, "; "), err
}

// afterStop tells the lead of task t, which a stop the watcher ran or relayed ended, the mail
// each seat the stop ended never read, as an ended seat's undelivered notice does, and posts the
// stop's notices into that lead's inbox: its stop apply hooks', and the release notices the stop
// held, one whose to names a seat of t framed as sent to it. A root task's lead inbox moved with
// it into its record, so all go there, and one ring, a must of its host, names it: munsu inbox
// reads live tasks only.
func (w *watcher) afterStop(t *task.Task, r task.StopResult) {
	// A --seat stop moves no record, and the ladder names its retired seat's unread mail.
	if r.Moved == nil || len(r.Unread) == 0 && len(r.Notices) == 0 {
		return
	}
	lb, err := w.leadBox(t)
	if err != nil {
		w.log(fmt.Sprintf("task %s stopped with unread mail or notices, and no lead is told: %v", t.ID, err))
		return
	}
	if t.Parent == "" {
		lb = box{r.Moved, taskdir.Lead}
	}
	for _, u := range r.Unread {
		_, s, _ := strings.Cut(u.Seat, "/")
		w.notice(lb, t.NoticeKey(task.NoticeUndeliveredStopped, s), fmt.Sprintf("messages to %s are undelivered: task %s was stopped. Never read, %s.", u.Seat, t.ID, u.Where()))
	}
	posted := len(r.Unread) > 0
	for _, n := range r.Moved.Route(w.e, r.Notices) {
		switch {
		case n.Refused != "":
			w.refuse(t, n, true)
		case n.To == r.Moved && n.Seat != taskdir.Lead:
			posted = w.post(lb, n.Key, plugin.Readdress(n.Text, n.Seat)) || posted
		default:
			posted = w.post(lb, n.Key, n.Text) || posted
		}
	}
	if !posted || t.Parent != "" || t.Lead.IsZero() {
		return
	}
	if host, err := w.e.Host(t.Host); err == nil {
		text := "munsu: unread messages for stopped task " + t.ID + "; read them in " + r.Moved.SeatDir(taskdir.Lead).Inbox() + "/"
		w.must(hostJob(t.Host), func() { w.off(func() { host.Notify(t.Lead, text) }) })
	}
}

// replay acts again on request name, whose action began before a crash and may have run, so
// it is answered with what it did. A spawn or stop finds what it already did: the seat spawned
// for the request, or the stopped task. A start only resumes its child, checked live and
// descending from the seat under the flocks the resume holds; a start whose child is gone, a
// review or a restart would act twice, so it is refused as perhaps run.
func (w *watcher) replay(t *task.Task, s, name string, data []byte) {
	q := task.DecodeRequest(data)
	act, why := w.action(t, s, name, q, true)
	switch {
	case why != nil:
		w.answer(t, s, name, task.NoticeRefused, "", why)
	case q.Kind == task.RequestManage && q.Manage.Verb != layout.VerbStop:
		w.answer(t, s, name, task.NoticeRefused, "", errors.New("interrupted, perhaps after it ran"))
	default:
		w.job(t.UUID, key{}, func() {
			w.act(t, s, name, q.LeadCommand(t.Project), data, true, func(ctx context.Context) (result task.NoticeKind, detail string, err error) {
				result, detail, err = act(ctx)
				if q.Kind == task.RequestStart && errors.Is(err, task.ErrNotDescendant) {
					err = errors.New("interrupted, perhaps after it ran")
				}
				if err != nil {
					err = began{err}
				}
				return result, detail, err
			})
		})
	}
}

// began is the error of a replayed action, which began before a crash and may have run.
type began struct{ error }

// answer writes the result into the consumed request and sends it to the requester. A refusal,
// err, reaches the seat as the first line of its reason, since every step a seat cannot run is
// the lead's. Then comes the refusal's own step, which the seat runs itself, or with none the
// step to ask the seat it reports to; the lead's log keeps the whole text.
func (w *watcher) answer(t *task.Task, s, name string, result task.NoticeKind, detail string, err error) {
	p, text := filepath.Join(w.seatDir(t, s).Req(), name), result.String()+" "+detail
	if err != nil {
		w.log(fmt.Sprintf("request %s refused: %s", taskdir.Answered(p), err))
		why, own := refusal.Reason(err)
		why, _, _ = strings.Cut(esc.Strip(why), "\n")
		text = "refused: " + why + "; " + cmp.Or(esc.Strip(own), task.Step(t.Layout.Up(s), "ask %s"))
	}
	c := w.settle(t, s, name, esc.Strip(strings.TrimSpace(text)))
	w.notice(box{t, s}, t.NoticeKey(result, s, keyPart(strings.TrimSuffix(name, ".yaml"))), fmt.Sprintf("request %q: %s", name, c.Result))
}

// leftovers is the crash recovery for task t, which the first pass to take t's flock runs before
// the rest of t: a consumed request not answered is replayed once its action began, and refused
// ("interrupted") before that. Consumed hand-ins not answered are re-delivered, and an open round
// its verdicts decide is tallied, by the pass itself. The notices of a decided round that a
// restart silenced are posted (silenced), and so is a live seat's flag no notice told; the pane
// pass handles an exit again itself.
// The caller holds the flock.
func (w *watcher) leftovers(t *task.Task) {
	for _, s := range w.seatsOf(t.ID) {
		w.recoverSeat(t, s)
		st, _, err := w.seatDir(t, s).ReadSeat()
		if err != nil || st.Attention == "" || st.Retired {
			continue
		}
		if _, over := t.EndedRound(s); over {
			continue
		}
		if why, ok := w.exitWhy(t, s, st.Gen); ok && why == "" {
			w.tellFlag(t, s, st, st.Attention, w.savedScreen(t, s, "attention"), "", true)
		}
	}
	w.silenced(t)
}

// recoverSeat is leftovers for seat s's consumed requests, read in the real req/ and answered/req/
// of the seat, never in a dir a link there leads to.
func (w *watcher) recoverSeat(t *task.Task, s string) {
	sd := w.seatDir(t, s)
	req, err := w.reqDir(t, sd.Req(), false)
	var ents []fs.DirEntry
	if err == nil {
		defer req.Close()
		ents, err = taskdir.ListIn(req)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"leftovers", seatTag(t, s)}, fmt.Sprintf("%s/%s: its consumed requests are not recovered: %v", t.ID, s, err))
	}
	if len(ents) == 0 {
		return
	}
	ans, err := w.reqDir(t, sd.AnsweredReq(), true)
	if err != nil {
		w.once(t.ID, key{"leftovers", seatTag(t, s)}, fmt.Sprintf("%s/%s: its consumed requests are not recovered: %v", t.ID, s, err))
		return
	}
	defer ans.Close()
	for _, d := range ents {
		name := d.Name()
		var c consumed
		switch err := store.ReadYAMLAt(req, name, 1<<20, &c); {
		// A record write a crash cut short left its temp file; the record was never published.
		case taskdir.IsTemp(name), has(ans, name):
			req.RemoveAll(name)
		case err == nil && c.Acting:
			w.replay(t, s, name, []byte(c.Request))
		default:
			w.answer(t, s, name, task.NoticeRefused, "", errors.New("interrupted"))
		}
	}
}

// recover is the rest of that crash recovery, before the first file pass: the notice hooks a
// marker holds are queued again, as the notice first queued them, a live task's or a tasks/.done
// record's, where a marker moves with its task or a stop's notice wrote it; then stop apply
// events with no terminal result are re-delivered, on Run's ctx, until it ends; the next watcher
// re-delivers the rest. A start reads hooks/ of each record, which gc removes, and loads only a
// record that holds a marker. Each stop runs off mu, so jobs, the notice hooks queued here
// included, run while it waits; recover returns after the last, so the first pass still follows.
func (w *watcher) recover() {
	w.mu.Lock()
	defer w.mu.Unlock()
	hookRecs, herr := task.DoneHooks(w.e)
	pendingRecs, perr := task.DonePendingApply(w.e)
	if err := cmp.Or(herr, perr); err != nil {
		w.log(fmt.Sprintf("%v; the notice hooks and stop applies of stopped tasks wait for the next watcher start", err))
	}
	ts, ok := w.tasks()
	if !ok {
		w.log("the notice hooks of live tasks wait for the next watcher start")
	}
	for _, name := range hookRecs {
		d := taskdir.Dir(w.e.Home.Done(name))
		if _, err := os.ReadDir(d.Hooks()); err != nil {
			w.log(fmt.Sprintf("record %s: its notice hooks wait for the next watcher start: %v", name, err))
			continue
		}
		if t, err := task.LoadRecord(w.e, name); err != nil {
			w.log(fmt.Sprintf("record %s: its notice hooks do not run again: %v", name, err))
		} else {
			ts = append(ts, t)
		}
	}
	for _, t := range ts {
		ents, err := os.ReadDir(t.Dir().Hooks())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			w.log(fmt.Sprintf("task %s: its notice hooks wait for the next watcher start: %v", t.ID, err))
		}
		removed := false
		for _, d := range ents {
			// A marker write a crash cut short left its temp file.
			if taskdir.IsTemp(d.Name()) {
				t.Dir().Remove(t.Dir().Hook(d.Name()))
				removed = true
				continue
			}
			text, err := store.ReadNoFollow(t.Dir().Hook(d.Name()), 1<<20)
			k, ok := task.ParseNoticeKey(d.Name())
			if err == nil && !ok {
				err = errors.New("it is not a notice key")
			}
			if err != nil {
				w.log(fmt.Sprintf("notice %s: no hook runs: %v", d.Name(), err))
				t.Dir().Remove(t.Dir().Hook(d.Name()))
				removed = true
				continue
			}
			w.remote(t, k, string(text))
		}
		if removed {
			task.SyncDoneHookIndex(w.e, t.Dir())
		}
	}
	done := map[string]bool{}
	for _, name := range pendingRecs {
		id, _, ok := taskdir.ParseRecord(name)
		if !ok || done[id] {
			continue
		}
		done[id] = true
		if w.ctx.Err() != nil {
			return
		}
		if _, err := os.Lstat(string(w.taskDir(id))); errors.Is(err, fs.ErrNotExist) {
			ctx, e := w.ctx, w.e
			var r task.StopResult
			var err error
			w.off(func() { r, err = task.Stop(ctx, e, id, task.StopOpts{}) })
			if r.Moved != nil {
				w.afterStop(r.Moved, r)
			}
			if err != nil {
				w.log(err.Error())
			}
		}
	}
}
