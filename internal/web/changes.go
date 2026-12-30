package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// tailLines is how many of a check's last recorded output lines the panel shows.
const tailLines = 40

// changesBody is what the Changes panel shows of one hand-in of one run: every part is of Sha,
// which is "" when the run has no hand-in.
type changesBody struct {
	Task        string               `json:"task"`
	UUID        string               `json:"uuid"`
	Live        bool                 `json:"live"`
	Sha         string               `json:"sha"`
	Base        string               `json:"base"`
	Latest      string               `json:"latest"`
	Next        string               `json:"next"`
	Blocked     *task.Blocked        `json:"blocked"`
	Notes       []string             `json:"notes"`
	Shas        []task.HandInSha     `json:"shas"`
	Files       []task.ChangedFile   `json:"files"`
	FilesCut    string               `json:"filesCut,omitempty"`
	Checks      *checksBody          `json:"checks"`
	Evidence    *task.EvidenceReport `json:"evidence"`
	Rounds      []roundBody          `json:"rounds"`
	Uncommitted []task.Uncommitted   `json:"uncommitted"`
	Decisions   []decisionBody       `json:"decisions"`
}

// checksBody is the required checks of the sha: the gate's state, and the record munsu wrote,
// with Note why that record does not count or cannot be read.
type checksBody struct {
	State   string      `json:"state"`
	Note    string      `json:"note,omitempty"`
	At      string      `json:"at,omitempty"`
	Passed  bool        `json:"passed"`
	Results []checkBody `json:"results"`
}

type checkBody struct {
	Name     string `json:"name"`
	Command  string `json:"command"`
	OK       bool   `json:"ok"`
	Exit     int    `json:"exit"`
	Tail     string `json:"tail,omitempty"`
	TailNote string `json:"tailNote,omitempty"`
}

type roundBody struct {
	N        int           `json:"n"`
	Sha      string        `json:"sha"`
	Outcome  string        `json:"outcome"`
	Verdicts []verdictBody `json:"verdicts"`
}

type verdictBody struct {
	Seat        string `json:"seat"`
	Verdict     string `json:"verdict"`
	Text        string `json:"text,omitempty"`
	Dismissed   string `json:"dismissed,omitempty"`
	Unreadable  string `json:"unreadable,omitempty"`
	Dismissable bool   `json:"dismissable"`
}

// decisionBody is an approval step of the task's workflow that awaits the lead, with the
// bindings the decide route checks again.
type decisionBody struct {
	Run      string `json:"run"`
	Step     string `json:"step"`
	Sha      string `json:"sha"`
	Revision int    `json:"revision"`
}

func (s *server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type jsonRefusal struct {
	Why  string `json:"why"`
	Step string `json:"step"`
}

func (s *server) jsonFail(w http.ResponseWriter, r *http.Request, err error) {
	status, o := s.classify(r, "Changes", err)
	s.writeJSON(w, status, jsonRefusal{o.Why, o.Step})
}

// changesEnv is the Env of a changes read, and the run and sha the request names: a sha that is
// not a full one, or an id no task can have, is refused before anything is read.
func (s *server) changesEnv(w http.ResponseWriter, r *http.Request) (e task.Env, id, uuid, sha string, ok bool) {
	id, q := r.PathValue("id"), r.URL.Query()
	uuid, sha = q.Get("uuid"), q.Get("sha")
	if task.ValidateID(id) != nil {
		s.writeJSON(w, http.StatusNotFound, jsonRefusal{"no such task", "pick one from the task list"})
		return
	}
	if sha != "" && !taskdir.ValidSHA(sha) {
		s.writeJSON(w, http.StatusBadRequest, jsonRefusal{"a hand-in is named by its full 40-hex commit sha", "open a hand-in from the task"})
		return
	}
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: %s: config.yaml does not load: %v", r.URL.Path, err)
		s.writeJSON(w, http.StatusInternalServerError, jsonRefusal{"config.yaml does not load, so munsu cannot read the change", "munsu doctor names the step"})
		return
	}
	return e, id, uuid, sha, true
}

// changes is the files, checks, rounds and awaiting decisions of one hand-in.
func (s *server) changes(w http.ResponseWriter, r *http.Request) {
	e, id, uuid, sha, ok := s.changesEnv(w, r)
	if !ok {
		return
	}
	c, err := task.Changes(r.Context(), e, id, uuid, sha)
	if err != nil {
		s.jsonFail(w, r, err)
		return
	}
	// The same run, so its rounds and verdicts are never another's.
	v, err := s.view(e, nil, id, c.UUID)
	if err != nil {
		s.jsonFail(w, r, err)
		return
	}
	b := changesBody{Task: c.ID, UUID: c.UUID, Live: c.Live, Sha: c.Sha, Base: c.Base, Latest: c.Latest, Blocked: v.Blocked,
		Notes: append([]string{}, v.Notes...), Shas: c.Shas, Files: c.Files, FilesCut: c.FilesCut,
		Rounds: []roundBody{}, Uncommitted: append([]task.Uncommitted{}, c.Uncommitted...), Decisions: []decisionBody{}}
	for _, rd := range v.Rounds {
		row := roundBody{N: rd.N, Sha: rd.Sha, Outcome: rd.Outcome, Verdicts: []verdictBody{}}
		for _, vd := range rd.Verdicts {
			row.Verdicts = append(row.Verdicts, verdictBody(vd))
		}
		b.Rounds = append(b.Rounds, row)
	}
	if h := c.HandIn; h != nil {
		b.Evidence, b.Checks = &h.Evidence, checksOf(*h)
		if c.Live && h.Evidence.Workflow != "" {
			// The view's notes say when the workflow does not read.
			d, _, _ := s.awaiting(e, h.Evidence.Workflow, c.ID, c.UUID, c.Sha)
			b.Decisions = append(b.Decisions, d...)
		}
	}
	// A card of the panel asks for the decision and says what to read first.
	v.Asked = slices.ContainsFunc(b.Decisions, func(d decisionBody) bool { return d.Step == v.Decide })
	b.Next = v.Next()
	s.writeJSON(w, http.StatusOK, b)
}

// changesFile is one changed file's diff, of the run and sha the panel shows.
func (s *server) changesFile(w http.ResponseWriter, r *http.Request) {
	e, id, uuid, sha, ok := s.changesEnv(w, r)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	if uuid == "" || sha == "" || path == "" {
		s.writeJSON(w, http.StatusBadRequest, jsonRefusal{"a diff is named by its run, hand-in and file", "open the file from the list"})
		return
	}
	d, err := task.ChangedFileDiff(r.Context(), e, id, uuid, sha, path)
	if err != nil {
		s.jsonFail(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, d)
}

// awaiting is the approval steps of workflow, <run>/<step>, that await the lead on hand-in sha of
// this run of task id, so a view of one hand-in never offers to decide another; repair is where the repair of its
// failed work stands, nil for none, and note why the workflow does not read.
func (s *server) awaiting(e task.Env, workflow, id, uuid, sha string) (out []decisionBody, repair *formula.RepairStatus, note string) {
	runID, _, _ := strings.Cut(workflow, "/")
	if !formula.ValidRunID(runID) {
		return nil, nil, "the task's workflow " + workflow + " names no run"
	}
	run, err := formula.ReadRun(e, runID)
	if err != nil {
		s.cfg.Log.Printf("web: read formula run %s: %v", runID, err)
		return nil, nil, "workflow run " + runID + " does not read, so no decision is offered here"
	}
	for _, d := range workflowOf(run, "").Decisions {
		if d.Task != id || d.Sha != sha {
			continue
		}
		for _, st := range run.Steps {
			if st.ID == d.Of && len(st.Attempts) > 0 && st.Attempts[len(st.Attempts)-1].UUID == uuid {
				out = append(out, decisionBody{d.Run, d.Step, d.Sha, d.Revision})
			}
		}
	}
	return out, repairsOf([]formula.Listed{{Run: run}})[uuid], ""
}

// checksOf is the panel's view of h's required-checks record.
func checksOf(h task.HandInView) *checksBody {
	b := &checksBody{State: string(h.Evidence.Checks), Results: []checkBody{}}
	switch c := h.Checks; {
	case h.ChecksUnreadable != "":
		b.Note = "the checks record cannot be read: " + h.ChecksUnreadable
	case c != nil:
		b.Passed, b.At = c.Passed, when(c.At)
		if c.UUID != h.UUID || c.Sha != h.Sha {
			b.Note = "this record was written for another run or sha (uuid " + c.UUID + ", sha " + c.Sha + "), so the review gate does not count it"
		}
		for _, res := range c.Results {
			row := checkBody{Name: res.Name, OK: res.OK, Exit: res.ExitCode}
			args := make([]string, len(res.Command))
			for i, a := range res.Command {
				args[i] = task.ShellArg(a)
			}
			row.Command = strings.Join(args, " ")
			row.Tail, row.TailNote = tail(res.Output, tailLines)
			b.Results = append(b.Results, row)
		}
	}
	return b
}

// tail is the last n lines of out, and a note naming how many it leaves out.
func tail(out string, n int) (string, string) {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n"), ""
	}
	return strings.Join(lines[len(lines)-n:], "\n"), "last " + strconv.Itoa(n) + " of " + strconv.Itoa(len(lines)) + " recorded lines"
}
