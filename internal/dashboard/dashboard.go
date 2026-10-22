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

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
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
	Dynamic   bool   `json:"dynamic"`
	Hold      bool   `json:"hold"`
	Held      int    `json:"held"` // its messages the mail cap holds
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
	asking          string // the seat x asked to stop, until the next key
	ti              textinput.Model
	list, scr       viewport.Model
	help            help.Model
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
	m, err := tea.NewProgram(newModel(d)).Run()
	if err != nil {
		return err
	}
	return m.(*model).err
}

func newModel(d Deps) *model {
	m := &model{d: d, w: 80, h: 24, ti: textinput.New(), list: viewport.New(), scr: viewport.New(), help: help.New()}
	st := m.ti.Styles()
	st.Cursor.Blink = false
	m.ti.SetStyles(st)
	m.help.ShortSeparator = "  "
	m.help.Styles.ShortKey, m.help.Styles.FullKey = Bold, Bold
	m.help.Styles.ShortDesc, m.help.Styles.FullDesc = Dim, Dim
	return m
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
	case tea.PasteMsg:
		var c tea.Cmd
		m.ti, c = m.ti.Update(msg)
		return m, c
	case tea.KeyPressMsg:
		return m, m.key(msg)
	}
	return m, nil
}

func (m *model) key(k tea.KeyPressMsg) tea.Cmd {
	if m.ti.Focused() {
		switch {
		case key.Matches(k, keys.Submit):
			text, to := m.ti.Value(), m.sel
			m.ti.Blur()
			m.ti.Reset()
			return m.do("sent to "+to, "send", to, text)
		case key.Matches(k, keys.Cancel):
			m.ti.Blur()
			m.ti.Reset()
			return nil
		}
		var c tea.Cmd
		m.ti, c = m.ti.Update(k)
		return c
	}
	if ask := m.asking; ask != "" {
		m.asking, m.note = "", ""
		if key.Matches(k, keys.Yes) {
			id, seat, _ := strings.Cut(ask, "/")
			return m.do(ask+" stopped", "stop", id, "--seat", seat)
		}
		return nil
	}
	m.note = ""
	id, seat, _ := strings.Cut(m.sel, "/")
	switch {
	case key.Matches(k, keys.Quit):
		return tea.Quit
	case key.Matches(k, keys.Down):
		return m.move(1)
	case key.Matches(k, keys.Up):
		return m.move(-1)
	case key.Matches(k, keys.PageUp):
		m.scr.PageUp()
	case key.Matches(k, keys.PageDown):
		m.scr.PageDown()
	case key.Matches(k, keys.Events):
		m.showEv = !m.showEv
	case key.Matches(k, keys.Notices):
		m.showNo = !m.showNo
	}
	if m.sel == "" {
		return nil
	}
	switch {
	case key.Matches(k, keys.Attach):
		sel := m.sel
		return tea.Exec(execFn(func() error { return m.d.Run("attach", sel) }), func(err error) tea.Msg {
			if err != nil {
				return ran{err.Error()}
			}
			return ran{}
		})
	case key.Matches(k, keys.Send):
		m.ti.Prompt = "send to " + m.sel + ": "
		return m.ti.Focus()
	case key.Matches(k, keys.Review):
		return m.do(id+" review opened", "review", id)
	case key.Matches(k, keys.Restart):
		return m.do(m.sel+" restarted", "restart", m.sel)
	case key.Matches(k, keys.Stop):
		m.asking = m.sel
		if !slices.ContainsFunc(m.snap.Tasks, func(t Task) bool {
			return t.ID == id && slices.ContainsFunc(t.Seats, func(s Seat) bool { return s.Name == seat && s.Dynamic })
		}) {
			m.asking, m.note = "", "only a spawned seat can be stopped; stop the whole task with munsu stop "+id
		}
	}
	return nil
}

// seatsOf lists every seat as <id>/<seat>, in the order the list draws them.
func seatsOf(s Snapshot) []string {
	_, seats, _ := grow(func(r string) string { return r }, s)
	return seats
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
	m.scr.GotoBottom()
	return func() tea.Msg { return screened{sel, m.read(sel)} }
}

func (m *model) label(role string) string { return cmp.Or(m.d.Labels[role], role) }
