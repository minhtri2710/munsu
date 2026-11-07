// Package refusal is a refusal as a value: why munsu refuses, and the step to take instead. The
// lead reads both; a seat reads only the why, since every other step is the lead's.
package refusal

import (
	"errors"
	"strings"
)

// Refusal is why munsu refuses, and the step to take instead, "" for none. Own is the step when
// the requesting seat runs it itself, such as munsu stop of a descendant under its can_manage
// stop, so the seat's answer keeps it in place of asking up. Cause is the error it refuses for,
// if any.
type Refusal struct {
	Why, Step, Own string
	Cause          error
}

func (r *Refusal) Error() string {
	if r.Step == "" {
		return r.Why
	}
	return r.Why + "; " + r.Step
}

func (r *Refusal) Unwrap() error { return r.Cause }

// Lead is err led by lead, with step after err's own: a Refusal whose why is lead then the why
// of the Refusal err holds when err's text starts with that refusal's, as a join's does, else
// lead then err's text. Its text is lead, err's text, then "; " and step.
func Lead(lead string, err error, step string) *Refusal {
	r := &Refusal{Why: lead + err.Error(), Step: step, Cause: err}
	var in *Refusal
	if errors.As(err, &in) {
		rest, ok := strings.CutPrefix(err.Error(), in.Error())
		switch {
		case !ok:
		case in.Step == "":
			r.Why, r.Own = lead+in.Why+rest, in.Own
		default:
			r.Why, r.Own, r.Step = lead+in.Why, in.Own, strings.TrimSuffix(in.Step+rest+"; "+step, "; ")
		}
	}
	return r
}

// Reason is err as a seat reads it: the why of the outermost Refusal err holds, with that
// refusal's own step, when err's text starts with that refusal's, else err's text. A Refusal
// wrapped behind an fmt.Errorf prefix is so returned whole, step included, so a wrapper on a
// seat's path uses Lead.
func Reason(err error) (why, own string) {
	var r *Refusal
	if errors.As(err, &r) && strings.HasPrefix(err.Error(), r.Error()) {
		return r.Why, r.Own
	}
	return err.Error(), ""
}
