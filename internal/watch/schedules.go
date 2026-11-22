package watch

import (
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/task"
)

func (w *watcher) schedules() {
	start := w.sys.startSchedule
	if start == nil {
		start = schedule.TaskStarter(w.e)
	}
	schedule.Engine{Home: w.e.Home, Now: w.sys.now, Start: start, Live: func(id string) bool { return task.IsTask(w.e.Home, id) }, Log: w.log}.Pass(w.ctx)
}
