package task

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// ExchangeOpts is an exchange to open: To are 1 to taskdir.MaxLegs seats of one task, each
// asked Text once; Within, when set, is how long they have to reply.
type ExchangeOpts struct {
	To     []string
	Text   string
	Return taskdir.Return
	Within time.Duration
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
	x.From = taskdir.Lead
	if e.Seat != "" && e.Task == id {
		x.From = e.Seat
	}
	x.Opened = e.Sys.now().UTC().Round(time.Second)
	if o.Within > 0 {
		x.Deadline = x.Opened.Add(o.Within)
	}
	if err := t.dir.OpenExchange(x); err != nil {
		return taskdir.Exchange{}, err
	}
	e.event(t.dir, taskdir.Event{Kind: taskdir.EventExchangeOpened, Seat: x.From, Exchange: x.ID, Detail: strings.Join(x.To, " ")})
	var errs []error
	for _, s := range x.To {
		if _, err := Send(e, id+"/"+s, []byte(exchangeAsk(x)), false, false); err != nil {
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

// exchangeAsk is the message each leg's seat gets: the exchange's line, then the question.
func exchangeAsk(x taskdir.Exchange) string {
	by := "no deadline"
	if !x.Deadline.IsZero() {
		by = "by " + x.Deadline.Format(time.RFC3339)
	}
	return fmt.Sprintf("[exchange %s; reply once, %s, with munsu exchange reply %[1]s -m TEXT]\n%s\n", x.ID, by, x.Text)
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
	dir := placeOf(e.Home, e.Task).dir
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
	}
	return err
}
