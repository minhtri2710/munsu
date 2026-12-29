package web

import (
	"cmp"
	"context"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	// openersMost is how many openers a new chat gets.
	openersMost = 3
	// openersWait bounds the read of the project's checkout.
	openersWait = 3 * time.Second
	// failedFor is how long a failed run is still worth a word: nothing else takes it off.
	failedFor = 7 * 24 * time.Hour
)

// offer is a first message a new chat offers for something unfinished. Title and About are for the
// Human. Text goes to an agent, so nothing in it is another's words: only munsu's ids and counts.
type offer struct {
	Title string `json:"title"`
	About string `json:"about"`
	Text  string `json:"text"`
}

// openerID is an id that reads as nothing but one in a message.
var openerID = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

// openerKind words the openers of one kind, for one of it and for more.
type openerKind struct{ one, more, text, texts string }

var (
	planOpener = openerKind{"A plan waits for your approval", "plans wait for your approval",
		"Plan % waits for my approval, and the chat it came from is closed. Read it with munsu formula show, tell me what it would do, and propose it here again if it still fits.",
		"Plans % wait for my approval, and the chats they came from are closed. Read them with munsu formula show, tell me what each would do, and propose here again what still fits."}
	resultOpener = openerKind{"A result waits for your approval", "results wait for your approval",
		"The result of run % waits for my approval. Show me what it changed and whether it is ready, and how I approve and merge it.",
		"The results of runs % wait for my approval. Show me what each changed and which are ready, and how I approve and merge them."}
	failedOpener = openerKind{"A run failed", "runs failed",
		"Run % failed. Find out why, starting with munsu formula status, and propose what to do about it.",
		"Runs % failed. Find out why, starting with munsu formula status, and propose what to do about each."}
	taskOpener = openerKind{"A task needs someone", "tasks need someone",
		"Task % needs someone. Find out what it waits for with munsu ls, and tell me what you would do.",
		"Tasks % need someone. Find out what each waits for with munsu ls, and tell me what you would do."}
	filesOpener = openerKind{"1 uncommitted change in the checkout", "uncommitted changes in the checkout",
		"This project's checkout has 1 uncommitted change. Show me what it is, and propose how to finish or commit it. Change nothing yet.",
		"This project's checkout has % uncommitted changes. Show me what they are, and propose how to finish or commit them. Change nothing yet."}
	branchOpener = openerKind{"1 local branch has commits not in the base", "local branches have commits not in the base",
		"1 local branch of this project has commits that its base branch does not. Tell me what it holds, and whether to finish, merge or delete it. Change nothing yet.",
		"% local branches of this project have commits that its base branch does not. Tell me what each holds, and which to finish, merge or delete. Change nothing yet."}
)

func (k openerKind) of(n int, named, about string) offer {
	if n == 1 {
		return offer{k.one, about, strings.Replace(k.text, "%", named, 1)}
	}
	return offer{strconv.Itoa(n) + " " + k.more, about, strings.Replace(k.texts, "%", named, 1)}
}

// unfinished is the ids of one kind, the newest first, and what the newest is about.
type unfinished struct {
	ids   []string
	about string
}

func (u *unfinished) add(id, about string) {
	if !openerID.MatchString(id) {
		return
	}
	if len(u.ids) == 0 {
		u.about = oneLine(redact.Shown(about))
	}
	u.ids = append(u.ids, id)
}

// openers is GET /ui/chats/openers?project=P: what is unfinished in the project and in no hands, the
// most pressing first.
func (s *server) openers(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: openers: %v", err)
		writeJSON(w, http.StatusOK, []offer{})
		return
	}
	if err := e.Config.HasProject(project); err != nil {
		writeJSON(w, http.StatusNotFound, notice{"munsu has no such project", "reload the page"})
		return
	}
	writeJSON(w, http.StatusOK, s.openersOf(r.Context(), e, project))
}

func (s *server) openersOf(ctx context.Context, e task.Env, project string) []offer {
	s.treeRead(treePoll)
	s.tree.mu.Lock()
	v := s.tree.board
	s.tree.mu.Unlock()
	chats, err := task.Chats(s.cfg.Home)
	if err != nil {
		s.cfg.Log.Printf("web: openers: %v", err)
	}
	var plans, results, failed, tasks unfinished
	// goals is what the runs of plans are for, by run.
	goals := map[string]string{}
	// An open chat has what it led in hand, and one in a turn may be at work in the checkout itself.
	held, busy := map[string]bool{}, false
	for i, c := range chats {
		if held[c.ID] = c.Closed.IsZero(); held[c.ID] {
			st, _, _ := s.cfg.Chats.State(c.ID)
			busy = busy || st.Busy && c.Project == project
			continue
		}
		if i >= chatsShown {
			continue
		}
		ps, err := plan.Proposals(s.cfg.Home, c.ID)
		if err != nil {
			s.cfg.Log.Printf("web: openers: the plans of chat %s: %v", c.ID, err)
		}
		for _, p := range slices.Backward(ps) {
			if p.Plan.Plan.Project != project {
				continue
			}
			goals[p.Plan.Plan.ID] = p.Plan.Plan.Goal
			if st, err := p.State(s.cfg.Home); err == nil && st == plan.Waiting {
				plans.add(p.Plan.Name, p.Plan.Plan.Goal)
			}
		}
	}
	var branches []string
	for _, l := range v.runs {
		if l.Err != nil || l.Run.Project != project {
			continue
		}
		// Until he approves its result, a run's branch is the run's.
		wf := workflowOf(l.Run, "")
		if !wf.Approved {
			branches = append(branches, l.Run.Branch)
		}
		if held[task.ChatOf(l.Run.Lead)] {
			continue
		}
		about := cmp.Or(goals[l.ID], l.Run.Formula)
		if wf.Result && !wf.Approved {
			results.add(l.ID, about)
		} else if fi, err := os.Stat(s.cfg.Home.FormulaRuns(l.ID, "run.yaml")); l.Run.State() == formula.StateFailed && err == nil && time.Since(fi.ModTime()) < failedFor {
			failed.add(l.ID, about)
		}
	}
	for _, t := range v.Runs {
		if t.Project == project && len(t.Needs) > 0 && !held[t.Chat] {
			tasks.add(t.ID, t.Needs[0])
		}
	}
	out := []offer{}
	for _, k := range []struct {
		openerKind
		unfinished
	}{{planOpener, plans}, {resultOpener, results}, {failedOpener, failed}, {taskOpener, tasks}} {
		if n := len(k.ids); n > 0 {
			named := strings.Join(k.ids[:min(n, openersMost)], ", ")
			if n > openersMost {
				named += " and " + strconv.Itoa(n-openersMost) + " more"
			}
			out = append(out, k.of(n, named, k.about))
		}
	}
	if len(out) < openersMost && !busy {
		ctx, stop := context.WithTimeout(ctx, openersWait)
		defer stop()
		files, unmerged, err := task.Unfinished(ctx, e, project, branches)
		if err != nil && ctx.Err() != context.Canceled {
			s.cfg.Log.Printf("web: openers: the checkout of %s: %v", project, err)
		}
		if files > 0 {
			out = append(out, filesOpener.of(files, strconv.Itoa(files), ""))
		}
		if unmerged > 0 {
			out = append(out, branchOpener.of(unmerged, strconv.Itoa(unmerged), ""))
		}
	}
	return out[:min(len(out), openersMost)]
}
