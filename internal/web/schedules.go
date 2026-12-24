package web

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/task"
)

type scheduleRow struct {
	schedule.Entry
	TaskHref string
}

type removeConfirm struct{ Name, Version string }

func localFire(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return when(t)
}

func (s *server) schedules(w http.ResponseWriter, r *http.Request) {
	s.showSchedules(w, r, 200, schedule.Spec{}, nil)
}

func (s *server) showSchedules(w http.ResponseWriter, r *http.Request, status int, spec schedule.Spec, problem *outcome) {
	h := s.cfg.Home
	entries, err := schedule.List(h, time.Now())
	if err != nil {
		s.render(w, r, 500, errorPage("Schedules", "Could not list schedules; check the home with munsu doctor."))
		return
	}
	rows := make([]scheduleRow, 0, len(entries))
	for _, entry := range entries {
		row := scheduleRow{Entry: entry}
		if entry.LastTask != "" && task.ValidateID(entry.LastTask) == nil {
			records, _ := task.Records(task.Env{Home: h}, entry.LastTask)
			if len(records) > 0 || task.IsTask(h, entry.LastTask) {
				row.TaskHref = "/tasks/" + entry.LastTask
			}
		}
		rows = append(rows, row)
	}
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, status, scheduleList(rows))
		return
	}
	var projects []string
	if e, err := s.cfg.Load(); err == nil {
		projects = slices.Sorted(maps.Keys(e.Config.Projects))
	}
	s.render(w, r, status, schedulesPage(rows, projects, spec, problem))
}

func (s *server) addSchedule(w http.ResponseWriter, r *http.Request) {
	const title, back = "Add schedule", "/schedules"
	if !s.form(w, r, title, back) {
		return
	}
	e, ok := s.env(w, r, title, back, &warnings{})
	if !ok {
		return
	}
	spec := schedule.Spec{Name: field(r, "name"), Cron: field(r, "cron"), Project: field(r, "project"), Layout: field(r, "layout"), Harness: field(r, "harness"), Brief: r.PostForm.Get("brief"), Paused: r.PostForm.Has("paused")}
	// The agent above munsu serve is not the one who fills in the form.
	spec, err := schedule.Add(e, spec, task.StartOpts{Unattended: "fill in Harness"})
	if err != nil {
		status, o := 400, bad(err.Error(), "correct the fields and add the schedule again")
		if errors.Is(err, fs.ErrExist) {
			status, o = 409, bad("schedule "+spec.Name+" already exists", "choose another name")
		} else if errors.As(err, new(*fs.PathError)) {
			status, o = s.internal(r, title, err)
		}
		if r.Header.Get("HX-Request") == "" {
			s.showSchedules(w, r, status, spec, &o)
			return
		}
		s.respond(w, r, status, title, back, o)
		return
	}
	s.respond(w, r, 201, title, back, outcome{Kind: kindDone, Title: "Added " + spec.Name + "; it runs " + spec.Runs()})
}

func (s *server) changeSchedule(w http.ResponseWriter, r *http.Request) {
	const title, back = "Schedule", "/schedules"
	name, action := r.PathValue("name"), r.PathValue("action")
	if schedule.ValidateName(name) != nil {
		s.render(w, r, 404, notFoundPage())
		return
	}
	if !s.form(w, r, title, back) {
		return
	}
	version := field(r, "version")
	if version == "" {
		s.respond(w, r, 400, title, back, bad("missing schedule version", "open schedules again"))
		return
	}
	h := s.cfg.Home
	var err error
	o := outcome{Kind: kindDone}
	switch action {
	case "pause":
		err = schedule.Pause(h, name, &version)
		o.Title = "Paused " + name
	case "resume":
		err = schedule.Resume(h, name, &version)
		o.Title = "Resumed " + name
	case "preview":
		entries, listErr := schedule.List(h, time.Now())
		if listErr != nil {
			s.fail(w, r, title, back, listErr, &warnings{})
			return
		}
		if !slices.ContainsFunc(entries, func(e schedule.Entry) bool { return e.Name == name && e.Version == version }) {
			s.respond(w, r, 409, title, back, bad("schedule changed or was removed", "refresh schedules before removing it"))
			return
		}
		o.Title = "Remove " + name + "?"
		o.Lines = []line{{Text: "This deletes its definition and state, but does not stop tasks already started."}}
		o.Remove = &removeConfirm{name, version}
	case "remove":
		err = schedule.Remove(h, name, &version)
		o.Title = "Removed " + name
	case "run":
		s.runSchedule(w, r, name, version)
		return
	default:
		s.render(w, r, 404, notFoundPage())
		return
	}
	if err != nil {
		s.fail(w, r, title, back, err, &warnings{})
		return
	}
	s.respond(w, r, 200, title, back, o)
}

func (s *server) runSchedule(w http.ResponseWriter, r *http.Request, name, version string) {
	const title, back = "Run schedule", "/schedules"
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok || !s.ready(w, r, e.Home, title, back) {
		return
	}
	var queued bool
	engine := schedule.Engine{Home: e.Home, Now: time.Now, Start: func(ctx context.Context, spec schedule.Spec, id string) error {
		t, err := spec.Start(ctx, e, id)
		queued = t != nil && t.Queued != nil
		return err
	}, Live: func(id string) bool { return task.IsTask(e.Home, id) }}
	st, err := engine.Fire(context.WithoutCancel(r.Context()), name, true, &version)
	status, o := 200, outcome{Kind: kindDone}
	switch {
	case err != nil:
		status, o = s.classify(r, title, err)
		if st.LastError != "" {
			o.Title = "Failed to run " + name
			if status == http.StatusInternalServerError {
				o.Step = "review the last error before trying again"
			}
		}
	case st.Skipped:
		o.Title = "Skipped " + name
		o.Lines = []line{{Text: st.LastError}}
	case queued:
		status, o.Title = 202, "Queued "+st.LastTask
	default:
		status, o.Title = 201, "Started "+st.LastTask
		o.Link, o.LinkText = "/tasks/"+st.LastTask, "Open task"
	}
	o.Warnings = ws.all()
	s.respond(w, r, status, title, back, o)
}
