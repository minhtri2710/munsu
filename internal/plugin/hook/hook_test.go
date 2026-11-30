package hook

import (
	"slices"
	"testing"
)

func TestHookRulesAndEvents(t *testing.T) {
	names := Names()
	if !slices.Equal(names, []string{"start", "done", "tick", "delivery", "notice", "stop", "doctor", "worktree"}) {
		t.Fatalf("Names() = %v", names)
	}
	if h, ok := Named("start"); !ok || h != Start || h.String() != "start" || h.IsCommand() {
		t.Fatalf("Named(start) = %v %v", h, ok)
	}
	if _, ok := Named("unknown"); ok {
		t.Fatal("Named(unknown) succeeded")
	}

	if Start.Fail() != Closed || Done.Fail() != Retry || Tick.Fail() != Open || Worktree.Fail() != Closed {
		t.Fatal("unexpected Fail modes")
	}
	if !Tick.Repeats() || !Delivery.Repeats() || Start.Repeats() || Notice.Repeats() {
		t.Fatal("unexpected Repeats flags")
	}
	if !Start.Allows("notices") || Notice.Allows("notices") || Delivery.Allows("notices") {
		t.Fatal("unexpected notices allowance")
	}
	if !Delivery.Allows("status") || !Delivery.Allows("complete") || Delivery.Allows("then") {
		t.Fatal("unexpected delivery field allowances")
	}
	cmd := Command("land")
	if !cmd.IsCommand() || !cmd.Allows("then") || !cmd.Allows("ok") || cmd.Allows("status") {
		t.Fatalf("unexpected command rules for %v", cmd)
	}

	if got := Start.Event("u1", "create"); got != "u1/start/create" {
		t.Errorf("Event = %q", got)
	}
	ev := Worktree.CallEvent("u1", "soldier-1", "acquire")
	if ev != "u1/worktree/soldier-1.acquire" {
		t.Errorf("CallEvent = %q", ev)
	}
	if got := Worktree.Call(ev, false); got != "acquire" {
		t.Errorf("Call(false) = %q", got)
	}
	if got := Worktree.Call(ev, true); got != "soldier-1.acquire" {
		t.Errorf("Call(true) = %q", got)
	}
	if got := Start.Call(Start.Event("u1", "create"), false); got != "" {
		t.Errorf("Start.Call = %q, want empty", got)
	}
}
