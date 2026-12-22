package api

import (
	"net/http"

	"github.com/minhtri2710/munsu/internal/task"
)

// cost serves what headless runs spent across runs, as task.Cost reads it for the workbench's
// cost page: totals, groups and each run with its budget, unknown spend counted apart from zero.
func (s *server) cost(w http.ResponseWriter, r *http.Request) {
	f, err := task.ParseCost(r.URL.Query())
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	rep, err := task.Cost(task.Env{Home: s.home}, f, s.now())
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	send(w, http.StatusOK, rep)
}
