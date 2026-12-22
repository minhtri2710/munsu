package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// activityPage is how many events one page of the activity view shows.
const activityPage = 50

// activityView is a page of the activity of every run, newest first, with what it leaves out.
type activityView struct {
	Filter   task.ActivityFilter
	Projects []string
	Page     task.ActivityPage
	// Older is the next older page, "" for none; Stream is the live follow from this read on,
	// "" when the host mounts no activity stream or the page is an older one.
	Older, Stream string
	Paged         bool
}

// Kind is the one kind the view filters on, "" for every kind.
func (v activityView) Kind() string {
	if len(v.Filter.Kinds) == 1 {
		return v.Filter.Kinds[0]
	}
	return ""
}

// query is f as the activity view's URL carries it.
func activityQuery(f task.ActivityFilter) url.Values {
	q := url.Values{}
	for k, s := range map[string]string{"project": f.Project, "task": f.Task, "q": f.Q} {
		if s != "" {
			q.Set(k, s)
		}
	}
	for _, k := range f.Kinds {
		q.Add("kind", k)
	}
	return q
}

// activity renders the activity of every run as task.ActivityHistory reads it for the API: the
// newest page, or with ?before= an older one, and a live follow from where the newest page read.
func (s *server) activity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, err := task.ParseActivity(q)
	if err != nil {
		s.respond(w, r, http.StatusBadRequest, "Activity", "/activity", bad(err.Error(), "pick from the page's filters"))
		return
	}
	before := q.Get("before")
	if len(before) > task.CursorMax {
		before = "\x00"
	}
	e := task.Env{Home: s.cfg.Home}
	now := time.Now()
	p, err := task.ActivityHistory(e, f, before, activityPage, now)
	if errors.Is(err, task.ErrCursor) {
		s.respond(w, r, http.StatusBadRequest, "Activity", "/activity", bad("this page's place in the activity is not one munsu gave for these filters", "open the newest page, which starts again"))
		return
	}
	if err != nil {
		s.cfg.Log.Printf("web: read activity: %v", err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Activity", "The activity did not load; see munsu serve logs."))
		return
	}
	v := activityView{Filter: f, Page: p, Paged: before != ""}
	if p.Before != "" {
		o := activityQuery(f)
		o.Set("before", p.Before)
		v.Older = "/activity?" + o.Encode()
	}
	if s.cfg.Activity != nil && before == "" {
		st := activityQuery(f)
		st.Set("follow", "1")
		st.Set("after", p.After)
		v.Stream = "/activity/events?" + st.Encode()
	}
	if env, cerr := s.cfg.Load(); cerr == nil && env.Config != nil {
		for name := range env.Config.Projects {
			v.Projects = append(v.Projects, name)
		}
	}
	slices.Sort(v.Projects)
	s.render(w, r, http.StatusOK, activityPageView(v))
}

var activityKinds = taskdir.EventKinds

// activityHref is the newest page of the activity under f.
func activityHref(f task.ActivityFilter) string {
	if q := activityQuery(f); len(q) > 0 {
		return "/activity?" + q.Encode()
	}
	return "/activity"
}

// evWho is who and what an event is of: its seat, round and exchange.
func evWho(ev task.ActivityEvent) string {
	var who []string
	if ev.Seat != "" {
		who = append(who, ev.Seat)
	}
	if ev.Round > 0 {
		who = append(who, "round "+strconv.Itoa(ev.Round))
	}
	if ev.Exchange != "" {
		who = append(who, ev.Exchange)
	}
	return strings.Join(who, " · ")
}
