package task

import (
	"strings"
	"testing"
)

// TestStopLines: a stop's lines and a dry run's come from one list, Switched only on the real one.
func TestStopLines(t *testing.T) {
	r := StopResult{Stopped: []string{"kid"}, Deleted: []Deleted{deleted("feat", "abc", "/r")}, Reparented: map[string]string{"kid2": "lead"},
		Unread: []Unread{{Seat: "t1/soldier-1", Inbox: "/in"}}, Stuck: []string{"next"}, Switched: "switched the primary /r from feat to main"}
	for _, tc := range []struct {
		dry  bool
		want []string
	}{
		{false, []string{"kid|stopped with its parent", "|deleted branch feat", "|switched the primary", "kid2|handed to lead", "next|is queued behind it and never starts", "|t1/soldier-1 never read"}},
		{true, []string{"kid|would stop with its parent", "|would delete branch feat", "kid2|would be handed to lead", "next|is queued behind it and would never start", "|t1/soldier-1 would never read"}},
	} {
		ls := r.Lines(tc.dry)
		if len(ls) != len(tc.want) || !ls[0].Child || !ls[len(ls)-1].Warn {
			t.Fatalf("dry %v: lines %+v", tc.dry, ls)
		}
		for i, w := range tc.want {
			subject, text, _ := strings.Cut(w, "|")
			if ls[i].Subject != subject || !strings.HasPrefix(ls[i].Text, text) {
				t.Errorf("dry %v line %d: %+v, want %q", tc.dry, i, ls[i], w)
			}
		}
	}
}
