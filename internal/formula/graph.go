package formula

import "strings"

// Graph is a formula's steps placed for a diagram: a box for each step, in the order of the
// steps, and the edges between them. Depth is the number of layers and Width the most boxes one
// holds.
type Graph struct {
	Boxes        []Box
	Edges        []Edge
	Depth, Width int
}

// Box is where a step stands: its layer, after every step it waits on, and its place in that
// layer, in the order of the steps.
type Box struct{ Layer, Slot int }

// Edge says the step at To refers to the one at From, by index. Of marks the gate target,
// Outcome the branch To runs on, and Back an edge that closes a cycle, which the layers ignore.
// One pair of steps has one edge.
type Edge struct {
	From, To int
	Of       bool
	Outcome  Outcome
	Back     bool
}

// Layout places steps. It takes any draft: a reference to no step has no edge, a repeated id
// stands for its first step, and a cycle is broken at its Back edge. Each step and reference is
// visited once.
func Layout(steps []Step) Graph {
	index := make(map[string]int, len(steps))
	for i, s := range steps {
		if _, ok := index[s.ID]; !ok {
			index[s.ID] = i
		}
	}
	var g Graph
	// The edges into step i are g.Edges[first[i]:first[i+1]].
	first := make([]int, len(steps)+1)
	for i, s := range steps {
		at := map[int]int{}
		edge := func(id string) *Edge {
			from, ok := index[id]
			if !ok {
				return &Edge{}
			}
			e, ok := at[from]
			if !ok {
				e, at[from] = len(g.Edges), len(g.Edges)
				g.Edges = append(g.Edges, Edge{From: from, To: i})
			}
			return &g.Edges[e]
		}
		for _, id := range s.Needs {
			edge(id)
		}
		if s.Of != "" {
			edge(s.Of).Of = true
		}
		if s.When != nil {
			edge(s.When.Step).Outcome = s.When.Outcome
		}
		first[i+1] = len(g.Edges)
	}

	g.Boxes = make([]Box, len(steps))
	const onPath, placed = 1, 2
	state := make([]int, len(steps))
	var place func(int)
	place = func(i int) {
		state[i] = onPath
		for e := first[i]; e < first[i+1]; e++ {
			from := g.Edges[e].From
			if state[from] == onPath {
				g.Edges[e].Back = true
				continue
			}
			if state[from] != placed {
				place(from)
			}
			g.Boxes[i].Layer = max(g.Boxes[i].Layer, g.Boxes[from].Layer+1)
		}
		state[i] = placed
	}
	for i := range steps {
		if state[i] != placed {
			place(i)
		}
	}
	var widths []int
	for i := range g.Boxes {
		b := &g.Boxes[i]
		for len(widths) <= b.Layer {
			widths = append(widths, 0)
		}
		b.Slot = widths[b.Layer]
		widths[b.Layer]++
		g.Width = max(g.Width, widths[b.Layer])
	}
	g.Depth = len(widths)
	return g
}

// Wave is steps, by index and in their order, that wait only on steps of earlier waves, so none of them
// waits on another. Branched is whether how a gate ends decides which of them run.
type Wave struct {
	Steps    []int
	Branched bool
}

// Waves groups the steps of a definition that validates by when the earliest of them can start.
func Waves(steps []Step) []Wave {
	byID, chosen := make(map[string]Step, len(steps)), map[string]bool{}
	for _, s := range steps {
		byID[s.ID] = s
		if s.When != nil {
			chosen[s.When.Step] = true
		}
	}
	waits, after := waitsOf(steps, byID), make([]Step, len(steps))
	for i, s := range steps {
		after[i].ID = s.ID
		for _, at := range waits(s.ID) {
			if strings.HasPrefix(at, merged) {
				after[i].Needs = append(after[i].Needs, waits(at)...)
			} else {
				after[i].Needs = append(after[i].Needs, at)
			}
		}
	}
	g := Layout(after)
	out := make([]Wave, g.Depth)
	for i, b := range g.Boxes {
		out[b.Layer].Steps = append(out[b.Layer].Steps, i)
	}
	// What waits on a branch is of it, as far as this says: a join may still run whatever was chosen.
	for w := range out {
		for _, i := range out[w].Steps {
			for _, id := range after[i].Needs {
				if chosen[id] {
					chosen[steps[i].ID], out[w].Branched = true, true
				}
			}
		}
	}
	return out
}

// Chain is the ids from the step from back to the step to, each waiting on the next, nil when from
// does not wait on to. With one, making to wait on from would close a cycle.
func Chain(steps []Step, from, to string) []string {
	byID := make(map[string]Step, len(steps))
	for _, s := range steps {
		if _, ok := byID[s.ID]; !ok {
			byID[s.ID] = s
		}
	}
	seen := map[string]bool{}
	var walk func(string) []string
	walk = func(id string) []string {
		if id == to {
			return []string{id}
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		for _, next := range byID[id].edges() {
			if rest := walk(next); rest != nil {
				return append([]string{id}, rest...)
			}
		}
		return nil
	}
	return walk(from)
}
