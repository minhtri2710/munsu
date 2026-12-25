package formula

import (
	"os"
	"testing"

	"github.com/minhtri2710/munsu/internal/task"
)

// TestRunCap: a step over max_run_tasks waits in the queue and says who holds the slots, tells the
// lead nothing and holds back no other task; a slot freed starts it, and a new attempt needs one too.
func TestRunCap(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n  - {id: c, needs: [a], brief: c}\n")
	other := func(id string) {
		t.Helper()
		noErr(t, task.EnqueueBatch(m.e, "p", "", []task.QueueTask{{TaskRef: task.TaskRef{ID: id, UUID: task.NewUUID()}, Brief: "x"}}))
		m.pump()
		if !task.IsTask(m.e.Home, id) {
			t.Fatalf("%s waits for a slot of a run it is not of", id)
		}
	}
	m.e.Config.MaxRunTasks = 1
	m.deliver("a", "a.txt", "a\n")
	m.want("b", StateRunning)
	m.want("c", StatePending, "max_run_tasks 1, with step b live")
	other("one")
	m.wantTold()

	_, err := task.Stop(t.Context(), m.e, m.step("b").Task, task.StopOpts{Discard: true})
	noErr(t, err)
	m.pump()
	m.want("b", StateFailed)
	m.want("c", StateRunning)
	_, err = Retry(m.e, m.id, "b", "", "")
	noErr(t, err)
	m.pump()
	m.want("b", StatePending, "with step c live")

	// While the run's tasks cannot be counted, none of its steps start.
	p := m.dir("c").TaskYAML()
	was, err := os.ReadFile(p)
	noErr(t, err)
	noErr(t, os.WriteFile(p, append(was, "budgets: [\n"...), 0o600))
	m.e.Config.MaxRunTasks = 2
	other("two")
	q, err := task.Queue(m.e)
	if noErr(t, err); len(q) != 1 || len(q[0].Blocked) != 1 {
		t.Fatalf("queued %+v, want b alone, blocked", q)
	}
	noErr(t, os.WriteFile(p, was, 0o600))
	m.pump()
	m.want("b", StateRunning)

	// Another run has slots of its own.
	m.e.Config.MaxRunTasks = 1
	r, err := Instantiate(m.e, "f", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	noErr(t, err)
	m.id = r.ID
	m.pump()
	m.want("a", StateRunning)
}
