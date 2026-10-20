// Package dashboard is the live `munsu dashboard`: the ls snapshot, refreshed, with keys that
// run the cli's own commands. It holds no task logic or state.
package dashboard

import (
	"cmp"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// Snapshot is the ls --json contract.
type Snapshot struct {
	Tasks      []Task   `json:"tasks"`
	Unconfined bool     `json:"unconfined"`
	Screen     []string `json:"screen,omitempty"`
}

type Task struct {
	ID         string   `json:"id"`
	Project    string   `json:"project"`
	Layout     string   `json:"layout"`
	Lead       string   `json:"lead"`
	Parent     string   `json:"parent,omitempty"`
	FenceFloor string   `json:"fence_floor,omitempty"`
	Unacked    int      `json:"unacked"`
	Seats      []Seat   `json:"seats"`
	Rounds     []Round  `json:"rounds"`
	Plugins    []Plugin `json:"plugins"`
}

type Seat struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Harness   string `json:"harness"`
	State     string `json:"state"`
	Attention string `json:"attention,omitempty"`
	Unacked   int    `json:"unacked"`
	Level     string `json:"level"`
	Fenced    bool   `json:"fenced"`
}

type Round struct {
	N       int      `json:"n"`
	Sha     string   `json:"sha"`
	Outcome string   `json:"outcome"`
	Reasons []Reason `json:"reasons"`
}

type Reason struct {
	Seat    string `json:"seat"`
	Verdict string `json:"verdict"`
	Text    string `json:"text"`
	Path    string `json:"path,omitempty"`
}

type Plugin struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Cause  string `json:"cause,omitempty"`
	Drift  string `json:"drift,omitempty"`
	Status string `json:"status,omitempty"`
}

// Deps are the cli's code paths: Snapshot is ls, Run runs one munsu command.
type Deps struct {
	Home     store.Home
	Labels   map[string]string
	Snapshot func(id, seat string) (Snapshot, error)
	Run      func(args ...string) error
}

const every = time.Second

type model struct {
	d               Deps
	snap            Snapshot
	screen          []string // the selected seat's screen
	events, notices []string
	sel             string // the selected seat, <id>/<seat>
	showEv, showNo  bool
	asking          string  // the seat x asked to stop, until the next key
	input           *string // the text being typed for s, nil when not typing
	note            string
	w, h            int
	err             error
}

type fetched struct {
	snap            Snapshot
	sel             string
	screen          []string
	events, notices []string
	err             error
}

// screened is a seat's screen, read when the selection changes.
type screened struct {
	sel    string
	screen []string
}

type tick struct{}

type ran struct{ note string }

// Run shows the dashboard until q.
func Run(d Deps) error {
	m, err := tea.NewProgram(&model{d: d, w: 80, h: 24}).Run()
	if err != nil {
		return err
	}
	return m.(*model).err
}

func (m *model) Init() tea.Cmd { return m.fetch() }

// fetch reads the ls snapshot, the selected seat's screen, the watcher's log tail and the
// leads' unacked notices.
func (m *model) fetch() tea.Cmd {
	sel := m.sel
	return func() tea.Msg {
		s, err := m.d.Snapshot("", "")
		if err != nil {
			return fetched{err: err}
		}
		if seats := seatsOf(s); !slices.Contains(seats, sel) {
			sel = ""
			if len(seats) > 0 {
				sel = seats[0]
			}
		}
		return fetched{snap: s, sel: sel, screen: m.read(sel), events: tail(m.d.Home.Path("watch.log"), 8<<10), notices: notices(m.d.Home, s)}
	}
}

// read is a seat's screen, through the ls snapshot of that seat.
func (m *model) read(sel string) []string {
	id, seat, _ := strings.Cut(sel, "/")
	one, err := m.d.Snapshot(id, seat)
	if err != nil {
		return []string{err.Error()}
	}
	return one.Screen
}

// tail is the last lines of a log, read from its end.
func tail(path string, n int64) []string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	b, _ := io.ReadAll(io.NewSectionReader(f, max(0, fi.Size()-n), n))
	lines := strings.Split(plugin.Strip(strings.TrimRight(string(b), "\n")), "\n")
	if fi.Size() > n {
		lines = lines[1:]
	}
	return lines
}

// notices lists the unacked notices in each lead's inbox. A notice's name is its key, which
// holds `_`; a seat's message is a uuid, and task ids hold no `_` (§6 Messages).
func notices(h store.Home, s Snapshot) []string {
	var out []string
	for _, t := range s.Tasks {
		lead := func(elem ...string) string {
			return h.Path(append([]string{"tasks", t.ID, "seats", "lead"}, elem...)...)
		}
		ents, _ := os.ReadDir(lead("inbox"))
		for _, d := range ents {
			if _, err := os.Lstat(lead("ack", d.Name())); err != nil && strings.Contains(d.Name(), "_") {
				out = append(out, t.ID+": "+plugin.Strip(d.Name()))
			}
		}
	}
	return out
}

// execFn runs a command that takes over the terminal while the dashboard is paused.
type execFn func() error

func (f execFn) Run() error        { return f() }
func (execFn) SetStdin(io.Reader)  {}
func (execFn) SetStdout(io.Writer) {}
func (execFn) SetStderr(io.Writer) {}

// do runs a munsu command and reports its result in the footer.
func (m *model) do(ok string, args ...string) tea.Cmd {
	return func() tea.Msg {
		if err := m.d.Run(args...); err != nil {
			return ran{err.Error()}
		}
		return ran{ok}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case fetched:
		if msg.err != nil {
			m.err = msg.err
			return m, tea.Quit
		}
		m.snap, m.events, m.notices = msg.snap, msg.events, msg.notices
		if !slices.Contains(seatsOf(m.snap), m.sel) {
			m.sel = msg.sel
		}
		if m.sel == msg.sel {
			m.screen = msg.screen
		}
		return m, tea.Tick(every, func(time.Time) tea.Msg { return tick{} })
	case tick:
		return m, m.fetch()
	case screened:
		if msg.sel == m.sel {
			m.screen = msg.screen
		}
	case ran:
		m.note = msg.note
	case tea.KeyPressMsg:
		return m, m.key(msg)
	}
	return m, nil
}

func (m *model) key(k tea.KeyPressMsg) tea.Cmd {
	if m.input != nil {
		switch k.String() {
		case "enter":
			text, to := *m.input, m.sel
			m.input = nil
			return m.do("sent to "+to, "send", to, text)
		case "esc":
			m.input = nil
		case "backspace":
			r := []rune(*m.input)
			*m.input = string(r[:max(0, len(r)-1)])
		default:
			*m.input += k.Text
		}
		return nil
	}
	if ask := m.asking; ask != "" {
		m.asking, m.note = "", ""
		if k.String() == "y" {
			id, seat, _ := strings.Cut(ask, "/")
			return m.do(ask+" stopped", "stop", id, "--seat", seat)
		}
		return nil
	}
	m.note = ""
	id, _, _ := strings.Cut(m.sel, "/")
	switch k.String() {
	case "q", "ctrl+c":
		return tea.Quit
	case "j", "down":
		return m.move(1)
	case "k", "up":
		return m.move(-1)
	case "e":
		m.showEv = !m.showEv
	case "n":
		m.showNo = !m.showNo
	}
	if m.sel == "" {
		return nil
	}
	switch k.String() {
	case "enter":
		sel := m.sel
		return tea.Exec(execFn(func() error { return m.d.Run("attach", sel) }), func(err error) tea.Msg {
			if err != nil {
				return ran{err.Error()}
			}
			return ran{}
		})
	case "s":
		m.input = new(string)
	case "r":
		return m.do(id+" review opened", "review", id)
	case "R":
		return m.do(m.sel+" restarted", "restart", m.sel)
	case "x":
		m.asking = m.sel
	}
	return nil
}

// seatsOf lists every seat as <id>/<seat>, in the order the list draws them.
func seatsOf(s Snapshot) []string {
	var out []string
	for _, r := range rows(s, func(r string) string { return r }) {
		if r.seat != "" {
			out = append(out, r.seat)
		}
	}
	return out
}

// move changes the selection and reads the new seat's screen at once.
func (m *model) move(d int) tea.Cmd {
	seats := seatsOf(m.snap)
	i := slices.Index(seats, m.sel)
	if i < 0 {
		return nil
	}
	sel := seats[min(max(i+d, 0), len(seats)-1)]
	m.sel, m.screen = sel, nil
	return func() tea.Msg { return screened{sel, m.read(sel)} }
}

func (m *model) label(role string) string { return cmp.Or(m.d.Labels[role], role) }
