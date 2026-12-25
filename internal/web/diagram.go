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
	X, Y, Index int
	ID, Sub     string
	// Run is the agent and the time of a step that started, "" for any other.
	Run string
	// Label is the box's accessible name, in full.
	Label, Tone    string
	Picked, Broken bool
}

type diagramEdge struct {
	Path, Kind, Label string
	LabelX, LabelY    int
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
	x := func(i int) int { return diagramMargin + g.Boxes[i].Slot*(boxW+gapX) }
	y := func(i int) int { return diagramMargin + g.Boxes[i].Layer*(boxH+gapY) }
	v := diagramView{Width: 2*diagramMargin + g.Width*(boxW+gapX) - gapX, Height: 2*diagramMargin + g.Depth*(boxH+gapY) - gapY}
	for i, s := range steps {
		n := diagramNode{X: x(i), Y: y(i), Index: i, ID: s.ID, Sub: kindName(s)}
		if s.Join == formula.JoinAny {
			n.Sub += " · any need"
		}
		n.Label = s.ID + ", " + kindName(s)
		if state != nil {
			text, tone := state(i)
			n.Sub, n.Label, n.Tone = n.Sub+" · "+text, n.Label+", "+text, tone
		}
		v.Nodes = append(v.Nodes, n)
	}
	// The edges into a box arrive side by side, so their labels stay apart.
	into, port := make([]int, len(steps)), make([]int, len(steps))
	for _, e := range g.Edges {
		into[e.To]++
	}
	for _, e := range g.Edges {
		port[e.To]++
		sx, sy := x(e.From)+boxW/2, y(e.From)+boxH
		tx, ty := x(e.To)+boxW*port[e.To]/(into[e.To]+1), y(e.To)
		lane := ty - 20 - diagramLaneStep*(g.Boxes[e.From].Slot%diagramLanes)
		var p strings.Builder
		fmt.Fprintf(&p, "M %d %d ", sx, sy)
		if g.Boxes[e.To].Layer != g.Boxes[e.From].Layer+1 {
			fmt.Fprintf(&p, "V %d H %d ", sy+gapY/4, x(e.To)-gapX/2)
		}
		fmt.Fprintf(&p, "V %d H %d V %d", lane, tx, ty)
		d := diagramEdge{Path: p.String(), LabelX: tx + 4, LabelY: ty - 6}
		switch {
		case e.Back:
			d.Kind = "back"
		case e.Outcome != "":
			d.Kind, d.Label = "branch", string(e.Outcome)
		case e.Of:
			d.Kind, d.Label = "of", "gates"
		}
		v.Edges = append(v.Edges, d)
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
