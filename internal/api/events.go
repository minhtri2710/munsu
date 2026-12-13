package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// keepAlive is how often a quiet event stream gets a comment line, so proxies keep it open.
const keepAlive = 15 * time.Second

// stopGrace is how many more reads a stream makes of a stopped run's record for its
// task.stopped event.
const stopGrace = 5

// events serves a task's journal past a seq: as one JSON list, or with follow=1 as a
// text/event-stream that replays it and then sends each new event until the task stops or the
// client leaves. The seq comes from after, else the Last-Event-ID header a reconnecting
// EventSource sends, else 0.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from := q.Get("after")
	if from == "" {
		from = r.Header.Get("Last-Event-ID")
	}
	after, err := int64(0), error(nil)
	if from != "" {
		after, err = strconv.ParseInt(from, 10, 64)
	}
	if err != nil || after < 0 {
		fail(w, http.StatusBadRequest, "after and Last-Event-ID take a seq: a whole number of 0 or more", nil)
		return
	}
	follow := q.Get("follow")
	if follow != "" && follow != "1" {
		fail(w, http.StatusBadRequest, "follow takes 1, or is left out", nil)
		return
	}
	id := r.PathValue("id")
	dir, live, uuid, err := s.journal(id, "")
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	evs, err := dir.ReadEvents(after)
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	if follow == "" {
		if evs == nil {
			evs = []taskdir.Event{}
		}
		send(w, http.StatusOK, struct {
			Events []taskdir.Event `json:"events"`
		}{evs})
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	tick, quiet := time.NewTicker(s.tick), time.Now()
	defer tick.Stop()
	// A stop appends task.stopped just after it moves the dir into its record, so a run seen
	// stopped is read a few ticks more for it; a stop whose append failed sends none.
	grace, stopped := stopGrace, false
	for {
		for _, ev := range evs {
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, data)
			after, quiet = ev.Seq, time.Now()
			stopped = stopped || ev.Kind == taskdir.EventTaskStopped
		}
		if time.Since(quiet) >= keepAlive {
			fmt.Fprint(w, ": keep-alive\n\n")
			quiet = time.Now()
		}
		if !live {
			grace--
		}
		if err := rc.Flush(); err != nil || !live && (stopped || grace < 0) {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
		evs = nil
		if dir, live, _, err = s.journal(id, uuid); err == nil && dir != "" {
			evs, err = dir.ReadEvents(after)
		}
		if err != nil {
			s.log.Printf("events of task %s: %v", id, err)
			return
		}
	}
}

// journal is the dir of task id's journal: the live task's, or once it is not live its newest
// stopped record's. With uuid set it is that run's alone, so a follow ends with the run it
// began on: a stopped run's record, or a later run of the id, is not live.
func (s *server) journal(id, uuid string) (dir taskdir.Dir, live bool, run string, err error) {
	e := task.Env{Home: s.home}
	t, err := task.Load(e, id)
	if err == nil && (uuid == "" || t.UUID == uuid) {
		return t.Dir(), true, t.UUID, nil
	}
	if err != nil && !errors.As(err, new(*store.NoTask)) {
		return "", false, "", err
	}
	var rec *task.Record
	if uuid == "" {
		rec, err = task.Stopped(e, id)
	} else {
		rec, err = task.StoppedAs(e, id, uuid)
	}
	switch {
	case err != nil:
		return "", false, "", err
	case rec == nil && uuid != "":
		// The run is neither live nor in a record: gc removed its record.
		return "", false, uuid, nil
	case rec == nil:
		return "", false, "", store.Missing(id)
	}
	return rec.Dir(), false, rec.UUID, nil
}
