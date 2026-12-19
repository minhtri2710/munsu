package task

import (
	"errors"
	"regexp"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
)

// TestNoticeKey pins every key form munsu writes, which names a notice's file and dedups it
// across watcher restarts: each renders to its bytes, and parses back to the same kind rules,
// task, seat and bytes. hooks and seated are the remote rules of its kind; only attention and
// held need the Human.
func TestNoticeKey(t *testing.T) {
	t.Parallel()
	by, about := &Task{ID: "t1", UUID: "u1", Layout: &layout.Layout{}}, &Task{ID: "t2", UUID: "u2"}
	const u, h = "11111111-1111-4111-8111-111111111111", "abcdef012345"
	boom := errors.New("boom") // its sha256 starts 81f52337ebb4
	for _, c := range []struct {
		key           NoticeKey
		want          string
		hooks, seated bool
	}{
		{by.NoticeKey(NoticeExit, "soldier-1", 2), "exit_t1_u1_soldier-1_2", true, true},
		{by.NoticeKey(NoticeAttention, "soldier-1", 2, int64(1700000000000000000)), "attention_t1_u1_soldier-1_2_1700000000000000000", true, true},
		{by.NoticeKey(NoticeAttentionExited, "soldier-1", 2), "attention_t1_u1_soldier-1_2_exit", true, true},
		{by.NoticeKey(NoticeAttentionUnrecorded, "soldier-1", 2, "trust_gate"), "attention_t1_u1_soldier-1_2_trust_gate_unrecorded", true, true},
		{by.NoticeKey(NoticeAnswered, "soldier-1", 2, int64(1700000000000000000)), "answered_t1_u1_soldier-1_2_1700000000000000000", true, true},
		{by.NoticeKey(NoticeSilent, "soldier-1", 2, int64(1700000000)), "silent_t1_u1_soldier-1_2_1700000000", true, true},
		{by.NoticeKey(NoticeFailed, "soldier-1", 2), "failed_t1_u1_soldier-1_2", true, true},
		{by.NoticeKey(NoticeUncertain, "soldier-1", 2), "uncertain_t1_u1_soldier-1_2", true, true},
		{by.NoticeKey(NoticeStuck, "soldier-1", 2), "stuck_t1_u1_soldier-1_2", false, true},
		{by.NoticeKey(NoticeUndelivered, "soldier-1", 2, h), "undelivered_t1_u1_soldier-1_2_" + h, true, true},
		{by.NoticeKey(NoticeUndelivered, "soldier-1", 2, u), "undelivered_t1_u1_soldier-1_2_" + u, true, true},
		{by.NoticeKey(NoticeUndeliveredEnded, "soldier-1", 2, h), "undelivered_t1_u1_soldier-1_2_" + h + "_end", true, true},
		{by.NoticeKey(NoticeUndeliveredHeld, "soldier-1", 2, h, int64(1700000000000000000)), "undelivered_t1_u1_soldier-1_2_" + h + "_held_1700000000000000000", true, true},
		{by.NoticeKey(NoticeUndeliveredStopped, "soldier-1"), "undelivered_t1_u1_soldier-1_stop", true, true},
		{by.NoticeKey(NoticeHeld, "soldier-1", u), "held_t1_u1_soldier-1_" + u, true, true},
		{by.NoticeKey(NoticeSpawn, "soldier-1", 2), "spawn_t1_u1_soldier-1_2", true, true},
		{by.NoticeKey(NoticeDecide, "", 1), "decide_t1_u1_1", true, false},
		{by.NoticeKey(NoticeStalled, "", 1), "stalled_t1_u1_1", true, false},
		{by.NoticeKey(NoticeCouncil, "", 1), "council_t1_u1_1", true, false},
		{by.CloseKey(2, "deadbeef"), "close_t1_u1_r2_deadbeef", true, false},
		{by.NoticeKey(NoticeRefusedMail, "lead", u), "refused_t1_u1_lead_mail_" + u, false, true},
		{by.NoticeKey(NoticeRefused, "soldier-1", u), "refused_t1_u1_soldier-1_" + u, false, true},
		{by.NoticeKey(NoticeLate, "reviewer-1.r1", u), "late_t1_u1_reviewer-1.r1_" + u, false, true},
		{by.NoticeKey(NoticeHandin, "soldier-1", u), "handin_t1_u1_soldier-1_" + u, false, true},
		{by.NoticeKey(NoticeRetrying, "soldier-1", u), "retrying_t1_u1_soldier-1_" + u, false, true},
		{by.NoticeKey(NoticeSpawned, "captain-1", u), "spawned_t1_u1_captain-1_" + u, false, true},
		{by.NoticeKey(NoticeStarted, "captain-1", u), "started_t1_u1_captain-1_" + u, false, true},
		{by.NoticeKey(NoticeManaged, "captain-1", u), "managed_t1_u1_captain-1_" + u, false, true},
		{by.NoticeKey(NoticeStopped, ""), "stopped_t1_u1", false, false},
		{by.NoticeKey(NoticeExchange, "soldier-1", u), "exchange_t1_u1_soldier-1_" + u, false, true},
		{by.NoticeKey(NoticeExchangeAll, "lead", u), "exchange_t1_u1_lead_" + u + "_all", false, true},
		{by.FailKey(about, "t2", u, "soldier-1", 3, 4, boom), "spawn_t2_u2_soldier-1_3", true, true},
		{by.FailKey(about, "t2", u, "", 0, 4, boom), "close_t2_u2_r4_81f52337ebb4", true, false},
		{by.FailKey(nil, "t2", u, "soldier-1", 0, 4, boom), "close_t1_u1_t2_" + u + "_soldier-1_81f52337ebb4", true, false},
		{by.FailKey(nil, "t2", u, "", 0, 4, boom), "close_t1_u1_t2_" + u + "_81f52337ebb4", true, false},
	} {
		got := c.key.String()
		k, ok := ParseNoticeKey(got)
		human := k.Kind.String() == "attention" || k.Kind.String() == "held"
		if got != c.want || !ok || k.String() != got || k.Kind.Hooks() != c.hooks || k.Kind.Seated() != c.seated || k.Kind.NeedsHuman() != human ||
			c.key.Kind.NeedsHuman() != human || k.Kind.String() != c.key.Kind.String() || k.ID != c.key.ID || k.UUID != c.key.UUID || k.Seat != c.key.Seat {
			t.Errorf("%q: got %q, parsed %+v %v; want %q, hooks %v, seated %v, needs the Human %v", c.want, got, k, ok, c.want, c.hooks, c.seated, human)
		}
	}
	for kind, want := range map[string]string{"-Build!": `^uild_t1_u1_[0-9a-f]{12}$`, "": `^notice_t1_u1_[0-9a-f]{12}$`} {
		got := by.Route(Env{}, []plugin.Notice{{Plugin: "p", Kind: kind, Text: "x"}})[0].Key.String()
		k, ok := ParseNoticeKey(got)
		if !regexp.MustCompile(want).MatchString(got) || !ok || k.String() != got || k.Kind.Hooks() || k.Kind.Seated() {
			t.Errorf("plugin kind %q: %q, parsed %+v %v", kind, got, k, ok)
		}
	}
	for name, ok := range map[string]bool{"exit_t1": false, "exit_t1_u1": false, "exit_t1_u1_soldier-1": true, "decide_t1_u1": true} {
		if _, got := ParseNoticeKey(name); got != ok {
			t.Errorf("ParseNoticeKey(%q) ok %v, want %v", name, got, ok)
		}
	}
}
