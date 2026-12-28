package plan

import (
	"bytes"
	"cmp"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// Drawing is boxes and the arrows between them, which the agent of a chat draws for the Human to look
// at. Nothing runs, approves or plans by it.
type Drawing struct {
	Boxes  []DrawnBox `yaml:"boxes" json:"boxes"`
	Arrows []Arrow    `yaml:"arrows,omitempty" json:"arrows,omitempty"`
}

type DrawnBox struct {
	ID   string `yaml:"id" json:"id"`
	Text string `yaml:"text,omitempty" json:"text,omitempty"`
}

type Arrow struct {
	From string `yaml:"from" json:"from"`
	To   string `yaml:"to" json:"to"`
	Text string `yaml:"text,omitempty" json:"text,omitempty"`
}

// Diagram is a Drawing as its chat keeps it. NewBoxes and NewArrows are what the drawing it took
// the place of had not, or had with another text: ids, and pairs of them.
type Diagram struct {
	Name      string `yaml:"-"`
	At        time.Time
	Drawing   `yaml:",inline"`
	NewBoxes  []string    `yaml:"new_boxes,omitempty"`
	NewArrows [][2]string `yaml:"new_arrows,omitempty"`
}

const (
	// MaxDrawing bounds the text of a drawing.
	MaxDrawing    = 32 << 10
	maxDiagram    = 128 << 10
	maxDiagrams   = 20
	maxBoxes      = 40
	maxArrows     = 80
	maxBoxText    = 120
	maxArrowText  = 24
	drawingFormat = "send only boxes: [{id, text}] and arrows: [{from, to, text}]"
	letters       = "use 1-40 letters, digits, hyphens and underscores, a letter or digit first"
)

var (
	diagramName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	boxID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$`)
)

func parseDrawing(text []byte) (d Drawing, err error) {
	if len(text) > MaxDrawing {
		return d, refuse("draw less, or split it into two diagrams", "the drawing is over %d bytes", MaxDrawing)
	}
	if err := shown("the drawing", string(text)); err != nil {
		return d, err
	}
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(text)).Decode(&doc); err != nil {
		return d, refuse(`put each text in quotes, as in {id: ask, text: "Signed in?"}`, "the drawing is not YAML: %v", err)
	}
	if n := shared(&doc); n != nil {
		return d, refuse("write each value out where it is used", "line %d uses a YAML anchor, alias or merge key", n.Line)
	}
	if err := store.DecodeYAML(text, &d); err != nil {
		return d, refuse(drawingFormat, "the drawing does not read: %v", err)
	}
	if n := len(d.Boxes); n == 0 || n > maxBoxes {
		return d, refuse("draw less, or split it into two diagrams", "a diagram has 1 to %d boxes, not %d", maxBoxes, n)
	}
	if n := len(d.Arrows); n > maxArrows {
		return d, refuse("draw less, or split it into two diagrams", "a diagram has at most %d arrows, not %d", maxArrows, n)
	}
	ids := map[string]bool{}
	for _, b := range d.Boxes {
		switch {
		case !boxID.MatchString(b.ID):
			return d, refuse(letters+", and put the words in text", "box id %q is not valid", b.ID)
		case ids[b.ID]:
			return d, refuse("give each box an id of its own", "two boxes have the id %q", b.ID)
		// An escape in YAML can hold what its source does not.
		case shown("box "+b.ID, b.Text) != nil:
			return d, shown("the text of box "+b.ID, b.Text)
		case utf8.RuneCountInString(b.Text) > maxBoxText:
			return d, refuse("shorten it", "the text of box %q is over %d characters", b.ID, maxBoxText)
		}
		ids[b.ID] = true
	}
	pairs := map[[2]string]bool{}
	for _, a := range d.Arrows {
		pair := [2]string{a.From, a.To}
		switch {
		case !ids[a.From] || !ids[a.To]:
			return d, refuse("name the ids of two boxes", "the arrow from %q to %q leads to no box", a.From, a.To)
		case pairs[pair]:
			return d, refuse("draw one, whose text says both", "two arrows lead from %q to %q", a.From, a.To)
		case shown("an arrow", a.Text) != nil:
			return d, shown("the text of the arrow from "+a.From+" to "+a.To, a.Text)
		case utf8.RuneCountInString(a.Text) > maxArrowText || strings.Contains(a.Text, "\n"):
			return d, refuse("shorten it, or give what it says a box", "the text of the arrow from %q to %q is over %d characters or one line", a.From, a.To, maxArrowText)
		}
		pairs[pair] = true
	}
	return d, nil
}

// Draw keeps the drawing text holds as the diagram name of e's chat, in the place of the one there was.
func Draw(e task.Env, name string, text []byte) (d Diagram, err error) {
	if err := ofChat(e, name); err != nil {
		return d, err
	}
	next, err := parseDrawing(text)
	if err != nil {
		return d, err
	}
	was, err := LoadDiagram(e.Home, e.Chat, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// One that no longer reads is drawn over.
		if ds, _ := Diagrams(e.Home, e.Chat); len(ds) >= maxDiagrams {
			return d, refuse("draw over one of "+names(ds), "this chat has %d diagrams, the most one may have", len(ds))
		}
	case err == nil && slices.Equal(was.Boxes, next.Boxes) && slices.Equal(was.Arrows, next.Arrows):
		return was, nil
	}
	d = Diagram{Name: name, At: time.Now().UTC(), Drawing: next}
	if err == nil {
		for _, b := range next.Boxes {
			if !slices.Contains(was.Boxes, b) {
				d.NewBoxes = append(d.NewBoxes, b.ID)
			}
		}
		for _, a := range next.Arrows {
			if !slices.Contains(was.Arrows, a) {
				d.NewArrows = append(d.NewArrows, [2]string{a.From, a.To})
			}
		}
	}
	if err := os.MkdirAll(e.Home.Chats(e.Chat, "diagrams"), 0o700); err != nil {
		return d, err
	}
	return d, store.WriteYAML(e.Home.Chats(e.Chat, "diagrams", name+".yaml"), d)
}

// Drawn is the diagram name of e's chat.
func Drawn(e task.Env, name string) (Diagram, error) {
	if err := ofChat(e, name); err != nil {
		return Diagram{}, err
	}
	d, err := LoadDiagram(e.Home, e.Chat, name)
	if errors.Is(err, fs.ErrNotExist) {
		ds, _ := Diagrams(e.Home, e.Chat)
		return d, refuse("draw it with --file, or name one of "+cmp.Or(names(ds), "those you drew: there is none yet"), "this chat has no diagram %q", name)
	}
	return d, err
}

func ofChat(e task.Env, name string) error {
	if e.Seat != "" || e.Chat == "" {
		return refuse("draw it from a chat of munsu serve, or say it in words", "a diagram is shown beside a chat, and this is none")
	}
	if !diagramName.MatchString(name) {
		return refuse("use 1-40 lowercase letters, digits and hyphens, for example login-flow", "the name %q is not valid", name)
	}
	_, err := task.LoadChat(e.Home, e.Chat)
	return err
}

// LoadDiagram is the diagram name of chat, fs.ErrNotExist when it has none.
func LoadDiagram(h store.Home, chat, name string) (Diagram, error) {
	d := Diagram{Name: name}
	if !diagramName.MatchString(name) {
		return d, fs.ErrNotExist
	}
	return d, store.ReadYAML(h.Chats(chat, "diagrams", name+".yaml"), maxDiagram, &d)
}

// Diagrams are those of chat, the one drawn last first, and err what kept one from being read.
func Diagrams(h store.Home, chat string) (ds []Diagram, err error) {
	ents, err := os.ReadDir(h.Chats(chat, "diagrams"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, f := range ents {
		name, ok := strings.CutSuffix(f.Name(), ".yaml")
		if !ok || !diagramName.MatchString(name) {
			continue // a write in progress
		}
		d, derr := LoadDiagram(h, chat, name)
		if derr != nil {
			err = cmp.Or(err, derr)
			continue
		}
		ds = append(ds, d)
	}
	slices.SortFunc(ds, func(a, b Diagram) int { return cmp.Or(b.At.Compare(a.At), cmp.Compare(a.Name, b.Name)) })
	return ds, err
}

func names(ds []Diagram) string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Name)
	}
	return strings.Join(out, ", ")
}
