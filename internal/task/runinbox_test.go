package task

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestRunInbox: a wait of the lead lasts while a formula run moves, with no task live, and ends on
// that run's mail: again while it is unacked, also once the run ended, and no more once it is.
func TestRunInbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := NewUUID()
	in, _ := RunInbox(f.e.Home, id)
	active := f.e.Home.FormulaRuns(".active", id)
	for _, d := range []string{filepath.Dir(active), in} {
		noErr(t, os.MkdirAll(d, 0o700))
	}
	noErr(t, os.WriteFile(active, nil, 0o600))
	wait := func(peek bool, timeout time.Duration) []Message {
		t.Helper()
		msgs, err := WaitInbox(f.e, "", "", false, peek, timeout, time.Millisecond)
		if noErr(t, err); len(msgs) != 1 || msgs[0].Task != id || msgs[0].Compact().Kind != KindNotice {
			t.Fatalf("messages %+v", msgs)
		}
		return msgs
	}
	if _, err := WaitInbox(f.e, "", "", false, true, 0, time.Millisecond); !errors.Is(err, ErrNoMessage) {
		t.Fatalf("a wait on a run that moves: %v", err)
	}
	post := func(name string) {
		noErr(t, taskdir.Dir(f.e.Home.FormulaRuns(id)).Put(in, name, taskdir.Message("munsu", taskdir.Lead, false, []byte("x\n")), time.Now()))
	}
	time.AfterFunc(20*time.Millisecond, func() { post("run_1") })
	wait(true, time.Minute)
	msgs := wait(true, 0)
	acked, err := Ack(f.e, "", "", []string{msgs[0].ID})
	if noErr(t, err); len(acked) != 1 {
		t.Fatalf("acked %+v", acked)
	}
	if _, err := WaitInbox(f.e, "", "", false, true, 0, time.Millisecond); !errors.Is(err, ErrNoMessage) {
		t.Fatalf("a wait once all is acked: %v", err)
	}
	post("run_2")
	noErr(t, os.Remove(active))
	wait(false, 0)
	if _, err := WaitInbox(f.e, "", "", false, true, time.Minute, time.Millisecond); !errors.Is(err, ErrNoLive) {
		t.Fatalf("a wait on a run that ended with its mail read: %v", err)
	}
	if msgs, err := Inbox(f.e, "", "", true, true); err != nil || len(msgs) != 2 {
		t.Fatalf("all mail %+v: %v", msgs, err)
	}
	post("run_3")
	// Mail of a run whose chat cannot be read is given to nobody.
	noErr(t, os.Symlink("elsewhere", runChat(f.e.Home, id)))
	if msgs, err := Inbox(f.e, "", "", false, false); err == nil {
		t.Fatalf("a run whose chat cannot be read gave %+v", msgs)
	}
	noErr(t, os.Remove(runChat(f.e.Home, id)))
	if msgs, err := Inbox(f.e, "", "", false, true); err != nil || len(msgs) != 1 {
		t.Fatalf("a run no chat leads gave %+v: %v", msgs, err)
	}
	// Nor is mail of a chat whose record cannot be read, while that of a chat that is gone is anyone's.
	chat := NewUUID()
	noErr(t, os.WriteFile(runChat(f.e.Home, id), []byte(chat), 0o600))
	noErr(t, os.MkdirAll(f.e.Home.Chats(chat), 0o700))
	noErr(t, os.WriteFile(f.e.Home.Chats(chat, "chat.yaml"), []byte("id: ["), 0o600))
	if msgs, err := Inbox(f.e, "", "", false, true); err != nil || len(msgs) != 0 {
		t.Fatalf("a chat whose record cannot be read gave %+v: %v", msgs, err)
	}
	noErr(t, os.RemoveAll(f.e.Home.Chats(chat)))
	if msgs, err := Inbox(f.e, "", "", false, true); err != nil || len(msgs) != 1 {
		t.Fatalf("a chat that is gone gave %+v: %v", msgs, err)
	}
	noErr(t, os.Remove(runChat(f.e.Home, id)))
	seat := f.e
	tk, err := f.start("t1")
	noErr(t, err)
	seat.Task, seat.Seat = tk.ID, "soldier-1"
	if msgs, err := Inbox(seat, "", "", true, true); err != nil || len(msgs) != 0 {
		t.Fatalf("a seat read %+v: %v", msgs, err)
	}
}
