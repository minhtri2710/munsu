package web

import (
	"encoding/json"
	"html"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/formula"
)

// editorFields is what a browser would post from the editor body shows: every hidden, text and
// checked input, textarea and selected option of its form.
func editorFields(t *testing.T, body string) url.Values {
	t.Helper()
	v := url.Values{}
	attr := func(tag, name string) (string, bool) {
		m := regexp.MustCompile(`\s` + name + `(="([^"]*)")?([\s>/]|$)`).FindStringSubmatch(tag)
		if m == nil {
			return "", false
		}
		return html.UnescapeString(m[2]), true
	}
	for _, tag := range regexp.MustCompile(`<input[^>]*>`).FindAllString(body, -1) {
		name, ok := attr(tag, "name")
		kind, _ := attr(tag, "type")
		_, checked := attr(tag, "checked")
		if !ok || kind == "checkbox" && !checked {
			continue
		}
		value, has := attr(tag, "value")
		if kind == "checkbox" && !has {
			value = "on"
		}
		v.Add(name, value)
	}
	for _, m := range regexp.MustCompile(`(?s)<textarea[^>]*name="([^"]*)"[^>]*>(.*?)</textarea>`).FindAllStringSubmatch(body, -1) {
		// A browser drops the newline that opens a textarea and posts line ends as CRLF.
		v.Add(m[1], strings.ReplaceAll(strings.TrimPrefix(strings.ReplaceAll(html.UnescapeString(m[2]), "\x00", "\ufffd"), "\n"), "\n", "\r\n"))
	}
	for _, m := range regexp.MustCompile(`(?s)<select[^>]*name="([^"]*)"[^>]*>(.*?)</select>`).FindAllStringSubmatch(body, -1) {
		options := regexp.MustCompile(`<option[^>]*>`).FindAllString(m[2], -1)
		chosen := options[0]
		for _, o := range options {
			if _, ok := attr(o, "selected"); ok {
				chosen = o
			}
		}
		value, _ := attr(chosen, "value")
		v.Add(m[1], value)
	}
	return v
}

func draftIn(t *testing.T, body string) formula.Definition {
	t.Helper()
	var d formula.Definition
	noErr(t, json.Unmarshal([]byte(editorFields(t, body).Get("draft")), &d))
	return d
}

// TestWorkflowEditor drives the editor as its page posts it: the draft lives in the form, only a
// previewed save writes, and each refusal keeps the draft and sits beside the post that holds.
func TestWorkflowEditor(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	var body string
	get := func(path string, code int) {
		t.Helper()
		res, out := do(t, browser, r.srv, call{"GET", path, nil, nil})
		if res.StatusCode != code {
			t.Fatalf("GET %s: %d, want %d: %s", path, res.StatusCode, code, out)
		}
		body = out
	}
	// post sends the page's fields with set over them, as the button do would.
	post := func(do_ string, set url.Values, code int, want ...string) {
		t.Helper()
		form := editorFields(t, body)
		for k, v := range set {
			form[k] = v
		}
		form.Set("do", do_)
		res, out := do(t, browser, r.srv, call{"POST", "/workflows/editor", hx, form})
		if res.StatusCode != code {
			t.Fatalf("%s: %d, want %d: %s", do_, res.StatusCode, code, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Fatalf("%s: no %q in %s", do_, w, out)
			}
		}
		body = out
	}
	path := r.h.Formulas("flow.yaml")
	file := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	noErr(t, os.MkdirAll(r.h.Formulas(), 0o700))
	noErr(t, os.WriteFile(r.h.Formulas("taken.yaml"), []byte("name: taken\nsteps: [{id: a, brief: x}]\n"), 0o600))

	// Create: a task, a review gate and two branches.
	get("/workflows/create", 200)
	hostile := "\n  <script>x</script> & \"q\" ${topic}\n\ttab\x00"
	post("add", url.Values{"formula": {"taken"}, "stepid": {"build"}, "brief": {hostile}}, 200, "already exists")
	post("preview", nil, 400, "already exists")
	post("preview", url.Values{"formula": {""}}, 400, "name the workflow")
	post("add", url.Values{"formula": {"flow"}}, 200)
	if strings.Contains(body, "already exists") || strings.Contains(body, "<script>x") {
		t.Fatalf("name note or unescaped text: %s", body)
	}
	post("var-add", url.Values{"newvar": {"bad name"}}, 400, "No variable added")
	post("var-add", url.Values{"newvar": {"topic"}}, 200)
	post("pick:1", url.Values{"default-0": {"a b"}}, 200)
	if strings.Contains(body, "name=\"profile\"") {
		t.Error("a profile is asked for and config.yaml has none")
	}
	cfg, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(cfg, "profiles:\n  cheap: {harness: fake, use: \"small <edits>\"}\n"...), 0o600))
	post("apply", nil, 200, "<option value=\"cheap\">cheap: fake · small &lt;edits&gt;</option>")
	post("apply", url.Values{"profile": {"cheap"}}, 200, "<option value=\"cheap\" selected>")
	if got := draftIn(t, body).Steps[1].Profile; got != "cheap" {
		t.Errorf("the draft has profile %q, want cheap", got)
	}
	noErr(t, os.WriteFile(r.h.Config(), cfg, 0o600))
	post("apply", nil, 200, "<option value=\"cheap\" selected>")
	post("apply", url.Values{"stepid": {"review"}, "kind": {"review"}, "brief": {"stray"}}, 200, "no brief, profile; dropped from review")
	post("apply", url.Values{"of": {"build"}}, 200)
	post("pick:2", nil, 200)
	post("apply", url.Values{"stepid": {"ship"}, "when": {"review|pass"}, "brief": {"ship it"}}, 200, "ship now needs review")
	post("add", nil, 200)
	post("apply", url.Values{"stepid": {"fix"}, "when": {"review|fail"}, "brief": {"fix it"}}, 200)
	if file() != "" {
		t.Fatal("written before a save")
	}
	// A save writes only what its preview showed.
	post("save", nil, 409, "changed since its preview")
	post("preview", nil, 200, "Preview YAML", "value=\"save\"")
	if strings.Contains(body, "<script>x") {
		t.Fatalf("unescaped preview: %s", body)
	}
	post("save", nil, 200, "Saved flow", "href=\"/workflows/new/flow\"")
	d, err := formula.Load(r.h, "flow")
	noErr(t, err)
	if d.Steps[0].Brief != hostile || *d.Vars["topic"].Default != "a b" || d.Steps[1].Of != "build" || d.Steps[2].When.Outcome != formula.OutcomePass || d.Steps[3].When.Outcome != formula.OutcomeFail {
		t.Fatalf("saved brief %q want %q, %d steps %+v", d.Steps[0].Brief, hostile, len(d.Steps), d.Steps[1:])
	}

	// Edit the same page again: a second save works, and a rename follows its references.
	post("pick:1", nil, 200)
	post("apply", url.Values{"stepid": {"ship"}}, 400, "empty or taken")
	post("apply", url.Values{"stepid": {"check-it"}}, 200, "Renamed review to check-it in ship, fix")
	post("preview", nil, 200)
	post("save", nil, 200, "Saved flow")
	d, err = formula.Load(r.h, "flow")
	noErr(t, err)
	if d.Steps[2].When.Step != "check-it" || d.Steps[3].Needs[0] != "check-it" || d.Steps[0].Brief != hostile {
		t.Fatalf("renamed %+v", d)
	}

	// Connecting two steps is one post, by index; again it disconnects them, and a cycle is refused by
	// a drag and by the form alike. The earlier draft is what an undo goes back to.
	was := editorFields(t, body).Get("draft")
	post("connect:2:3", nil, 200, "fix now waits on ship")
	joined := editorFields(t, body).Get("draft")
	post("connect:3:0", nil, 400, "would close a cycle: build waits on fix waits on check-it waits on build.")
	post("pick:0", nil, 200)
	post("apply", url.Values{"need": {"fix"}, "brief": {"kept"}}, 400, "would close a cycle", "kept")
	post("connect:0:9", nil, 400, "no such step")
	post("undo", url.Values{"draft": {`{"x":1}`}}, 400, "the draft did not read")
	get("/workflows/edit/flow", 200)
	post("undo", url.Values{"draft": {joined}, "brief": {"typed"}}, 200, "Unsaved changes")
	if got := editorFields(t, body).Get("draft"); got != joined {
		t.Fatalf("undo: %s, want %s", got, joined)
	}
	post("connect:2:3", nil, 200, "fix no longer waits on ship")
	if got := editorFields(t, body).Get("draft"); got != was {
		t.Fatalf("disconnected: %s, want %s", got, was)
	}
	post("connect:0:1", nil, 200, "check-it no longer waits on build", "check-it loses its gate target")
	if draftIn(t, body).Steps[1].Of != "" {
		t.Fatal("still gates build")
	}
	post("connect:0:1", nil, 200)
	if d := draftIn(t, body).Steps[1]; d.Of != "build" || len(d.Needs) != 0 {
		t.Fatalf("gate connected as %+v", d)
	}
	connected := editorFields(t, body).Get("draft")
	post("connect:1:2", nil, 200, "ship no longer waits on check-it", "ship loses its condition")
	post("undo", url.Values{"draft": {connected}}, 200)
	post("pick:1", nil, 200)

	// Removing a step others name says how they change, and only then changes them.
	post("remove", nil, 200, "ship no longer needs check-it", "ship loses its condition")
	if len(draftIn(t, body).Steps) != 4 {
		t.Fatal("removed before its confirmation")
	}
	post("remove-confirm", nil, 200, "Unsaved changes")
	kept := draftIn(t, body)
	if len(kept.Steps) != 3 || kept.Steps[1].When != nil || len(kept.Steps[1].Needs) != 0 {
		t.Fatalf("after removal %+v", kept.Steps)
	}
	post("pick:0", nil, 200)
	post("remove", nil, 200)
	post("remove-confirm", nil, 200)
	post("remove", nil, 200)
	post("remove-confirm", nil, 200)
	post("apply", url.Values{"brief": {""}}, 200, "Not ready to save", "empty brief")
	post("save", nil, 400, "Not saved")

	// A file changed outside is never overwritten, and the draft stays.
	get("/workflows/edit/flow", 200)
	before := file()
	post("apply", url.Values{"brief": {"mine"}}, 200)
	noErr(t, os.WriteFile(path, []byte(before+"\n"), 0o600))
	post("preview", nil, 200)
	post("save", nil, 409, "changed since you opened it", "target=\"_blank\"", "mine")
	if file() != before+"\n" {
		t.Fatal("overwrote a changed file")
	}
	if editorFields(t, body).Get("previewed") != "" {
		t.Fatal("a save offered after a stale refusal")
	}

	// A file removed outside is saved again only as a new one, on a second look.
	get("/workflows/edit/flow", 200)
	noErr(t, os.Remove(path))
	post("preview", nil, 200)
	post("save", nil, 409, "was removed since you opened it")
	if file() != "" {
		t.Fatal("saved over a removal at once")
	}
	post("preview", nil, 200)
	post("save", nil, 200, "Saved flow")

	// Comments are lost only once confirmed.
	noErr(t, os.WriteFile(path, []byte("# keep me\n"+before), 0o600))
	get("/workflows/edit/flow", 200)
	post("apply", url.Values{"brief": {"mine"}}, 200)
	post("preview", nil, 200)
	post("save", nil, 409, "drops its comments", "value=\"save-lossy\"")
	if !strings.HasPrefix(file(), "# keep me") {
		t.Fatal("saved unconfirmed")
	}
	post("save-lossy", nil, 200, "Saved flow")
	if strings.Contains(file(), "keep me") || !strings.Contains(file(), "mine") {
		t.Fatalf("confirmed save: %s", file())
	}

	// A file that fails validation opens to be repaired; one that does not parse does not.
	noErr(t, os.WriteFile(path, []byte("name: flow\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a, brief: stray, needs: [gone]}]\n"), 0o600))
	get("/workflows/edit/flow", 200)
	if f := editorFields(t, body); !strings.Contains(body, "takes no brief") || f.Get("sel") != "1" || f.Get("brief") != "stray" || !slices.Equal(f["need"], []string{"gone"}) {
		t.Fatalf("broken draft: %v %s", f, body)
	}
	get("/workflows", 200)
	if !strings.Contains(body, "href=\"/workflows/edit/flow\"") {
		t.Fatalf("no edit of a broken formula: %s", body)
	}
	noErr(t, os.WriteFile(path, []byte("name: flow\nsteps: [{id: a, brief: !!binary /w==}]\n"), 0o600))
	get("/workflows/edit/flow", 404)
	noErr(t, os.WriteFile(path, []byte("name: flow\ncolor: red\n"), 0o600))
	get("/workflows/edit/flow", 404)
	get("/workflows", 200)
	if strings.Contains(body, "href=\"/workflows/edit/flow\"") {
		t.Fatalf("edit of a file that does not parse: %s", body)
	}

	noErr(t, os.WriteFile(path, []byte("name: other\nsteps: [{id: a, brief: x}]\n"), 0o600))
	get("/workflows/edit/flow", 200)
	if !strings.Contains(body, "does not match filename") {
		t.Fatalf("no word of the name: %s", body)
	}

	// The page asks what became of the file it read.
	get("/workflows/edit/flow", 200)
	opened := editorFields(t, body).Get("opened")
	for _, tc := range []struct{ name, file, want string }{
		{"as it was", "", ""},
		{"another", "name: flow\nsteps: [{id: b, brief: x}]\n", "data-loads"},
		{"one that does not read", "steps: [", "does not read now"},
		{"none", "gone", "was removed"},
	} {
		switch tc.file {
		case "":
		case "gone":
			noErr(t, os.Remove(path))
		default:
			noErr(t, os.WriteFile(path, []byte(tc.file), 0o600))
		}
		get("/workflows/edit/flow?opened="+opened, 200)
		if !strings.Contains(body, tc.want) || (tc.want == "") != !strings.Contains(body, "data-changed") || strings.Contains(body, "<form") {
			t.Errorf("%s: %s", tc.name, body)
		}
	}

	// A plan keeps the block munsu wrote, whatever the page posts for it, and runs under its own ID.
	plan := formula.Definition{Name: "plan-1", Plan: &formula.Plan{ID: "838a01ea-7517-4c05-a4f8-c92aba805da1", Project: "app", Goal: "<b>ship</b>"}, Steps: []formula.Step{{ID: "a", Brief: "x"}}}
	_, err = formula.SavePlan(r.h, plan, "")
	noErr(t, err)
	get("/workflows/edit/plan-1", 200)
	post("apply", url.Values{"brief": {"edited"}}, 200)
	kept = draftIn(t, body)
	kept.Plan.Project = "other"
	forged, err := json.Marshal(kept)
	noErr(t, err)
	own := editorFields(t, body).Get("draft")
	post("preview", url.Values{"draft": {string(forged)}}, 200)
	post("save", nil, 409, "plan block")
	post("preview", url.Values{"draft": {own}}, 200)
	post("save", nil, 200, "Saved plan-1")
	if d, err := formula.Load(r.h, "plan-1"); err != nil || d.Steps[0].Brief != "edited" || *d.Plan != *plan.Plan {
		t.Fatalf("saved plan %+v, %v", d, err)
	}
	get("/workflows/new/plan-1", 200)
	if id := hiddenField(t, body, "id"); id != plan.Plan.ID {
		t.Fatalf("run form of a plan has id %s", id)
	}

	// The same guards as every changing route.
	get("/workflows/create", 200)
	form := editorFields(t, body)
	for _, tc := range []struct {
		name    string
		headers map[string]string
		form    url.Values
		code    int
	}{
		{"cross-origin", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, form, 403},
		{"over the limit", hx, url.Values{"draft": {strings.Repeat("x", maxEditorForm)}}, 413},
		{"no draft", hx, url.Values{}, 400},
		{"holds", hx, form, 200},
	} {
		res, out := do(t, browser, r.srv, call{"POST", "/workflows/editor", tc.headers, tc.form})
		if res.StatusCode != tc.code {
			t.Errorf("%s: %d, want %d: %.300s", tc.name, res.StatusCode, tc.code, out)
		}
	}
}

// A workflow with too many links to draw still lets each step be chosen.
func TestEditorWithoutDiagram(t *testing.T) {
	var d formula.Definition
	for i := range 80 {
		st := formula.Step{ID: "s" + itoa(i), Brief: "x"}
		for _, before := range d.Steps {
			st.Needs = append(st.Needs, before.ID)
		}
		d.Steps = append(d.Steps, st)
	}
	for _, size := range []int{77, 80} {
		few := d
		few.Steps = d.Steps[:size]
		v := editorView{Def: few, Diagram: diagramOf(few.Steps, nil)}
		var b strings.Builder
		noErr(t, editorForm(v).Render(t.Context(), &b))
		omitted := size*(size-1)/2 > maxDiagramEdges
		if got := strings.Contains(b.String(), "No diagram"); got != omitted || strings.Count(b.String(), `value="pick:`) != size {
			t.Fatalf("%d steps: omitted %v, %d ways to choose", size, got, strings.Count(b.String(), `value="pick:`))
		}
	}
}

// Boxes side by side run their edges across on lanes of their own, so crossing edges are told
// apart, and the edges of one box share its lane.
func TestDiagramLanes(t *testing.T) {
	v := diagramOf([]formula.Step{{ID: "a"}, {ID: "b"}, {ID: "c", Needs: []string{"b"}}, {ID: "d", Needs: []string{"a", "b"}}}, nil)
	lane := func(i int) string {
		return regexp.MustCompile(`V (\d+) H \d+ V \d+$`).FindStringSubmatch(v.Edges[i].Path)[1]
	}
	// The edges, in order: b to c, a to d, b to d.
	if len(v.Edges) != 3 || lane(0) != lane(2) || lane(0) == lane(1) {
		t.Fatalf("edges %+v", v.Edges)
	}
	// Every lane runs above the labels, which are about 12 high.
	for i, e := range v.Edges {
		if y, err := strconv.Atoi(lane(i)); err != nil || y > e.LabelY-12 {
			t.Fatalf("edge %d runs through its label: %+v", i, e)
		}
	}
}
