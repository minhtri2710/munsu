package task

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/refusal"
)

// SeatCapabilities is what munsu can do with one seat's harness in the mode its role runs in, and
// which run of the seat that is: the task's uuid and the seat's generation. It reads the adapter
// as it is defined now, which a seat spawned before an edit of its file did not start with.
type SeatCapabilities struct {
	Task         string               `json:"task"`
	UUID         string               `json:"uuid"`
	Seat         string               `json:"seat"`
	Gen          int                  `json:"gen"`
	Harness      string               `json:"harness"`
	Mode         string               `json:"mode"`
	Capabilities []harness.Capability `json:"capabilities"`
}

// SeatCapabilities reads seat name's harness from its seat.yaml and its mode from its role.
func (t *Task) SeatCapabilities(e Env, name string) (SeatCapabilities, error) {
	_, r, err := t.role(name)
	if err != nil {
		return SeatCapabilities{}, err
	}
	s, err := t.seat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return SeatCapabilities{}, &refusal.Refusal{Why: "seat " + t.tag(name) + " was never spawned, so no harness is recorded for it", Step: "list the task's seats with munsu ls " + t.ID}
	}
	if err != nil {
		return SeatCapabilities{}, err
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return SeatCapabilities{}, err
	}
	if r.Headless && !a.SupportsHeadless() {
		return SeatCapabilities{}, &refusal.Refusal{Why: fmt.Sprintf("seat %s runs headless, and harness %s has no headless block now", t.tag(name), a.Name), Step: "restore the adapter's headless block"}
	}
	return SeatCapabilities{Task: t.ID, UUID: t.UUID, Seat: name, Gen: s.Gen, Harness: a.Name, Mode: harness.ModeOf(r.Headless), Capabilities: a.Capabilities(r.Headless)}, nil
}
