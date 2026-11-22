package watch

import (
	"context"

	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/task"
)

func (w *watcher) schedules() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.job("schedules", key{kind: "schedules"}, func() {
		e := w.e
		start := w.sys.startSchedule
		if start == nil {
			start = schedule.TaskStarter(e)
		}
		schedule.Engine{Home: e.Home, Now: w.sys.now, Start: func(ctx context.Context, s schedule.Spec, id string) (err error) {
			w.off(func() { err = start(ctx, s, id) })
			return err
		}, Live: func(id string) bool { return task.IsTask(e.Home, id) }, Log: w.log}.Pass(w.ctx)
	})
}
