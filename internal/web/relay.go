package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/minhtri2710/munsu/internal/task"
)

// The journals' event streams are the API's (Config.Events and Config.Activity). A window follows
// them over its one stream: relay opens such a handler as a channel and passes each of its events
// on as an event "event", {event, data}, after an "open".

// journalPath is the follow of run c.UUID of task c.Task past ?after=.
func journalPath(c channel) (string, bool) {
	q, err := url.ParseQuery(c.Query)
	if err != nil || c.UUID == "" || task.ValidateID(c.Task) != nil {
		return "", false
	}
	return "/tasks/" + c.Task + "/events?" + url.Values{"follow": {"1"}, "uuid": {c.UUID}, "after": {q.Get("after")}}.Encode(), true
}

// activityPath is the follow of every run's events under c's filters.
func activityPath(c channel) (string, bool) {
	q, err := url.ParseQuery(c.Query)
	q.Set("follow", "1")
	return "/activity/events?" + q.Encode(), err == nil
}

func relay(h http.Handler, path func(channel) (string, bool)) opener {
	return func(_ context.Context, _ who, c channel) (feed, *notice) {
		to, ok := path(c)
		if !ok {
			return feed{}, &notice{Why: "that names no journal to follow", Step: "reload the page"}
		}
		return feed{run: func(ctx context.Context, send func(string, any) bool) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, to, nil)
			if err != nil {
				return
			}
			req.SetPathValue("id", c.Task)
			w := &relayed{send: send, head: http.Header{}, code: http.StatusOK}
			h.ServeHTTP(w, req)
			if w.code != http.StatusOK {
				send("refused", notice{Why: "the journal cannot be followed", Step: "open the page again"})
				return
			}
			send("end", notice{Why: "the journal ended"})
		}}, nil
	}
}

// relayed takes an event stream as its handler writes it.
type relayed struct {
	send func(event string, data any) bool
	head http.Header
	code int
	buf  bytes.Buffer
}

var errRelay = errors.New("web: the channel is over")

func (w *relayed) Header() http.Header { return w.head }
func (w *relayed) Flush()              {}

// WriteHeader says "open" once the handler follows: a journal may stay quiet for long, and the
// window counts a channel as live from its first event.
func (w *relayed) WriteHeader(code int) {
	if w.code = code; code == http.StatusOK {
		w.send("open", struct{}{})
	}
}

func (w *relayed) Write(p []byte) (int, error) {
	if w.code != http.StatusOK {
		return len(p), nil
	}
	w.buf.Write(p)
	for {
		i := bytes.Index(w.buf.Bytes(), []byte("\n\n"))
		if i < 0 {
			return len(p), nil
		}
		var ev struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}
		for l := range bytes.Lines(w.buf.Next(i + 2)) {
			l = bytes.TrimSuffix(l, []byte("\n"))
			if v, ok := bytes.CutPrefix(l, []byte("event: ")); ok {
				ev.Event = string(v)
			} else if v, ok := bytes.CutPrefix(l, []byte("data: ")); ok {
				ev.Data = bytes.Clone(v)
			}
		}
		if ev.Data != nil && !w.send("event", ev) {
			return 0, errRelay
		}
	}
}
