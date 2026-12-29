package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/search"
	"github.com/minhtri2710/munsu/internal/task"
)

// searchSlots is the most searches serve reads for at once, so a few tabs cannot tie it up.
const searchSlots = 2

// searchParams are all the search page takes. Anything else is refused, so no request can ask
// for more than the page offers, as agent conversations.
var searchParams = []string{"q", "project", "kind", "task", "after"}

// searchView is the search form and, with a query, a page of hits.
type searchView struct {
	Query    search.Query
	Projects []string
	// Page is nil with no query; Older is the next page's address, "" for none.
	Page  *search.Page
	Older string
}

// Kind is the one kind the form filters on, "" for every kind.
func (v searchView) Kind() string {
	if len(v.Query.Kinds) == 1 {
		return v.Query.Kinds[0]
	}
	return ""
}

var searchKinds = slices.DeleteFunc(slices.Clone(search.Kinds), func(k string) bool { return k == search.KindConversation })

// search renders what search.Find finds without conversations: the form alone for no query,
// else a page of hits with a link for the next one. It logs no query and no excerpt.
func (s *server) search(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, why, step string) {
		s.respond(w, r, status, "Search", "/search", outcome{Kind: kindError, Title: "Not searched", Why: why, Step: step})
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		refuse(http.StatusBadRequest, "the address of this search does not parse", "search from the form")
		return
	}
	for k := range params {
		if !slices.Contains(searchParams, k) {
			refuse(http.StatusBadRequest, "this page takes only "+strings.Join(searchParams, ", ")+"; conversations are never searched here", "search them with munsu search --conversations")
			return
		}
	}
	v := searchView{Query: search.Query{Text: params.Get("q"), Project: params.Get("project"), Task: params.Get("task"), After: params.Get("after")}}
	for _, k := range params["kind"] {
		if k == search.KindConversation {
			refuse(http.StatusBadRequest, "conversations are never searched here", "search them with munsu search --conversations")
			return
		}
		if k != "" {
			v.Query.Kinds = append(v.Query.Kinds, k)
		}
	}
	if v.Query.Text != "" {
		select {
		case s.searches <- struct{}{}:
		default:
			refuse(http.StatusServiceUnavailable, "other searches are still running", "wait for one to finish, then reload this page")
			return
		}
	}
	// The slot is held for the read alone, never while a slow browser takes the page.
	err = func() error {
		if v.Query.Text != "" {
			defer func() { <-s.searches }()
		}
		if env, cerr := s.cfg.Load(); cerr == nil && env.Config != nil {
			for name := range env.Config.Projects {
				v.Projects = append(v.Projects, name)
			}
		}
		if v.Query.Text == "" {
			return nil
		}
		p, err := search.Find(r.Context(), task.Env{Home: s.cfg.Home}, v.Query)
		v.Page = &p
		return err
	}()
	switch ref := (*refusal.Refusal)(nil); {
	case r.Context().Err() != nil:
		return
	case errors.As(err, &ref):
		refuse(http.StatusBadRequest, ref.Why, ref.Step)
		return
	case err != nil:
		s.cfg.Log.Printf("web: search: %v", err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Search", "The search did not run; see munsu serve logs."))
		return
	}
	slices.Sort(v.Projects)
	if v.Page != nil && v.Page.Next != "" {
		o := url.Values{}
		for _, k := range searchParams[:4] {
			if p := params.Get(k); p != "" {
				o[k] = params[k]
			}
		}
		o.Set("after", v.Page.Next)
		v.Older = "/search?" + o.Encode()
	}
	s.render(w, r, http.StatusOK, searchPage(v))
}
