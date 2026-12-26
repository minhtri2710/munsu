package task

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// ExchangeOpts is an exchange to open: To are 1 to taskdir.MaxLegs seats of one task, each
// asked Text once; Within, when set, is how long they have to reply. Parent, when set, is an
// exchange of the opener's task that asked the opener, which the new one is a child of. Budget,
// on a root only, caps the legs its whole chain asks.
type ExchangeOpts struct {
	To     []string
	Text   string
	Return taskdir.Return
	Within time.Duration
	Parent string
	Budget int
}

// OpenExchange asks each seat of o.To for one reply, routed as munsu send routes a message, and
// records the exchange in their task's dir, where the watcher settles a leg its seat leaves
// unanswered past the deadline, or ends, and tells the requester. A send that fails after the
// record is written settles its leg lost, so the exchange still ends; the exchange returned is
// zero when no record was written.
func OpenExchange(e Env, o ExchangeOpts) (taskdir.Exchange, error) {
	switch {
	case len(o.To) == 0 || len(o.To) > taskdir.MaxLegs:
		return taskdir.Exchange{}, fmt.Errorf("an exchange asks 1 to %d seats, not %d", taskdir.MaxLegs, len(o.To))
	case o.Return != taskdir.ReturnEach && o.Return != taskdir.ReturnAll:
		return taskdir.Exchange{}, fmt.Errorf("--return is %q; give %s or %s", o.Return, taskdir.ReturnEach, taskdir.ReturnAll)
	case o.Within < 0:
		return taskdir.Exchange{}, fmt.Errorf("--within is %s; give a positive duration, or none for no deadline", o.Within)
	case strings.TrimSpace(o.Text) == "":
		return taskdir.Exchange{}, errors.New("the exchange asks nothing; give its question with -m")
	case len(o.Text) > taskdir.ExchangeText:
		return taskdir.Exchange{}, fmt.Errorf("the question is over the %d KiB cap; write it to a file and ask about its path", taskdir.ExchangeText>>10)
	case o.Budget < 0 || o.Budget > 0 && o.Budget < len(o.To):
		return taskdir.Exchange{}, fmt.Errorf("--budget is %d; give at least the %d legs this exchange asks, or none for no cap", o.Budget, len(o.To))
	case o.Budget > 0 && o.Parent != "":
		return taskdir.Exchange{}, fmt.Errorf("a child exchange spends its root's budget and sets none; drop --budget")
	}
	x := taskdir.Exchange{ID: NewUUID(), Return: o.Return, Text: o.Text}
	id := ""
	for _, to := range o.To {
		tid, seat, err := ResolveSend(e, to)
		switch {
		case err != nil:
			return taskdir.Exchange{}, err
		case seat == taskdir.Lead:
			return taskdir.Exchange{}, fmt.Errorf("an exchange asks seats, and %s is a lead; send it a message with munsu send %[1]s TEXT", to)
		case id != "" && tid != id:
			return taskdir.Exchange{}, fmt.Errorf("an exchange asks the seats of one task, and %s is not of task %s; open one exchange per task", to, id)
		case slices.Contains(x.To, seat):
			return taskdir.Exchange{}, fmt.Errorf("%s is asked twice; name each seat once", to)
		}
		if _, err := Send(e, to, []byte(o.Text), true, false); err != nil {
			return taskdir.Exchange{}, err
		}
		id, x.To = tid, append(x.To, seat)
	}
	t, err := Load(e, id)
	if err != nil {
		return taskdir.Exchange{}, e.sendGone(id, err)
	}
	x.Task, x.Budget = t.UUID, o.Budget
	x.From = taskdir.Lead
	if e.Seat != "" && e.Task == id {
		x.From = e.Seat
	}
	x.Opened = e.Sys.now().UTC().Round(time.Second)
	if o.Within > 0 {
		x.Deadline = x.Opened.Add(o.Within)
	}
	if o.Parent == "" && x.From != taskdir.Lead {
		if err := unbudgeted(e, t, x.From); err != nil {
			return taskdir.Exchange{}, err
		}
	}
	budgeted := x.Budget > 0
	if o.Parent != "" {
		root, err := chain(e, t, &x, o.Parent)
		if err != nil {
			return taskdir.Exchange{}, err
		}
		if budgeted = root.Budget > 0; budgeted {
			var be *taskdir.BudgetError
			if err := t.dir.Spend(root, len(x.To)); errors.As(err, &be) {
				return taskdir.Exchange{}, &refusal.Refusal{Why: fmt.Sprintf("exchange %s's chain was given a budget of %d legs; %v", root.ID, root.Budget, be),
					Step: "ask fewer seats, or reply to exchange " + x.Parent + " with what you have"}
			} else if err != nil {
				return taskdir.Exchange{}, err
			}
		}
	}
	if err := t.dir.OpenExchange(x); err != nil {
		return taskdir.Exchange{}, err
	}
	e.event(t.dir, taskdir.Event{Kind: taskdir.EventExchangeOpened, Seat: x.From, Exchange: x.ID, Detail: strings.Join(x.To, " ")})
	var errs []error
	for _, s := range x.To {
		if _, err := Send(e, id+"/"+s, []byte(exchangeAsk(x, budgeted)), false, false); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", id, s, err))
			if serr := t.dir.Settle(x.ID, s, taskdir.Leg{State: taskdir.LegLost, At: x.Opened, Why: "its ask was not sent: " + esc.OneLine(err.Error())}); serr != nil {
				errs = append(errs, serr)
			} else {
				e.event(t.dir, taskdir.Event{Kind: taskdir.EventExchangeSettled, Seat: s, Exchange: x.ID, Detail: string(taskdir.LegLost)})
			}
		}
	}
	return x, errors.Join(errs...)
}

// chain makes x a child of exchange parent of t and returns its chain's root. Only a seat parent
// asked opens one, in parent's own task, while its leg is unsettled and parent's deadline is
// ahead; x keeps the earlier of its own deadline and parent's.
func chain(e Env, t *Task, x *taskdir.Exchange, parent string) (taskdir.Exchange, error) {
	switch {
	case e.Seat == "":
		return taskdir.Exchange{}, &refusal.Refusal{Why: "a child exchange is opened by a seat its parent asked, and the lead is asked by none", Step: "open it with no --parent"}
	case e.Task != t.ID:
		return taskdir.Exchange{}, &refusal.Refusal{Why: fmt.Sprintf("a child exchange asks seats of its parent's task %s, not of task %s", e.Task, t.ID), Step: "open it with no --parent"}
	}
	p, err := taskdir.Exchange{}, fs.ErrNotExist
	if taskdir.IsMail(parent) {
		p, err = t.dir.ReadExchange(parent)
	}
	if errors.Is(err, fs.ErrNotExist) || err == nil && (p.ID != parent || p.Task != t.UUID) {
		return taskdir.Exchange{}, &refusal.Refusal{Why: fmt.Sprintf("task %s has no exchange %s", t.ID, parent), Step: "name the exchange id in the ask's first line"}
	} else if err != nil {
		return taskdir.Exchange{}, err
	}
	now := e.Sys.now().UTC()
	switch _, lerr := t.dir.ReadLeg(parent, x.From); {
	case !slices.Contains(p.To, x.From):
		return taskdir.Exchange{}, &refusal.Refusal{Why: fmt.Sprintf("exchange %s did not ask %s, so it has no child of its", parent, x.From), Step: "open it with no --parent"}
	case lerr == nil:
		return taskdir.Exchange{}, &refusal.Refusal{Why: fmt.Sprintf("your leg of exchange %s is settled, so it takes no child", parent), Step: "open it with no --parent"}
	case !errors.Is(lerr, fs.ErrNotExist):
		return taskdir.Exchange{}, lerr
	case p.Expired(now):
		return taskdir.Exchange{}, &refusal.Refusal{Why: fmt.Sprintf("exchange %s's deadline passed at %s", parent, p.Deadline.Format(time.RFC3339)), Step: "open it with no --parent"}
	}
	x.Parent, x.Root, x.Depth = p.ID, cmp.Or(p.Root, p.ID), p.Depth+1
	if !p.Deadline.IsZero() && (x.Deadline.IsZero() || p.Deadline.Before(x.Deadline)) {
		x.Deadline = p.Deadline
	}
	root := p
	if p.Root != "" {
		if root, err = t.dir.ReadExchange(p.Root); err != nil {
			return taskdir.Exchange{}, fmt.Errorf("exchange %s's root %s: %w", parent, p.Root, err)
		}
	}
	return root, nil
}

// unbudgeted refuses seat an exchange outside a budgeted chain while it holds an open leg of
// one, so no seat a chain asked spends past its budget by leaving --parent off.
func unbudgeted(e Env, t *Task, seat string) error {
	ids, err := t.dir.ExchangeIDs(false)
	if err != nil {
		return err
	}
	for _, id := range ids {
		p, err := t.dir.ReadExchange(id)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("exchange %s: %w", id, err)
		}
		if !slices.Contains(p.To, seat) || p.Expired(e.Sys.now()) {
			continue
		}
		if _, err := t.dir.ReadLeg(id, seat); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("exchange %s leg %s: %w", id, seat, err)
		}
		root := p
		if p.Root != "" {
			if root, err = t.dir.ReadExchange(p.Root); err != nil {
				return fmt.Errorf("exchange %s's root %s: %w", id, p.Root, err)
			}
		}
		if root.Budget > 0 {
			return &refusal.Refusal{Why: fmt.Sprintf("exchange %s asked you within a budget of %d legs, and your leg is open", id, root.Budget),
				Step: "open it as its child with --parent " + id}
		}
	}
	return nil
}

// exchangeAsk is the message each leg's seat gets: the exchange's line, then the question. A
// budgeted chain's ask says how to ask further seats within it.
func exchangeAsk(x taskdir.Exchange, budget bool) string {
	by := "no deadline"
	if !x.Deadline.IsZero() {
		by = "by " + x.Deadline.Format(time.RFC3339)
	}
	child := ""
	if budget {
		child = "; to ask other seats for it, add --parent " + x.ID + " to munsu exchange open, within its budget"
	}
	return fmt.Sprintf("[exchange %s; reply once, %s, with munsu exchange reply %[1]s -m TEXT%s]\n%s\n", x.ID, by, child, x.Text)
}

// ReplyExchange fills the caller's leg of exchange id with text, once. It refuses a caller that
// is no leg of the exchange, a leg already settled, and a reply after the deadline, which the
// watcher settles as expired.
func ReplyExchange(e Env, id, text string) error {
	switch {
	case e.Seat == "":
		return errors.New("munsu exchange reply runs inside a seat an exchange asked; the lead reads replies with munsu inbox")
	case strings.TrimSpace(text) == "":
		return fmt.Errorf("the reply is empty; give it with munsu exchange reply %s -m TEXT", id)
	case len(text) > taskdir.ExchangeText:
		return fmt.Errorf("the reply is over the %d KiB cap; write it to a file in your tree and reply with its path", taskdir.ExchangeText>>10)
	}
	pl, err := e.place(e.Task)
	if err != nil {
		return err
	}
	dir := pl.dir
	x, err := taskdir.Exchange{}, fs.ErrNotExist
	if taskdir.IsMail(id) {
		x, err = dir.ReadExchange(id)
	}
	if errors.Is(err, fs.ErrNotExist) || err == nil && x.ID != id {
		return &refusal.Refusal{Why: fmt.Sprintf("task %s has no exchange %s", e.Task, id), Step: "reply to the exchange id in the ask's first line"}
	} else if err != nil {
		return err
	}
	if !slices.Contains(x.To, e.Seat) {
		return &refusal.Refusal{Why: fmt.Sprintf("exchange %s did not ask %s", id, e.Seat), Step: Step(e.Up(), "answer %s")}
	}
	now := e.Sys.now().UTC()
	if x.Expired(now) {
		return &refusal.Refusal{Why: fmt.Sprintf("exchange %s's deadline passed at %s, so the requester is told your leg expired", id, x.Deadline.Format(time.RFC3339)),
			Step: Step(e.Up(), "answer %s")}
	}
	err = dir.Settle(id, e.Seat, taskdir.Leg{State: taskdir.LegReplied, At: now.Round(time.Second), Text: text})
	if errors.Is(err, fs.ErrExist) {
		l, _ := dir.ReadLeg(id, e.Seat)
		return &refusal.Refusal{Why: fmt.Sprintf("your leg of exchange %s is already settled %s", id, l.State), Step: Step(e.Up(), "tell %s anything more")}
	}
	if err == nil {
		e.event(dir, taskdir.Event{Kind: taskdir.EventExchangeSettled, Seat: e.Seat, Exchange: id, Detail: string(taskdir.LegReplied)})
		store.WakeWatch(e.Home)
	}
	return err
}

// LegTrace is one leg of a traced exchange: its seat, and how it settled, or open.
type LegTrace struct {
	Seat  string    `json:"seat"`
	State string    `json:"state"`
	At    time.Time `json:"at,omitzero"`
	Reply string    `json:"reply,omitempty"`
	Why   string    `json:"why,omitempty"`
}

// LegOpen is the state of a leg its seat has not settled.
const LegOpen = "open"

// ExchangeTrace is an exchange as munsu exchange trace shows it. Text and each Reply are
// seat-authored.
type ExchangeTrace struct {
	ID string `json:"id"`
	// Root, Parent and Depth place a child in its chain; Budget is its chain's, set by the root,
	// and Left what the chain has left of it.
	Root     string         `json:"root,omitempty"`
	Parent   string         `json:"parent,omitempty"`
	Depth    int            `json:"depth,omitempty"`
	Budget   int            `json:"budget,omitempty"`
	Left     *int           `json:"left,omitempty"`
	From     string         `json:"from"`
	Return   taskdir.Return `json:"return"`
	Opened   time.Time      `json:"opened"`
	Deadline time.Time      `json:"deadline,omitzero"`
	Closed   bool           `json:"closed"`
	Text     string         `json:"text"`
	Legs     []LegTrace     `json:"legs"`
}

// Pending are the seats of x whose legs are open.
func (x ExchangeTrace) Pending() []string {
	var out []string
	for _, l := range x.Legs {
		if l.State == LegOpen {
			out = append(out, l.Seat)
		}
	}
	return out
}

// TraceExchange traces exchange xid of task id, or with xid "" every exchange of it, closed
// ones too, oldest first. A task that is not live is read from its newest stopped record. A
// seat traces only the exchanges it opened, as only it hears their replies.
func TraceExchange(e Env, id, xid string) ([]ExchangeTrace, error) {
	if e.Seat != "" && id != e.Task {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s traces only the exchanges it opened in task %[1]s", e.Task, e.Seat), Step: "run munsu exchange trace " + e.Task}
	}
	dir, err := exchangeDir(e, id)
	if err != nil {
		return nil, err
	}
	ids := []string{xid}
	if xid == "" {
		if ids, err = dir.ExchangeIDs(true); err != nil {
			return nil, err
		}
	} else if !taskdir.IsMail(xid) {
		return nil, noExchange(id, xid)
	}
	xs, err := Traces(dir, ids)
	if xid != "" && errors.Is(err, fs.ErrNotExist) {
		return nil, noExchange(id, xid)
	}
	if e.Seat != "" {
		xs = slices.DeleteFunc(xs, func(x ExchangeTrace) bool { return x.From != e.Seat })
		if xid != "" && err == nil && len(xs) == 0 {
			return nil, noExchange(id, xid)
		}
	}
	return xs, err
}

func noExchange(id, xid string) error {
	return &refusal.Refusal{Why: fmt.Sprintf("task %s has no exchange %s", id, xid), Step: "list its exchanges with munsu exchange trace " + id}
}

// exchangeDir is the dir of task id's exchanges: the live task's, else its newest record's.
func exchangeDir(e Env, id string) (taskdir.Dir, error) {
	t, err := Load(e, id)
	if err == nil {
		return t.dir, nil
	}
	if !errors.As(err, new(*store.NoTask)) {
		return "", err
	}
	rec, rerr := Stopped(e, id)
	switch {
	case rerr != nil:
		return "", rerr
	case rec == nil:
		return "", err
	}
	return rec.dir, nil
}

// Traces reads exchanges ids of dir with their legs, oldest first; a missing one is
// fs.ErrNotExist.
func Traces(dir taskdir.Dir, ids []string) ([]ExchangeTrace, error) {
	out := []ExchangeTrace{}
	for _, id := range ids {
		x, err := dir.ReadExchange(id)
		if err == nil && x.ID != id {
			err = fmt.Errorf("exchange %s: its id does not match its dir", id)
		}
		var legs map[string]taskdir.Leg
		if err == nil {
			legs, err = dir.Legs(x)
		}
		var closed bool
		if err == nil {
			closed, err = dir.IsClosed(id)
		}
		root := x
		if err == nil && x.Root != "" {
			root, err = dir.ReadExchange(x.Root)
		}
		var left *int
		if err == nil && root.Budget > 0 {
			left = new(int)
			*left, err = dir.Left(root)
		}
		if err != nil {
			return out, err
		}
		xt := ExchangeTrace{ID: x.ID, Root: x.Root, Parent: x.Parent, Depth: x.Depth, Budget: root.Budget, Left: left,
			From: x.From, Return: x.Return, Opened: x.Opened, Deadline: x.Deadline, Closed: closed, Text: x.Text, Legs: []LegTrace{}}
		for _, s := range x.To {
			lt := LegTrace{Seat: s, State: LegOpen}
			if l, ok := legs[s]; ok {
				lt = LegTrace{Seat: s, State: string(l.State), At: l.At, Reply: l.Text, Why: l.Why}
			}
			xt.Legs = append(xt.Legs, lt)
		}
		out = append(out, xt)
	}
	// Opened is to the second, so in a tie the depth puts a parent before its child, then the id.
	slices.SortFunc(out, func(a, b ExchangeTrace) int {
		return cmp.Or(a.Opened.Compare(b.Opened), cmp.Compare(a.Depth, b.Depth), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}
