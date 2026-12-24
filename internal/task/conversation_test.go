package task

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestConversation: a seat's page and latest turn come from its session file, with every text
// redacted, and a seat with no readable file says why.
func TestConversation(t *testing.T) {
	t.Parallel()
	f, tk := forkRig(t, "git-worktree")
	var c Transcripts
	const key = "ghp_0123456789abcdefghij"
	line := func(v any) string {
		b, err := json.Marshal(v)
		noErr(t, err)
		return string(b)
	}
	path := filepath.Join(filepath.Dir(f.e.Home.Root), ".claude", "projects", "-x", seatOf(f, tk, "soldier-1").Session+".jsonl")
	noErr(t, os.WriteFile(path, []byte(strings.Join([]string{
		line(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"content": "use " + key}}),
		line(map[string]any{"type": "assistant", "uuid": "a1", "parentUuid": "u1", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"env": map[string]any{"API_TOKEN": "s3cretvalue9"}}},
			map[string]any{"type": "text", "text": "ghp_\x1b[1m0123456789abcdefghij " + strings.Repeat("a ", saidMax)},
		}}}),
		line(map[string]any{"type": "user", "uuid": "r1", "parentUuid": "a1", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": strings.Repeat("x\n", (toolMax+redactSlack-10)/2) + "password=" + key},
		}}}),
	}, "\n")+"\n"), 0o600))
	lead := tk.SeatDir(taskdir.Lead)
	noErr(t, os.MkdirAll(tk.SeatDir("soldier-1").Inbox(), 0o700))
	noErr(t, os.MkdirAll(lead.Inbox(), 0o700))
	noErr(t, os.WriteFile(filepath.Join(tk.SeatDir("soldier-1").Inbox(), NewUUID()), taskdir.Message("lead", "t1/soldier-1", false, []byte("token: "+key)), 0o600))
	noErr(t, os.WriteFile(filepath.Join(lead.Inbox(), NewUUID()), taskdir.Message("t1/soldier-1", "t1/lead", false, []byte("done it")), 0o600))
	noErr(t, os.WriteFile(filepath.Join(lead.Inbox(), NewUUID()), taskdir.Message("t1/other-1", "t1/lead", false, []byte("not yours")), 0o600))

	p, err := c.Page(f.e, "t1", "soldier-1", "", "")
	noErr(t, err)
	out := line(p)
	for _, secret := range []string{key, "s3cretvalue9", "0123456789abcdefghij", "not yours"} {
		if strings.Contains(out, secret) {
			t.Errorf("page holds %q", secret)
		}
	}
	for _, want := range []string{"env.API_TOKEN: [redacted]", "done it", `"cut":true`} {
		if !strings.Contains(out, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if turn, err := TurnOf(f.e, "t1", "soldier-1"); err != nil || turn != (Turn{ID: "u1", State: harness.TurnRunning}) {
		t.Errorf("turn: %+v %v", turn, err)
	}
	if _, err := c.Page(f.e, "t1", "soldier-1", "", "0000000000000000:u1"); err == nil {
		t.Error("a cursor of another conversation was taken")
	}
	noErr(t, os.Remove(path))
	p, err = c.Page(f.e, "t1", "soldier-1", tk.UUID, "")
	noErr(t, err)
	if p.Unavailable == nil || !p.Unavailable.Terminal || len(p.Cards) != 2 {
		t.Errorf("no file: %+v", p)
	}
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness), 0o600))
	p, err = c.Page(f.e, "t1", "soldier-1", "", "")
	noErr(t, err)
	if p.Unavailable == nil || !strings.Contains(p.Unavailable.Why, "cannot read") {
		t.Errorf("another harness: %+v", p.Unavailable)
	}
	if turn, err := TurnOf(f.e, "t1", "soldier-1"); err != nil || turn != (Turn{State: harness.TurnUnknown}) {
		t.Errorf("turn of another harness: %+v %v", turn, err)
	}
}
