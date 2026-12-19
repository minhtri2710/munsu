package task

import "testing"

func TestLeadOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, seat, err string
		run             func(e Env) error
	}{
		{"hold in a seat", "soldier-1", "munsu hold runs only from the lead, never in a seat; ask the lead with munsu send lead TEXT", func(e Env) error { return Hold(e, "t1/soldier-1", true) }},
		{"hold from the lead", "", "", func(e Env) error { return Hold(e, "t1/soldier-1", true) }},
		{"release in a seat", "soldier-1", "munsu release runs only from the lead, never in a seat; ask the lead with munsu send lead TEXT", func(e Env) error {
			_, err := Release(e, "t1/soldier-1")
			return err
		}},
		{"release from the lead", "", "", func(e Env) error {
			_, err := Release(e, "t1/soldier-1")
			return err
		}},
		{"terminal in a seat", "soldier-1", "a seat's terminal is the lead's alone, never a seat's; ask the lead with munsu send lead TEXT", func(e Env) error {
			_, err := OpenTerminal(e, "t1/soldier-1")
			return err
		}},
		{"terminal from the lead", "", "", func(e Env) error {
			_, err := OpenTerminal(e, "t1/soldier-1")
			return err
		}},
		{"terminal of no seat address", "", "is not a seat address <task>/<seat>; pick the seat from munsu ls", func(e Env) error {
			_, err := OpenTerminal(e, "t1")
			return err
		}},
		{"terminal of a seat the task lacks", "", "task t1 has no seat nobody; list its seats with munsu ls t1", func(e Env) error {
			_, err := OpenTerminal(e, "t1/nobody")
			return err
		}},
		{"terminal of the lead", "", "task t1 has no seat lead", func(e Env) error {
			_, err := OpenTerminal(e, "t1/lead")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			e := f.e
			if tc.seat != "" {
				e.Task, e.Seat = "t1", tc.seat
			}
			want(t, tc.run(e), tc.err)
		})
	}
}
