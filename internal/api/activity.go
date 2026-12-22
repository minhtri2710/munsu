package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// ActivityHandler serves GET of the activity of every task, /v1/activity, for a host that mounts
// it under its own auth.
func ActivityHandler(home store.Home, log *log.Logger) http.Handler {
	return route(http.MethodGet, (&server{home: home, log: log, now: time.Now, tick: time.Second}).activity)
}

// activity serves the events of many runs: as one JSON page, newest first, older pages by its
// before cursor; or with follow=1 as a text/event-stream from the Last-Event-ID a reconnecting
// EventSource sends, else cursor after, else from now: a reconnect resumes where it left off,
// not where the page began. Each streamed event's id is the
// cursor just past it. A follow given a cursor munsu did not give for these filters sends a
// resync event and goes on from now; one whose runs lost events sends a gap event for each.
func (s *server) activity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, err := task.ParseActivity(q)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	follow := q.Get("follow")
	if follow != "" && follow != "1" {
		fail(w, http.StatusBadRequest, "follow takes 1, or is left out", nil)
		return
	}
	limit := 50
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 1 || limit > task.ActivityMax {
			fail(w, http.StatusBadRequest, fmt.Sprintf("limit takes a whole number from 1 to %d", task.ActivityMax), nil)
			return
		}
	}
	for _, k := range []string{"before", "after"} {
		if len(q.Get(k)) > task.CursorMax {
			fail(w, http.StatusBadRequest, k+" is longer than any cursor munsu gives", nil)
			return
		}
	}
	e := task.Env{Home: s.home}
	if follow == "" {
		if q.Get("after") != "" {
			fail(w, http.StatusBadRequest, "after is for follow=1; a page reads older events with before", nil)
			return
		}
		p, err := task.ActivityHistory(e, f, q.Get("before"), limit, s.now())
		if errors.Is(err, task.ErrCursor) {
			fail(w, http.StatusBadRequest, err.Error(), nil)
			return
		}
		if err != nil {
			s.taskError(w, err, nil)
			return
		}
		send(w, http.StatusOK, p)
		return
	}
	from := r.Header.Get("Last-Event-ID")
	if from == "" {
		from = q.Get("after")
	}
	if len(from) > task.CursorMax {
		from = "\x00"
	}
	fw, gaps, err := task.Follow(e, f, from, s.now())
	resync := ""
	if errors.Is(err, task.ErrCursor) {
		resync = err.Error()
		fw, gaps, err = task.Follow(e, f, "", s.now())
	}
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	note := func(kind, why string) bool {
		data, _ := json.Marshal(struct {
			Note   string `json:"note"`
			Cursor string `json:"cursor"`
		}{why, fw.Cursor(s.now())})
		_, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", fw.Cursor(s.now()), kind, data)
		return err == nil
	}
	if resync != "" && !note("resync", resync) {
		return
	}
	tick, quiet := time.NewTicker(s.tick), time.Now()
	defer tick.Stop()
	for {
		evs, g, more, err := fw.Next(s.now(), pageMax)
		if err != nil {
			s.log.Printf("activity: %v", err)
			return
		}
		for _, why := range append(gaps, g...) {
			if !note("gap", why) {
				return
			}
		}
		gaps = nil
		for _, ev := range evs {
			data, err := json.Marshal(ev)
			if err != nil {
				s.log.Printf("encode activity event %d of %s: %v", ev.Seq, ev.UUID, err)
				return
			}
			if _, err := fmt.Fprintf(w, "id: %s\nevent: activity\ndata: %s\n\n", ev.Cursor, data); err != nil {
				return
			}
			quiet = time.Now()
		}
		if time.Since(quiet) >= keepAlive {
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			quiet = time.Now()
		}
		if err := rc.Flush(); err != nil {
			return
		}
		if more {
			if r.Context().Err() != nil {
				return
			}
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}
