package web

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/formula"
)

// The diagram's grid; two columns fit a phone. Every layer shares the columns, so the space between two columns is free
// from top to bottom: an edge that passes a layer runs down it, never behind a box.
const (
	boxW, boxH      = 144, 56
	gapX, gapY      = 20, 48
	diagramMargin   = 16
	maxDiagramEdges = 3000
	// The edges of one box run across on a lane of their own, so they are told from those of
	// the boxes beside it where they cross; lanes repeat every diagramLanes boxes.
	diagramLanes, diagramLaneStep = 5, 5
)

type diagramView struct {
	Width, Height int
	Nodes         []diagramNode
	Edges         []diagramEdge
	// Omitted says why no diagram is drawn.
	Omitted string
}

type diagramNode struct {
	X, Y, H, Index int
	ID, Sub        string
	// Lines is the text of a drawn box, and New whether the drawing before had it not.
	Lines []string
	New   bool
	// Run is the agent and the time of a step that started, "" for any other.
	Run string
	// Label is the box's accessible name, in full.
	Label, Tone    string
	Picked, Broken bool
}

type diagramEdge struct {
	Path, Kind, Label string
	LabelX, LabelY    int
	New               bool
}

// placeGraph draws boxes and edges where g has them, layers downwards. A layer is as high as the
// highest of its boxes, and over box i is room for above(i) pixels of text.
func placeGraph(g formula.Graph, high, above func(int) int) diagramView {
	highs, room := make([]int, g.Depth), make([]int, g.Depth)
	for i, b := range g.Boxes {
		highs[b.Layer], room[b.Layer] = max(highs[b.Layer], high(i)), max(room[b.Layer], above(i))
	}
	for _, e := range g.Edges {
		if e.Back && g.Boxes[e.To].Layer == 0 {
			room[0] = max(room[0], above(e.To)+gapY-diagramMargin) // it comes in from over the first layer
		}
	}
	tops, y := make([]int, g.Depth), diagramMargin
	for l := range tops {
		tops[l] = y + room[l]
		y = tops[l] + highs[l] + gapY
	}
	v := diagramView{Width: 2*diagramMargin + g.Width*(boxW+gapX) - gapX, Height: y - gapY + diagramMargin}
	for i, b := range g.Boxes {
		v.Nodes = append(v.Nodes, diagramNode{X: diagramMargin + b.Slot*(boxW+gapX), Y: tops[b.Layer], H: highs[b.Layer], Index: i})
	}
	// The edges into a box arrive side by side, so their labels stay apart.
	into, port := make([]int, len(g.Boxes)), make([]int, len(g.Boxes))
	for _, e := range g.Edges {
		into[e.To]++
	}
	long := 0
	for _, e := range g.Edges {
		port[e.To]++
		from, to := v.Nodes[e.From], v.Nodes[e.To]
		sx, sy := from.X+boxW/2, from.Y+from.H
		tx, ty := to.X+boxW*port[e.To]/(into[e.To]+1), to.Y
		lane := ty - above(e.To) - 20 - diagramLaneStep*(g.Boxes[e.From].Slot%diagramLanes)
		var p strings.Builder
		fmt.Fprintf(&p, "M %d %d ", sx, sy)
		if g.Boxes[e.To].Layer != g.Boxes[e.From].Layer+1 {
			// One that goes round other layers has a rail of its own, so it is not taken for another.
			k := long % 3
			long++
			lane = ty - above(e.To) - 11 - 3*k
			fmt.Fprintf(&p, "V %d H %d ", sy+8+4*(g.Boxes[e.From].Slot%3), to.X-gapX/2-4+4*k)
		}
		fmt.Fprintf(&p, "V %d H %d V %d", lane, tx, ty)
		v.Edges = append(v.Edges, diagramEdge{Path: p.String(), LabelX: tx + 4, LabelY: ty - 6})
	}
	return v
}

// diagramOf draws steps as formula.Layout places them, layers downwards. state is the run state
// of each step, "" without a run.
func diagramOf(steps []formula.Step, state func(int) (text, tone string)) diagramView {
	g := formula.Layout(steps)
	if len(g.Edges) > maxDiagramEdges {
		return diagramView{Omitted: fmt.Sprintf("No diagram: %d links between steps are too many to draw. The steps are listed below.", len(g.Edges))}
	}
	if len(steps) == 0 {
		return diagramView{Omitted: "No steps yet."}
	}
	v := placeGraph(g, func(int) int { return boxH }, func(int) int { return 0 })
	for i, s := range steps {
		n := &v.Nodes[i]
		n.ID, n.Sub = s.ID, kindName(s)
		if s.Join == formula.JoinAny {
			n.Sub += " · any need"
		}
		n.Label = s.ID + ", " + kindName(s)
		if state != nil {
			text, tone := state(i)
			n.Sub, n.Label, n.Tone = n.Sub+" · "+text, n.Label+", "+text, tone
		}
	}
	for i, e := range g.Edges {
		d := &v.Edges[i]
		switch {
		case e.Back:
			d.Kind = "back"
		case e.Outcome != "":
			d.Kind, d.Label = "branch", string(e.Outcome)
		case e.Of:
			d.Kind, d.Label = "of", "gates"
		}
	}
	return v
}

func kindName(s formula.Step) string {
	if s.Kind == "" {
		return string(formula.KindTask)
	}
	return string(s.Kind)
}

func itoa(n int) string { return strconv.Itoa(n) }
