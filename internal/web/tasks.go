package web

import (
	"maps"
	"net/http"
	"slices"

	"github.com/minhtri2710/munsu/internal/task"
)

// taskRow is one live task as the list shows it.
type taskRow struct {
	ID, Project, Layout, Host, Parent, State string
	// Unreviewed is the sha of a hand-in no round reviews.
	Unreviewed string
}

type taskList struct {
	Tasks   []taskRow
	Skipped int
	// Projects are config.yaml's projects, which the start form offers; none when it does not load.
	Projects []string
}

// tasks lists the live tasks from the same scan the API's task list reads.
func (s *server) tasks(w http.ResponseWriter, r *http.Request) {
	ts, bad, err := task.Scan(task.Env{Home: s.cfg.Home})
	if err != nil {
		s.cfg.Log.Printf("web: scan tasks: %v", err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Tasks", "The task list did not load; see munsu serve logs."))
		return
	}
	list := taskList{Tasks: make([]taskRow, 0, len(ts)), Skipped: len(bad)}
	for _, t := range ts {
		row := taskRow{ID: t.ID, Project: t.Project, Layout: t.Layout.Name, Host: t.Host, Parent: t.Parent, State: "live"}
		row.Unreviewed, _ = t.Unreviewed()
		list.Tasks = append(list.Tasks, row)
	}
	if r.Header.Get("HX-Request") == "" {
		if e, err := s.cfg.Load(); err == nil && e.Config != nil {
			list.Projects = slices.Sorted(maps.Keys(e.Config.Projects))
		}
	}
	s.render(w, r, http.StatusOK, tasksPage(list))
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
