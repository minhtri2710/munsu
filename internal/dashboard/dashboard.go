// Package dashboard is the live `munsu dashboard`: the ls snapshot, refreshed, with keys that
// run the cli's own commands. It holds no task logic or state.
package dashboard

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/timer"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

// Deps are the cli's code paths: Snapshot is ls, Run runs one munsu command with in as its stdin.
type Deps struct {
	Home     store.Home
	Labels   map[string]string
	Snapshot func(id, seat string) (snapshot.Snapshot, error)
	Run      func(in string, args ...string) error
}

const every = time.Second

type model struct {
	d               Deps
	snap            snapshot.Snapshot
	screen          []string // the selected seat's screen
	events, notices []string
	sel             string // the selected row: a seat as <id>/<seat>, a done task as <id>
	to              string // the send form's target, fixed when it opens
	showEv, showNo  bool
	flip            bool // ? swaps the footer between the short and the full key help
	ta              textarea.Model
	find            textinput.Model // the / filter over tasks and seats
	form            *huh.Form       // the confirm of a stop, a restart or a review
	yes             bool
	then            tea.Cmd // what a confirmed form runs
	spin            spinner.Model
	spinning        bool
	timers          map[string]timer.Model
	list, scr       viewport.Model
	box             [4]int // the seat list pane's x, y, w, h, for a click
	help            help.Model
	note            string
	w, h            int
	err             error
}

type fetched struct {
	snap            snapshot.Snapshot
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
	// Dark until the terminal answers Init's request: a query of ui's own would race the
	// program's input reader.
	ui.SetDark(true)
	// A signal that ends a hook's run reaches this listener, not the default action, so munsu
	// exits only once bubbletea has restored the terminal; End then kills the hook a key's action
	// still runs, whether q or a signal ended the program. bubbletea quits on SIGINT and SIGTERM
	// itself, and on SIGHUP only through this listener.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, plugin.Signals()...)
	defer signal.Stop(sigs)
	p := tea.NewProgram(newModel(d))
	go func() {
		for s := range sigs {
			if s == syscall.SIGHUP {
				p.Quit()
			}
		}
	}()
	m, err := p.Run()
	plugin.End()
	if err != nil {
		return err
	}
	return m.(*model).err
}

func newModel(d Deps) *model {
	m := &model{d: d, w: 80, h: 24, ta: textarea.New(), find: textinput.New(), spin: spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		list: viewport.New(), scr: viewport.New(), help: help.New()}
	ts := m.ta.Styles()
	ts.Cursor.Blink = false
	m.ta.SetStyles(ts)
	m.ta.ShowLineNumbers = false
	fs := m.find.Styles()
	fs.Cursor.Blink = false
	m.find.SetStyles(fs)
	m.find.Prompt = "/"
	return m
}

func (m *model) Init() tea.Cmd { return tea.Batch(m.fetch(), tea.RequestBackgroundColor) }

// fetch reads the ls snapshot, the selected seat's screen, the watcher's log tail and the
// leads' unacked notices.
func (m *model) fetch() tea.Cmd {
	sel := m.sel
	return func() tea.Msg {
		s, err := m.d.Snapshot("", "")
		if err != nil {
			return fetched{err: err}
		}
		sel = survivor(seatsOf(s), sel)
		return fetched{snap: s, sel: sel, screen: m.read(sel), events: tail(m.d.Home.WatchLog(), 8<<10), notices: notices(m.d.Home, s)}
	}
}

// read is a seat's capture, through the ls snapshot of that seat, then as ls says them why it
// has none and a dead seat's step.
func (m *model) read(sel string) []string {
	id, seat, _ := strings.Cut(sel, "/")
	if seat == "" {
		return nil
	}
	one, err := m.d.Snapshot(id, seat)
	if err != nil {
		return []string{err.Error()}
	}
	lines := one.Capture
	if one.CaptureNote != "" {
		lines = append(lines, one.CaptureNote)
	}
	for _, t := range one.Tasks {
		for _, st := range t.Seats {
			if t.ID == id && st.Name == seat && st.State == snapshot.SeatDead && st.DeadStep != "" {
				lines = append(lines, st.DeadStep)
			}
		}
	}
	return lines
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
	lines := strings.Split(esc.Strip(strings.TrimRight(string(b), "\n")), "\n")
	if fi.Size() > n {
		lines = lines[1:]
	}
	return lines
}

// notices lists the line of each unacked notice in each lead's inbox, in send order. A notice's name is its key,
// which holds `_`; a seat's message is a uuid, and task ids hold no `_`.
func notices(h store.Home, s snapshot.Snapshot) []string {
	var out []string
	for _, t := range s.Tasks {
		lead := taskdir.Dir(h.Tasks(t.ID)).Seat(taskdir.Lead)
		ents, _ := taskdir.SendOrder(lead.Inbox())
		for _, d := range ents {
			if _, err := os.Lstat(filepath.Join(lead.Ack(), d.Name())); err != nil && taskdir.IsNotice(d.Name()) {
				out = append(out, t.ID+": "+noticeLine(filepath.Join(lead.Inbox(), d.Name())))
			}
		}
	}
	return out
}

// noticeLine is a notice's first non-blank text line after its header, a plugin's after the
// plugin's frame line and name, its key when it has no text, or why it is unreadable.
func noticeLine(path string) string {
	f, err := store.OpenNoFollow(path)
	if err != nil {
		return esc.Strip(err.Error())
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 4<<10))
	_, body, _ := taskdir.ParseHead(string(b))
	by, text := "", esc.Strip(body)
	if name, rest, ok := plugin.Unframe(text); ok {
		by, text = "plugin "+name+": ", rest
	}
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	if len(lines) == 0 {
		return esc.Strip(filepath.Base(path))
	}
	return by + lines[0]
}

// execFn runs a command that takes over the terminal while the dashboard is paused.
type execFn func() error

func (f execFn) Run() error        { return f() }
func (execFn) SetStdin(io.Reader)  {}
func (execFn) SetStdout(io.Writer) {}
func (execFn) SetStderr(io.Writer) {}

// do runs a munsu command with in as its stdin and reports its result in the footer.
func (m *model) do(ok, in string, args ...string) tea.Cmd {
	return func() tea.Msg {
		if err := m.d.Run(in, args...); err != nil {
			return ran{err.Error()}
		}
		return ran{ok}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		ui.SetDark(msg.IsDark())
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
		m.clocks()
		return m, tea.Batch(tea.Tick(every, func(time.Time) tea.Msg { return tick{} }), m.reselect(), m.spinIf())
	case tick:
		return m, m.fetch()
	case screened:
		if msg.sel == m.sel {
			m.screen = msg.screen
		}
	case ran:
		m.note = msg.note
	case spinner.TickMsg:
		if m.spinning = busy(m.snap); m.spinning {
			var c tea.Cmd
			m.spin, c = m.spin.Update(msg)
			return m, c
		}
	case tea.MouseClickMsg:
		if m.form == nil && !m.ta.Focused() && msg.Button == tea.MouseLeft {
			return m, m.click(msg.X, msg.Y)
		}
	case tea.PasteMsg:
		var c tea.Cmd
		switch {
		case m.ta.Focused():
			m.ta, c = m.ta.Update(msg)
		case m.find.Focused():
			m.find, c = m.find.Update(msg)
			return m, tea.Batch(c, m.reselect())
		}
		return m, c
	case tea.KeyPressMsg:
		if m.form == nil {
			return m, m.key(msg)
		}
		return m, m.confirm(msg)
	default:
		if m.form != nil {
			return m, m.confirm(msg)
		}
	}
	return m, nil
}

// ask opens a confirm that runs then on yes; anything else, esc included, drops it.
func (m *model) ask(title string, then tea.Cmd) tea.Cmd {
	km := huh.NewDefaultKeyMap()
	km.Quit = key.NewBinding(key.WithKeys("esc", "ctrl+c"))
	m.yes, m.then = false, then
	m.form = huh.NewForm(huh.NewGroup(huh.NewConfirm().Title(title).Inline(true).Value(&m.yes))).WithKeyMap(km).WithShowHelp(false)
	return m.form.Init()
}

func (m *model) confirm(msg tea.Msg) tea.Cmd {
	f, c := m.form.Update(msg)
	m.form = f.(*huh.Form)
	switch m.form.State {
	case huh.StateCompleted:
		if m.form = nil; m.yes {
			return m.then
		}
		return nil
	case huh.StateAborted:
		m.form = nil
		return nil
	}
	return c
}

func (m *model) key(k tea.KeyPressMsg) tea.Cmd {
	if m.ta.Focused() {
		switch {
		case key.Matches(k, keys.Submit):
			text, to := m.ta.Value(), m.to
			m.ta.Blur()
			m.ta.Reset()
			return m.do("sent to "+to, text, "send", to, "-")
		case key.Matches(k, keys.Cancel):
			m.ta.Blur()
			m.ta.Reset()
			return nil
		}
		var c tea.Cmd
		m.ta, c = m.ta.Update(k)
		return c
	}
	if m.find.Focused() {
		switch {
		case key.Matches(k, keys.Cancel):
			m.find.Blur()
			m.find.Reset()
		case key.Matches(k, keys.Keep):
			m.find.Blur()
		default:
			var c tea.Cmd
			m.find, c = m.find.Update(k)
			return tea.Batch(c, m.reselect())
		}
		return m.reselect()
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
	case key.Matches(k, keys.Help):
		m.flip = !m.flip
	case key.Matches(k, keys.Filter):
		return m.find.Focus()
	case key.Matches(k, keys.Cancel) && m.find.Value() != "":
		m.find.Reset()
		return m.reselect()
	}
	if m.sel == "" {
		return nil
	}
	if seat == "" {
		switch {
		case key.Matches(k, keys.Stop):
			return m.ask("stop "+id+"?", m.do(id+" stopped", "", "stop", id))
		case key.Matches(k, keys.Attach, keys.Send, keys.Next, keys.Review, keys.Restart):
			m.note = id + " is done; x stops it"
		}
		return nil
	}
	switch {
	case key.Matches(k, keys.Attach):
		sel := m.sel
		return tea.Exec(execFn(func() error { return m.d.Run("", "attach", sel) }), func(err error) tea.Msg {
			if err != nil {
				return ran{err.Error()}
			}
			return ran{}
		})
	case key.Matches(k, keys.Send):
		m.to = m.sel
		m.ta.Placeholder = "message to " + m.to + ", then ctrl+s sends or esc cancels"
		return m.ta.Focus()
	case key.Matches(k, keys.Next):
		st := m.seat(m.sel)
		i := int(k.String()[0] - '1')
		if i >= len(st.Next) {
			m.note = fmt.Sprintf("%s has no Next line %d", m.sel, i+1)
			return nil
		}
		m.to = m.sel
		m.ta.Placeholder = "message to " + m.to + ", then ctrl+s sends or esc cancels"
		m.ta.SetValue(st.Next[i])
		return m.ta.Focus()
	case key.Matches(k, keys.Review):
		return m.ask("review "+id+"?", m.do(id+" review opened", "", "review", id))
	case key.Matches(k, keys.Restart):
		return m.ask("restart "+m.sel+"?", m.do(m.sel+" restarted", "", "restart", m.sel))
	case key.Matches(k, keys.Stop):
		if !m.seat(m.sel).Dynamic {
			m.note = "x stops only a seat added with munsu spawn, and " + m.sel + " was not; stop the whole task with munsu stop " + id
			return nil
		}
		return m.ask("stop "+m.sel+"?", m.do(m.sel+" stopped", "", "stop", id, "--seat", seat))
	}
	return nil
}

// seat is the seat sel names in the snapshot.
func (m *model) seat(sel string) snapshot.Seat {
	id, seat, _ := strings.Cut(sel, "/")
	for _, t := range m.snap.Tasks {
		if i := slices.IndexFunc(t.Seats, func(s snapshot.Seat) bool { return s.Name == seat }); t.ID == id && i >= 0 {
			return t.Seats[i]
		}
	}
	return snapshot.Seat{}
}

// shown is the snapshot the / filter leaves: a task whose id matches keeps every seat,
// otherwise only the seats whose <id>/<seat> matches, and a task with none left goes. A done task
// draws no seats, so only its id is matched. Ids and seat names are lowercase.
func (m *model) shown() snapshot.Snapshot {
	q := strings.ToLower(m.find.Value())
	if q == "" {
		return m.snap
	}
	s := m.snap
	s.Tasks = nil
	for _, t := range m.snap.Tasks {
		if !strings.Contains(t.ID, q) {
			if t.Done {
				continue
			}
			t.Seats = slices.DeleteFunc(slices.Clone(t.Seats), func(st snapshot.Seat) bool { return !strings.Contains(t.ID+"/"+st.Name, q) })
			if len(t.Seats) == 0 {
				continue
			}
		}
		s.Tasks = append(s.Tasks, t)
	}
	return s
}

// seatsOf lists every selectable row, a seat as <id>/<seat> and a done task as <id>, in the
// order the list draws them.
func seatsOf(s snapshot.Snapshot) []string {
	return grow(func(r string) string { return r }, nil, s, 0, true).seats
}

// survivor is the row the selection moves to when sel leaves the list: a seat whose task folded
// into its done row selects that row, a done row that unfolds selects the task's first seat,
// anything else the first row.
func survivor(rows []string, sel string) string {
	id, _, isSeat := strings.Cut(sel, "/")
	switch {
	case slices.Contains(rows, sel):
		return sel
	case isSeat && slices.Contains(rows, id):
		return id
	}
	if i := slices.IndexFunc(rows, func(r string) bool { return !isSeat && strings.HasPrefix(r, id+"/") }); i >= 0 {
		return rows[i]
	}
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// move changes the selection among the shown seats.
func (m *model) move(d int) tea.Cmd {
	seats := seatsOf(m.shown())
	i := slices.Index(seats, m.sel)
	if i < 0 {
		return nil
	}
	return m.pick(seats[min(max(i+d, 0), len(seats)-1)])
}

// reselect moves the selection to the first shown seat when the filter hides it.
func (m *model) reselect() tea.Cmd {
	seats := seatsOf(m.shown())
	if slices.Contains(seats, m.sel) {
		return nil
	}
	if len(seats) == 0 {
		m.sel, m.screen = "", nil
		return nil
	}
	return m.pick(seats[0])
}

// pick selects a seat and reads its screen at once.
func (m *model) pick(sel string) tea.Cmd {
	if sel == m.sel {
		return nil
	}
	m.sel, m.screen = sel, nil
	m.scr.GotoBottom()
	return func() tea.Msg { return screened{sel, m.read(sel)} }
}

// click selects the seat on the clicked row of the seat list.
func (m *model) click(x, y int) tea.Cmd {
	bx, by, bw, bh := m.box[0], m.box[1], m.box[2], m.box[3]
	if x <= bx || x >= bx+bw-1 || y <= by || y >= by+bh-1 {
		return nil
	}
	g, row := grow(m.label, m, m.shown(), bw-6, true), m.list.YOffset()+y-by-1
	if i := slices.IndexFunc(g.at, func(a [2]int) bool { return row >= a[0] && row < a[1] }); i >= 0 {
		return m.pick(g.seats[i])
	}
	return nil
}

func busy(s snapshot.Snapshot) bool {
	return slices.ContainsFunc(s.Tasks, func(t snapshot.Task) bool {
		return slices.ContainsFunc(t.Seats, func(st snapshot.Seat) bool { return st.Busy && st.State == snapshot.SeatAlive })
	})
}

// spinIf starts the spinner when a seat is busy; it stops on its own once none is.
func (m *model) spinIf() tea.Cmd {
	if m.spinning || !busy(m.snap) {
		return nil
	}
	m.spinning = true
	return m.spin.Tick
}

// clocks sets each live seat's silent timer and each open round's timer from the snapshot.
// They do not tick: each fetch sets them anew.
func (m *model) clocks() {
	m.timers = map[string]timer.Model{}
	for _, t := range m.snap.Tasks {
		for _, s := range t.Seats {
			if s.SilentAfter > 0 && s.State == snapshot.SeatAlive {
				m.timers[t.ID+"/"+s.Name] = timer.New(s.SilentAfter - s.Quiet)
			}
		}
		for _, r := range t.Rounds {
			if r.Timeout > 0 && r.Outcome == taskdir.RoundOpen {
				m.timers[roundKey(t.ID, r.N)] = timer.New(r.Timeout - r.Age)
			}
		}
	}
}

func (m *model) label(role string) string { return cmp.Or(m.d.Labels[role], role) }
