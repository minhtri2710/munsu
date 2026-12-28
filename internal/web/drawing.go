package web

import (
	"cmp"
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/task"
)

// A drawn box's text is broken at drawnCols columns of its fixed-width font, which fill boxW.
// labelRow is the height of one arrow's text over its box, labelLift how far over its arrowhead, and
// labelChar about the width of a column of it.
const (
	drawnCols, drawnLine, drawnPad = 18, 17, 18
	labelRow, labelLift, labelChar = 14, 6, 6
)

// drawingView is a diagram of a chat, and Says all of it in words.
type drawingView struct {
	diagramView
	Path, At, Name string
	Says           []string
}

// drawingOf draws d as a workflow is drawn, each box as high as its text. An arrow that leads back is
// one like the others here.
func drawingOf(chat string, d plan.Diagram) drawingView {
	steps, index := make([]formula.Step, len(d.Boxes)), map[string]int{}
	lines, words := make([][]string, len(d.Boxes)), make([]string, len(d.Boxes))
	for i, b := range d.Boxes {
		steps[i].ID, index[b.ID] = b.ID, i
		words[i] = cmp.Or(oneLine(task.Redacted(b.Text)), task.Redacted(b.ID))
		lines[i] = broken(words[i], drawnCols)
	}
	arrows, rows, next := map[[2]int]plan.Arrow{}, make([]int, len(d.Boxes)), make([][]int, len(d.Boxes))
	for _, a := range d.Arrows {
		from, to := index[a.From], index[a.To]
		next[from] = append(next[from], to)
		a.Text = oneLine(task.Redacted(a.Text))
		if arrows[[2]int{from, to}] = a; a.Text != "" {
			rows[to]++
		}
	}
	// Whoever reads it begins at what nothing leads to, or else at the first box. An arrow that comes
	// back to where he has been has no say in the order.
	var back []formula.Edge
	const onPath, read = 1, 2
	state := make([]int, len(d.Boxes))
	var follow func(int)
	follow = func(from int) {
		state[from] = onPath
		for _, to := range next[from] {
			if state[to] == onPath {
				back = append(back, formula.Edge{From: from, To: to, Back: true})
				continue
			}
			steps[to].Needs = append(steps[to].Needs, d.Boxes[from].ID)
			if state[to] == 0 {
				follow(to)
			}
		}
		state[from] = read
	}
	for i, b := range d.Boxes {
		if !slices.ContainsFunc(d.Arrows, func(a plan.Arrow) bool { return a.To == b.ID && a.From != b.ID }) {
			follow(i)
		}
	}
	for i := range d.Boxes {
		if state[i] == 0 {
			follow(i)
		}
	}
	g := formula.Layout(steps)
	g.Edges = append(g.Edges, back...)
	v := drawingView{Path: "/chats/" + chat + "/diagrams/" + d.Name, At: d.At.Format(time.RFC3339Nano), Name: d.Name}
	v.diagramView = placeGraph(g, func(i int) int { return max(len(lines[i])*drawnLine+drawnPad, 40) }, func(i int) int { return rows[i] * labelRow })
	says := func(s string, isNew bool) {
		if isNew {
			s += " (new)"
		}
		v.Says = append(v.Says, s)
	}
	for i := range v.Nodes {
		n := &v.Nodes[i]
		n.ID, n.Lines, n.New = task.Redacted(d.Boxes[i].ID), lines[i], slices.Contains(d.NewBoxes, d.Boxes[i].ID)
		says(words[i], n.New)
	}
	// Each text has a line of its own over the box, within its sides, at the arrow it is of.
	row := make([]int, len(d.Boxes))
	for i, e := range g.Edges {
		a, l := arrows[[2]int{e.From, e.To}], &v.Edges[i]
		l.New, l.Label = slices.Contains(d.NewArrows, [2]string{a.From, a.To}), a.Text
		said := words[e.From] + " → " + words[e.To]
		if l.Label != "" {
			row[e.To]++
			left, wide := v.Nodes[e.To].X, columns(l.Label)*labelChar
			l.LabelX = max(left, min(l.LabelX-4-wide/2, left+boxW-wide))
			l.LabelY -= labelLift + (rows[e.To]-row[e.To])*labelRow
			said += ": " + l.Label
		}
		says(said, l.New)
	}
	return v
}

// columns is how many s takes; what comes after the alphabets of one column counts as two.
func columns(s string) (n int) {
	for _, r := range s {
		n++
		if r >= 0x1100 {
			n++
		}
	}
	return n
}

// broken is s in lines of at most cols columns, broken at spaces where it can be.
func broken(s string, cols int) []string {
	lines := []string{""}
	last := func() *string { return &lines[len(lines)-1] }
	for _, word := range strings.Fields(s) {
		if *last() != "" {
			if columns(*last())+1+columns(word) <= cols {
				*last() += " "
			} else {
				lines = append(lines, "")
			}
		}
		for len(word) > 0 {
			_, n := utf8.DecodeRuneInString(word)
			if columns(*last())+columns(word[:n]) > cols {
				lines = append(lines, "")
			}
			*last() += word[:n]
			word = word[n:]
		}
	}
	return lines
}

// chatDiagram is the page of one diagram of a chat, which its canvas shows.
func (s *server) chatDiagram(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := task.LoadChat(s.cfg.Home, id); err != nil {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	d, err := plan.LoadDiagram(s.cfg.Home, id, r.PathValue("name"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.render(w, r, http.StatusNotFound, notFoundPage())
	case err != nil:
		s.cfg.Log.Printf("web: a diagram of chat %s: %v", id, err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Diagram", "This diagram does not read. Ask the agent to draw it again."))
	case r.Header.Get("HX-Request") != "" && r.FormValue("at") == d.At.Format(time.RFC3339Nano):
		w.WriteHeader(http.StatusNoContent) // it shows already
	case r.Header.Get("HX-Request") != "":
		s.render(w, r, http.StatusOK, drawing(drawingOf(id, d)))
	default:
		s.render(w, r, http.StatusOK, drawingPage(drawingOf(id, d)))
	}
}
