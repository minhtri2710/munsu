package web

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/store"
)

// maxEditorForm bounds the editor's form: the draft as JSON, which carries any text exactly, and the selected step's fields, each
// up to the 1 MiB a formula file holds, percent encoded.
const maxEditorForm = 8 << 20

const editorTitle = "Edit workflow"

var (
	gateKinds = []formula.Kind{formula.KindCheck, formula.KindReview, formula.KindApproval}
	// stepInError is the step a validation error is about.
	stepInError = regexp.MustCompile(`step "([^"]*)"`)
)

func outcomesOf(k formula.Kind) []formula.Outcome {
	switch k {
	case formula.KindApproval:
		return []formula.Outcome{formula.OutcomeApproved, formula.OutcomeRejected}
	case formula.KindCheck, formula.KindReview:
		return []formula.Outcome{formula.OutcomePass, formula.OutcomeFail}
	}
	return nil
}

// editorView is the editor as one page shows it. The page holds the draft; nothing is written
// until a save.
type editorView struct {
	Def formula.Definition
	// Opened is the digest of the file the draft was read from, "" for a new workflow.
	Opened string
	// Draft is Def as the form carries it.
	Draft string
	Dirty bool
	Sel   int
	// TypedID is an id the selected step could not take, kept in its field.
	TypedID string
	// Invalid is why the draft cannot be saved, ErrStep the step it is about.
	Invalid, ErrStep, NameError string
	Notes                       []string
	Removing                    []string
	// NewVar is a variable name typed and not yet added.
	NewVar string
	// YAML is the preview, Previewed its digest, which a save must match.
	YAML, Previewed string
	Loss            string
	// Profiles are those config.yaml has.
	Profiles []choice
	Result   *outcome
	Saved    bool
	Diagram  diagramView
	Change   fileChange
}

func (s *server) createWorkflow(w http.ResponseWriter, r *http.Request) {
	v := editorView{Def: formula.Definition{Steps: []formula.Step{{ID: "step-1"}}}}
	s.editor(w, r, http.StatusOK, v)
}

func (s *server) editWorkflow(w http.ResponseWriter, r *http.Request) {
	e, ok := s.env(w, r, editorTitle, "/workflows", &warnings{})
	if !ok {
		return
	}
	name := r.PathValue("name")
	if opened := r.URL.Query().Get("opened"); opened != "" {
		s.render(w, r, http.StatusOK, editorChange(changeOf(e.Home, name, opened)))
		return
	}
	d, invalid, err := formula.Open(e.Home, name)
	if err != nil {
		s.render(w, r, http.StatusNotFound, errorPage(unopened(e.Home, name, editorTitle), "This workflow cannot be edited here; fix the file in a text editor. "+err.Error()))
		return
	}
	// Text that is not UTF-8, which !!binary can hold, would not survive the page.
	if _, err := formula.Encode(d); err != nil {
		s.render(w, r, http.StatusNotFound, errorPage(editorTitle, "This workflow cannot be edited here; fix the file in a text editor. "+err.Error()))
		return
	}
	v := editorView{Def: d, Opened: d.Digest}
	if err := d.Check(); err != nil {
		v.Sel = max(0, stepAt(d, err))
	} else if invalid != nil {
		// Only the name differs: the draft already carries the file's.
		v.Notes = append(v.Notes, "This file does not load as it is; saving repairs it. "+invalid.Error())
	}
	s.editor(w, r, http.StatusOK, v)
}

// fileChange is what became of a workflow's file since the editor read it, nothing when Why is "".
type fileChange struct {
	Name, Opened, Why string
	// Loads is whether the page can show the file as it is now, or that it is gone.
	Loads bool
}

// changeOf is what became of the file of formula name, which the editor read at the digest opened.
func changeOf(h store.Home, name, opened string) fileChange {
	c := fileChange{Name: name, Opened: opened}
	d, _, err := formula.Open(h, name)
	switch {
	case err == nil && d.Digest == opened:
	case err == nil:
		c.Why, c.Loads = "The file of this workflow changed since you opened it. Your edit is still here, and a save of it will be refused.", true
	case unopened(h, name, "") == notFound:
		c.Why, c.Loads = "The file of this workflow was removed since you opened it. Your edit is still here.", true
	default:
		c.Why = "The file of this workflow changed since you opened it, and does not read now. This is how it was."
	}
	return c
}

// editor renders v, whole or, for the workspace's own request, the editor alone.
func (s *server) editor(w http.ResponseWriter, r *http.Request, status int, v editorView) {
	v.Draft = draftOf(v.Def)
	e, _ := s.readEnv(r)
	if v.Opened != "" {
		v.Change = changeOf(e.Home, v.Def.Name, v.Opened)
	}
	if e.Config != nil {
		for _, n := range slices.Sorted(maps.Keys(e.Config.Profiles)) {
			p := e.Config.Profiles[n]
			v.Profiles = append(v.Profiles, choice{Value: n, Label: strings.Join(strings.Fields(n+": "+p.Harness+" "+p.Model+" "+p.Effort), " ") + " · " + p.Use})
		}
	}
	v.Sel = max(0, min(v.Sel, len(v.Def.Steps)-1))
	check := v.Def
	// A new workflow with no name yet is checked for everything else.
	if check.Name == "" {
		check.Name = "unnamed"
	}
	if err := check.Check(); err != nil {
		v.Invalid = err.Error()
		if m := stepInError.FindStringSubmatch(v.Invalid); m != nil {
			v.ErrStep = m[1]
		}
	}
	v.Diagram = diagramOf(v.Def.Steps, nil)
	for i := range v.Diagram.Nodes {
		n := &v.Diagram.Nodes[i]
		n.Picked, n.Broken = i == v.Sel, v.ErrStep != "" && n.ID == v.ErrStep
		if n.Broken {
			n.Sub, n.Label = "! "+n.Sub, n.Label+", has an error"
		}
	}
	w.Header().Del("HX-Retarget")
	w.Header().Del("HX-Reswap")
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, status, editorForm(v))
		return
	}
	s.render(w, r, status, editorPage(v))
}

// postWorkflow is every action of the editor: it takes the draft and the selected step's fields
// from the form, applies them, does the action and answers with the editor.
func (s *server) postWorkflow(w http.ResponseWriter, r *http.Request) {
	// An answer that is not the editor goes beside it, so the draft on screen stays.
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Retarget", "find .outcome-slot")
		w.Header().Set("HX-Reswap", "innerHTML")
	}
	const back = "/workflows"
	if !s.formN(w, r, editorTitle, back, maxEditorForm) {
		return
	}
	e, ok := s.env(w, r, editorTitle, back, &warnings{})
	if !ok {
		return
	}
	var d formula.Definition
	draft := json.NewDecoder(strings.NewReader(r.PostForm.Get("draft")))
	draft.DisallowUnknownFields()
	if err := draft.Decode(&d); err != nil {
		s.respond(w, r, http.StatusBadRequest, editorTitle, back, bad("the draft did not read", "copy what you typed, then open the editor again"))
		return
	}
	v := editorView{Def: d, Opened: field(r, "opened"), Dirty: field(r, "dirty") != ""}
	v.Sel, _ = strconv.Atoi(field(r, "sel"))
	before := draftOf(v.Def)
	action, arg, _ := strings.Cut(r.PostForm.Get("do"), ":")
	applied := true
	if action == "undo" {
		// The page sent an earlier draft; what is typed goes with the change.
		v.Dirty = true
	} else {
		applied = v.applyStep(r)
		v.applyVars(r)
	}
	if v.Opened == "" {
		v.Def.Name = field(r, "formula")
	}
	v.NewVar = field(r, "newvar")
	status := http.StatusOK
	n, argErr := strconv.Atoi(arg)
	switch {
	case !applied:
		status, action = http.StatusBadRequest, ""
	case action == "pick" && argErr == nil:
		v.Sel = n
	case action == "add":
		v.addStep()
	case action == "connect":
		from, to, _ := strings.Cut(arg, ":")
		if !v.connect(from, to) {
			status = http.StatusBadRequest
		}
	case action == "remove":
		if argErr == nil {
			v.Sel = n
		}
		v.Removing = removalEffects(v.Def.Steps, v.Sel)
	case action == "remove-confirm":
		v.removeStep()
	case action == "var-add":
		status = v.addVar(v.NewVar)
		if status == http.StatusOK {
			v.NewVar = ""
		}
	case action == "var-remove":
		if _, ok := v.Def.Vars[arg]; ok {
			delete(v.Def.Vars, arg)
			v.Notes = append(v.Notes, "Removed variable "+arg+".")
		}
	}
	v.Dirty = v.Dirty || before != draftOf(v.Def)
	if v.Opened == "" && v.Def.Name == "" && (action == "preview" || action == "save") {
		v.NameError = "name the workflow before saving it"
	} else if v.Opened == "" && v.Def.Name != "" {
		if err := s.freeName(e.Home, v.Def.Name); err != nil {
			v.NameError = err.Error()
		}
	}
	switch action {
	case "preview":
		status = v.preview()
	case "save", "save-lossy":
		status = s.saveDraft(w, r, e.Home, &v, action == "save-lossy")
	}
	s.editor(w, r, status, v)
}

func (s *server) freeName(h store.Home, name string) error {
	if err := (formula.Definition{Name: name, Steps: []formula.Step{{ID: "a", Brief: "a"}}}).Check(); err != nil {
		return err
	}
	if _, err := os.Lstat(h.Formulas(name + ".yaml")); err == nil {
		return fmt.Errorf("workflow %q already exists; choose another name", name)
	}
	return nil
}

// draftOf is d as the form carries it. A Definition always encodes, and the template escapes it.
func draftOf(d formula.Definition) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(d)
	return strings.TrimSuffix(b.String(), "\n")
}

// preview shows the YAML a save would write, and offers the save if the draft can be saved.
func (v *editorView) preview() int {
	data, err := formula.Encode(v.Def)
	if err != nil {
		v.Result = &outcome{Kind: kindRefused, Title: "No preview", Why: err.Error(), Step: "retype the text"}
		return http.StatusBadRequest
	}
	v.YAML, v.Previewed = string(data), fmt.Sprintf("%x", sha256.Sum256(data))
	if v.NameError != "" || v.Def.Check() != nil {
		v.Previewed = ""
		return http.StatusBadRequest
	}
	return http.StatusOK
}

func (s *server) saveDraft(w http.ResponseWriter, r *http.Request, h store.Home, v *editorView, confirmed bool) int {
	shown := field(r, "previewed")
	if status := v.preview(); status != http.StatusOK {
		if err := v.Def.Check(); err != nil {
			if i := stepAt(v.Def, err); i >= 0 {
				v.Sel = i
			}
		}
		v.Result = &outcome{Kind: kindRefused, Title: "Not saved", Why: "the draft is not ready to save", Step: "fix what the editor marks, then preview again"}
		return status
	}
	if v.Previewed != shown {
		v.Result = &outcome{Kind: kindRefused, Title: "Not saved yet", Why: "the draft changed since its preview", Step: "check the YAML below, then save"}
		return http.StatusConflict
	}
	digest, err := formula.Save(h, v.Def, v.Opened, confirmed)
	var loss *formula.LossError
	switch {
	case err == nil:
		v.Opened, v.Dirty, v.Saved, v.YAML, v.Previewed = digest, false, true, "", ""
		w.Header().Set("HX-Replace-Url", "/workflows/edit/"+v.Def.Name)
		return http.StatusOK
	case errors.As(err, &loss):
		v.Loss = loss.Error()
	case errors.Is(err, formula.ErrStale):
		// Another save of these bytes would only be refused again; the YAML stays to copy.
		v.Previewed = ""
		if _, serr := os.Lstat(h.Formulas(v.Def.Name + ".yaml")); errors.Is(serr, fs.ErrNotExist) {
			v.Opened, v.Dirty = "", true
			v.Result = &outcome{Kind: kindRefused, Title: "Not saved", Why: "the file was removed since you opened it", Step: "preview and save again to create it"}
			break
		}
		v.Result = &outcome{Kind: kindRefused, Title: "Not saved", Why: "the file changed since you opened it",
			Step: "your draft is still here; open the current file in a new tab, carry your edit over and save there", Link: "/workflows/edit/" + v.Def.Name, LinkText: "Open the current file", NewTab: true}
	case errors.Is(err, formula.ErrExists):
		v.NameError = fmt.Sprintf("workflow %q already exists; choose another name", v.Def.Name)
		v.Result = &outcome{Kind: kindRefused, Title: "Not saved", Why: v.NameError, Step: "rename it, then preview again"}
	case errors.As(err, new(*fs.PathError)), errors.As(err, new(*os.LinkError)):
		s.cfg.Log.Printf("web: save workflow %s: %v", v.Def.Name, err)
		v.Result = &outcome{Kind: kindError, Title: "Not saved", Why: "munsu could not write the file; see munsu serve logs", Step: "check the home with munsu doctor"}
		return http.StatusInternalServerError
	default:
		v.Result = &outcome{Kind: kindRefused, Title: "Not saved", Why: err.Error()}
	}
	return http.StatusConflict
}

// stepAt is the index of the step err is about, -1 for none.
func stepAt(d formula.Definition, err error) int {
	m := stepInError.FindStringSubmatch(err.Error())
	if m == nil {
		return -1
	}
	return slices.IndexFunc(d.Steps, func(s formula.Step) bool { return s.ID == m[1] })
}

// lines is s with the line ends a browser posts turned back into newlines.
func unCRLF(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// typed is what a field now holds: was, unless the form posted something else than it showed
// for was, so a value a browser cannot carry exactly is not changed by an edit of another.
func typed(r *http.Request, key, was string, oneLine bool) string {
	if !r.PostForm.Has(key) {
		return was
	}
	clean := func(s string) string {
		s = strings.ReplaceAll(unCRLF(s), "\r", "\n")
		if oneLine {
			s = strings.ReplaceAll(s, "\n", "")
		}
		return s
	}
	// A page shows NUL as the replacement character.
	shown := func(s string) string { return strings.ReplaceAll(clean(s), "\x00", "\ufffd") }
	if got := clean(r.PostForm.Get(key)); shown(got) != shown(was) {
		return got
	}
	return was
}

// applyStep writes the selected step's fields into the draft. It is false when a field could
// not be taken, which keeps the action from going on.
func (v *editorView) applyStep(r *http.Request) bool {
	if v.Sel < 0 || v.Sel >= len(v.Def.Steps) || !r.PostForm.Has("stepid") {
		return true
	}
	ok := true
	// The id first, so what follows names the step as the page will.
	if old, id := v.Def.Steps[v.Sel].ID, typed(r, "stepid", v.Def.Steps[v.Sel].ID, true); id != old {
		if id == "" || slices.ContainsFunc(v.Def.Steps, func(x formula.Step) bool { return x.ID == id }) {
			v.TypedID, ok = id, false
			v.Notes = append(v.Notes, fmt.Sprintf("Step id %q is empty or taken; the step is still %q.", id, old))
		} else {
			v.rename(old, id)
		}
	}
	st := v.Def.Steps[v.Sel]
	was := st
	st.Kind = formula.Kind(typed(r, "kind", cmp.Or(string(st.Kind), "task"), true))
	if st.Kind == formula.KindTask && was.Kind == "" {
		st.Kind = ""
	}
	st.Brief = typed(r, "brief", st.Brief, false)
	st.Layout = typed(r, "layout", st.Layout, true)
	st.Profile = typed(r, "profile", st.Profile, true)
	st.Of = typed(r, "of", st.Of, true)
	st.Join = formula.Join(typed(r, "join", string(st.Join), true))
	if r.PostForm.Has("has-trigger") {
		st.Trigger = r.PostForm.Has("trigger")
	}
	if r.PostForm.Has("has-needs") {
		var needs []string
		posted := r.PostForm["need"]
		for _, id := range append(slices.Clone(st.Needs), posted...) {
			if slices.Contains(posted, id) && !slices.Contains(needs, id) {
				needs = append(needs, id)
			}
		}
		if !slices.Equal(slices.Compact(slices.Sorted(slices.Values(st.Needs))), slices.Sorted(slices.Values(needs))) {
			st.Needs = needs
		}
	}
	for _, n := range []struct {
		key string
		to  *int
	}{{"retry", &st.Retry}, {"repair", &st.Repair}} {
		if !r.PostForm.Has(n.key) {
			continue
		}
		got, err := strconv.Atoi(cmp.Or(field(r, n.key), "0"))
		if err != nil {
			v.Notes, ok = append(v.Notes, fmt.Sprintf("%s %q is not a number; kept %d.", n.key, field(r, n.key), *n.to)), false
			continue
		}
		*n.to = got
	}
	if r.PostForm.Has("when") {
		shown := ""
		if st.When != nil {
			shown = st.When.Step + "|" + string(st.When.Outcome)
		}
		got := r.PostForm.Get("when")
		switch i := strings.LastIndexByte(got, '|'); {
		case got != shown && i < 0:
			st.When = nil
		case got != shown:
			st.When = &formula.When{Step: got[:i], Outcome: formula.Outcome(got[i+1:])}
			if !slices.Contains(st.Needs, st.When.Step) {
				st.Needs = append(slices.Clone(st.Needs), st.When.Step)
				v.Notes = append(v.Notes, st.ID+" now needs "+st.When.Step+", which it branches on.")
			}
		case st.When != nil && slices.Contains(was.Needs, st.When.Step) && !slices.Contains(st.Needs, st.When.Step):
			v.Notes = append(v.Notes, st.ID+" no longer needs "+st.When.Step+", so its condition on it is dropped.")
			st.When = nil
		}
	}
	for _, id := range append(slices.Clone(st.Needs), st.Of) {
		if id == "" || id == was.Of || slices.Contains(was.Needs, id) {
			continue
		}
		if loop := v.loop(id, st.ID); loop != "" {
			v.Notes, ok = append(v.Notes, loop), false
			st.Needs, st.Of, st.When, st.Join = was.Needs, was.Of, was.When, was.Join
			break
		}
	}
	if st.Join == formula.JoinAny && len(st.Needs) < 2 && len(was.Needs) >= 2 {
		st.Join = ""
		v.Notes = append(v.Notes, st.ID+" has fewer than 2 needs, so it no longer joins any.")
	}
	if st.Kind != was.Kind {
		v.dropForKind(&st)
	}
	v.Def.Steps[v.Sel] = st

	return ok
}

// loop says why the step to cannot wait on the step from: from waits on to already. It is "" when it can.
func (v *editorView) loop(from, to string) string {
	chain := formula.Chain(v.Def.Steps, from, to)
	if chain == nil {
		return ""
	}
	return fmt.Sprintf("%s cannot wait on %s, which would close a cycle: %s.", to, from, strings.Join(append([]string{to}, chain...), " waits on "))
}

// connect makes the step at index to wait on the one at from, or no longer wait on it if it does.
// A gate with no target takes the task it is connected to as its target.
func (v *editorView) connect(from, to string) bool {
	i, err := strconv.Atoi(from)
	j, err2 := strconv.Atoi(to)
	if err != nil || err2 != nil || min(i, j) < 0 || max(i, j) >= len(v.Def.Steps) {
		v.Notes = append(v.Notes, "Nothing connected: there is no such step.")
		return false
	}
	st, id := &v.Def.Steps[j], v.Def.Steps[i].ID
	if slices.Contains(st.Needs, id) || st.Of == id {
		v.Sel, v.Notes = j, append(append(v.Notes, st.ID+" no longer waits on "+id+"."), unlinkEffects(*st, id)...)
		unlink(st, id)
		return true
	}
	if loop := v.loop(id, st.ID); loop != "" {
		v.Notes = append(v.Notes, loop)
		return false
	}
	if slices.Contains(gateKinds, st.Kind) && st.Of == "" && kindName(v.Def.Steps[i]) == string(formula.KindTask) {
		st.Of = id
	} else {
		st.Needs = append(slices.Clone(st.Needs), id)
	}
	v.Sel, v.Notes = j, append(v.Notes, st.ID+" now waits on "+id+".")
	return true
}

// unlinkEffects says what unlink takes from st besides its wait on the step id.
func unlinkEffects(st formula.Step, id string) (out []string) {
	if st.Join == formula.JoinAny && len(st.Needs) == 2 && slices.Contains(st.Needs, id) {
		out = append(out, st.ID+" no longer joins any.")
	}
	if st.When != nil && st.When.Step == id {
		out = append(out, st.ID+" loses its condition and runs whatever the outcome.")
	}
	if st.Of == id {
		out = append(out, st.ID+" loses its gate target; choose another task before saving.")
	}
	return out
}

// unlink drops every reference of st to the step id.
func unlink(st *formula.Step, id string) {
	if slices.Contains(st.Needs, id) {
		st.Needs = slices.DeleteFunc(slices.Clone(st.Needs), func(n string) bool { return n == id })
		if st.Join == formula.JoinAny && len(st.Needs) < 2 {
			st.Join = ""
		}
	}
	if st.When != nil && st.When.Step == id {
		st.When = nil
	}
	if st.Of == id {
		st.Of = ""
	}
}

// dropForKind drops the fields st's kind cannot have, and says which.
func (v *editorView) dropForKind(st *formula.Step) {
	var dropped []string
	drop := func(had bool, name string) {
		if had {
			dropped = append(dropped, name)
		}
	}
	switch {
	case slices.Contains(gateKinds, st.Kind):
		drop(st.Brief != "", "brief")
		drop(st.Layout != "", "layout")
		drop(st.Profile != "", "profile")
		drop(st.Retry != 0, "retry")
		drop(st.Repair != 0, "repair")
		st.Brief, st.Layout, st.Profile, st.Retry, st.Repair = "", "", "", 0, 0
		if st.Kind == formula.KindApproval {
			drop(st.Trigger, "trigger")
			st.Trigger = false
		}
	case st.Kind == formula.KindTask || st.Kind == "":
		drop(st.Of != "", "gate target")
		drop(st.Trigger, "trigger")
		st.Of, st.Trigger = "", false
	}
	if len(dropped) > 0 {
		v.Notes = append(v.Notes, fmt.Sprintf("A %s step has no %s; dropped from %s.", kindName(*st), strings.Join(dropped, ", "), st.ID))
	}
}

// rename gives the selected step the id to, in every step that names it too, unless another step
// still holds the old id.
func (v *editorView) rename(from, to string) {
	v.Def.Steps[v.Sel].ID = to
	if slices.ContainsFunc(v.Def.Steps, func(x formula.Step) bool { return x.ID == from }) {
		return
	}
	var named []string
	for i := range v.Def.Steps {
		st := &v.Def.Steps[i]
		hit := false
		if j := slices.Index(st.Needs, from); j >= 0 {
			st.Needs = slices.Clone(st.Needs)
			st.Needs[j], hit = to, true
		}
		if st.Of == from {
			st.Of, hit = to, true
		}
		if st.When != nil && st.When.Step == from {
			st.When, hit = &formula.When{Step: to, Outcome: st.When.Outcome}, true
		}
		if hit {
			named = append(named, st.ID)
		}
	}
	if len(named) > 0 {
		v.Notes = append(v.Notes, fmt.Sprintf("Renamed %s to %s in %s.", from, to, strings.Join(named, ", ")))
	}
}

func (v *editorView) addStep() {
	id := ""
	for n := len(v.Def.Steps) + 1; ; n++ {
		id = "step-" + strconv.Itoa(n)
		if !slices.ContainsFunc(v.Def.Steps, func(x formula.Step) bool { return x.ID == id }) {
			break
		}
	}
	v.Def.Steps = append(v.Def.Steps, formula.Step{ID: id})
	v.Sel = len(v.Def.Steps) - 1
}

// removalEffects says what removing the step at i does to the steps that name it.
func removalEffects(steps []formula.Step, i int) []string {
	if i < 0 || i >= len(steps) {
		return nil
	}
	id := steps[i].ID
	out := []string{"Step " + id + " and what it holds are removed from the draft."}
	for j, st := range steps {
		if j == i {
			continue
		}
		if slices.Contains(st.Needs, id) {
			out = append(out, st.ID+" no longer needs "+id+".")
		}
		out = append(out, unlinkEffects(st, id)...)
	}
	return out
}

func (v *editorView) removeStep() {
	if v.Sel < 0 || v.Sel >= len(v.Def.Steps) {
		return
	}
	effects := removalEffects(v.Def.Steps, v.Sel)
	id := v.Def.Steps[v.Sel].ID
	v.Def.Steps = slices.Delete(v.Def.Steps, v.Sel, v.Sel+1)
	v.Notes = append(v.Notes, effects...)
	// Another step of the same id keeps its references.
	if slices.ContainsFunc(v.Def.Steps, func(x formula.Step) bool { return x.ID == id }) {
		return
	}
	for i := range v.Def.Steps {
		unlink(&v.Def.Steps[i], id)
	}
}

// varNames are the draft's variables in the order the form numbers them.
func varNames(d formula.Definition) []string { return slices.Sorted(maps.Keys(d.Vars)) }

func (v *editorView) applyVars(r *http.Request) {
	for i, name := range varNames(v.Def) {
		key := "var-" + strconv.Itoa(i)
		if r.PostForm.Get(key) != name {
			continue
		}
		was := v.Def.Vars[name]
		old := ""
		if was.Default != nil {
			old = *was.Default
		}
		text := typed(r, "default-"+strconv.Itoa(i), old, false)
		// Text typed for a variable that had no default gives it one.
		if r.PostForm.Has("has-default-"+strconv.Itoa(i)) || was.Default == nil && text != "" {
			v.Def.Vars[name] = formula.Variable{Default: &text}
		} else {
			v.Def.Vars[name] = formula.Variable{}
		}
	}
}

func (v *editorView) addVar(name string) int {
	probe := formula.Definition{Name: "a", Vars: map[string]formula.Variable{name: {}}, Steps: []formula.Step{{ID: "a", Brief: "a"}}}
	if _, ok := v.Def.Vars[name]; ok || probe.Check() != nil {
		v.Notes = append(v.Notes, fmt.Sprintf("No variable added: %q is there already, or is not letters, digits and underscores starting with no digit.", name))
		return http.StatusBadRequest
	}
	if v.Def.Vars == nil {
		v.Def.Vars = map[string]formula.Variable{}
	}
	v.Def.Vars[name] = formula.Variable{}
	return http.StatusOK
}

// choice is an option of a select, or a need's checkbox.
type choice struct {
	Value, Label string
	On           bool
}

// kindChoices and the rest keep a value the draft holds that the list lacks, so showing a broken
// draft never changes it.
func withHeld(cs []choice, value, label string) []choice {
	if slices.ContainsFunc(cs, func(c choice) bool { return c.Value == value }) {
		return cs
	}
	return append(cs, choice{value, label, true})
}

func chosen(cs []choice, value string) []choice {
	for i := range cs {
		cs[i].On = cs[i].Value == value
	}
	return withHeld(cs, value, value+" (not valid)")
}

func kindChoices(st formula.Step) []choice {
	cs := []choice{{Value: "task", Label: "task"}}
	for _, k := range gateKinds {
		cs = append(cs, choice{Value: string(k), Label: string(k) + " gate"})
	}
	return chosen(cs, kindName(st))
}

func ofChoices(d formula.Definition, st formula.Step) []choice {
	cs := []choice{{Value: "", Label: "choose a task step"}}
	for _, o := range d.Steps {
		if o.ID != st.ID && kindName(o) == string(formula.KindTask) {
			cs = append(cs, choice{Value: o.ID, Label: o.ID})
		}
	}
	return chosen(cs, st.Of)
}

func needChoices(d formula.Definition, st formula.Step) []choice {
	var cs []choice
	for _, o := range d.Steps {
		if o.ID != st.ID {
			cs = append(cs, choice{o.ID, o.ID + " (" + kindName(o) + ")", slices.Contains(st.Needs, o.ID)})
		}
	}
	for _, id := range st.Needs {
		cs = withHeld(cs, id, id+" (not a step it can need)")
	}
	return cs
}

func whenChoices(d formula.Definition, st formula.Step) []choice {
	cs := []choice{{Value: "", Label: "always"}}
	for _, o := range d.Steps {
		for _, outcome := range outcomesOf(o.Kind) {
			if o.ID != st.ID {
				cs = append(cs, choice{Value: o.ID + "|" + string(outcome), Label: "when " + o.ID + " is " + string(outcome)})
			}
		}
	}
	value := ""
	if st.When != nil {
		value = st.When.Step + "|" + string(st.When.Outcome)
	}
	return chosen(cs, value)
}

func profileChoices(profiles []choice, st formula.Step) []choice {
	return chosen(append([]choice{{Value: "", Label: "none: as the layout and config.yaml say"}}, profiles...), st.Profile)
}

func joinChoices(st formula.Step) []choice {
	return chosen([]choice{{Value: "", Label: "all of its needs ran"}, {Value: "any", Label: "any one ran, the rest skipped"}, {Value: "all", Label: "all (written out)"}}, string(st.Join))
}

// stepSummary is a step's references in words, for the list a screen reader reads.
func stepSummary(st formula.Step) string {
	s := st.ID + ", " + kindName(st)
	if st.Of != "" {
		s += ", gates " + st.Of
	}
	if len(st.Needs) > 0 {
		s += ", needs " + strings.Join(st.Needs, " and ")
		if st.Join == formula.JoinAny {
			s += " (any)"
		}
	}
	if st.When != nil {
		s += ", when " + st.When.Step + " is " + string(st.When.Outcome)
	}
	return s
}
