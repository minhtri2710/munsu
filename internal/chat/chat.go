// Package chat runs the agents of the workbench's chats: for each open chat that is in use, one
// process of the Human's own agent, which leads what it starts through the munsu CLI. The munsu
// serve that holds chats.lock is the one owner of those processes and the one that wakes them.
package chat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	poll = 2 * time.Second
	// idleEnd is how long an agent with nothing to do keeps its process; the next message starts
	// it again on the same session.
	idleEnd = 30 * time.Minute
	// wakeWait bounds the agent's answer to a wake, its start included.
	wakeWait = 2 * time.Minute
	hangup   = 10 * time.Second
	// settle is how long an agent taken back may need to take up a wake it read already.
	settle = 10 * time.Second
	// maxKept bounds a kept.json, which holds the input of each tool call that runs.
	maxKept  = 64 << 20
	maxTitle = 80
	// maxWaiting bounds the text of the messages that wait for a turn, which chat.yaml keeps.
	maxWaiting = 1 << 20
	// maxText and maxNotes bound what a State holds of a turn.
	maxText  = 256 << 10
	maxNotes = 20
)

// State is what the process of a chat does now. The text in it is the agent's: neither stripped
// nor redacted.
type State struct {
	// On is a process that runs, and Busy a turn it is in. Its files tell both, and the Dialogs.
	On   bool `json:"-"`
	Busy bool `json:"-"`
	// Model is what defaults.chat_model named when the process started, "" for its harness's choice.
	Model string
	// Text is the reply being written since the last whole one, Tools the calls that run.
	Text     string
	Thinking bool
	Tools    []Tool
	Dialogs  []harness.Dialog `json:"-"`
	Steer    []string
	Queued   []string
	// Doing is what holds the turn up, a retry or a compaction, and Notes what the agent or munsu
	// told the Human of this process.
	Doing     string
	Notes     []Note
	Untrusted string
	// Err is why the agent could not start, why it last ended by itself, or why, with no turn going, it
	// took no message. A turn clears it.
	Err error `json:"-"`
}

type Tool struct {
	ID, Name string
	Input    json.RawMessage
}

type Note struct {
	Text   string
	Failed bool
}

// Manager is the owner of the chats' processes, for as long as its Run holds chats.lock.
type Manager struct {
	home store.Home
	load func() (task.Env, error)
	log  *log.Logger
	poke chan struct{}
	// guard bounds an agent no serve drives; tests shorten it.
	guard harness.LiveGuard

	mu     sync.Mutex
	owner  bool
	agents map[string]*agent
	// rec holds each change of a chat.yaml from its read to its write.
	rec sync.Mutex
}

// agent is one chat's process, or its place while none runs.
type agent struct {
	id string
	// op holds one start or end of the process at a time.
	op sync.Mutex

	mu      sync.Mutex
	run     *run
	st      State
	changed chan struct{}
	used    time.Time
	// wake is the mail the running turn, or the next one, was woken for, and took says the agent
	// took the wake up. held is the key of mail a wake failed for: it waits for the Human's next
	// message, for other mail or for the next serve, so a broken agent is not woken without end.
	wake *task.ChatMail
	took bool
	held string
	// asked is when the last message went out that no turn was seen to start from yet.
	asked time.Time
}

// kept is a chat's kept.json: what serve made of the agent's output up to Mark, for the serve that
// takes the agent back. Wake names the mail of agent.wake.
type kept struct {
	Mark  harness.LiveMark
	State State
	Wake  []string
	Took  bool
}

// run is one process. gone is set at its LiveExit.
type run struct {
	s    *harness.LiveSession
	gone bool
}

func New(h store.Home, load func() (task.Env, error), l *log.Logger) *Manager {
	return &Manager{home: h, load: load, log: l, poke: make(chan struct{}, 1), agents: map[string]*agent{}}
}

func refuse(why, step string) error { return &refusal.Refusal{Why: why, Step: step} }

// Run owns the chats until ctx ends, then leaves each agent in a turn to the next serve, ends the
// others and returns. While another serve of the home owns them it waits for that one's end.
func (m *Manager) Run(ctx context.Context) {
	tick := time.NewTicker(poll)
	defer tick.Stop()
	var lock *os.File
	said := false
	for {
		if lock == nil {
			var err error
			if lock, err = m.own(); err != nil && !said {
				m.log.Printf("chats: %v", err)
				said = true
			}
		}
		if lock != nil {
			m.pass()
		}
		select {
		case <-ctx.Done():
			if lock != nil {
				m.end()
				store.Unflock(lock)
			}
			return
		case <-tick.C:
		case <-m.poke:
		}
	}
}

// own takes chats.lock and what the serve before left: its agents still running, proven to be the
// ones it started, go on here. One that cannot is ended, and its turn was cut.
func (m *Manager) own() (*os.File, error) {
	f, err := store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, func() (*os.File, error) {
		return os.OpenFile(m.home.ChatsLock(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	})
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, errors.New("another munsu serve of this home runs the chats; this one takes them over when it ends")
	}
	if err != nil {
		return nil, err
	}
	e, err := m.load()
	if err != nil {
		// No agent can be taken back without it, and none is ended for a mistake in a file.
		store.Unflock(f)
		return nil, fmt.Errorf("they wait for a config.yaml that loads: %w", err)
	}
	cs, err := task.Chats(m.home)
	if err != nil {
		m.log.Printf("chats: %v", err)
	}
	mails, err := task.ChatMails(e)
	if err != nil {
		m.log.Printf("chats: mail: %v", err)
	}
	for _, c := range cs {
		a, err := m.adopt(e, c, mails[c.ID])
		if err != nil {
			m.log.Printf("chat %s: its agent cannot be taken back: %v", c.ID, err)
		}
		if a != nil {
			m.mu.Lock()
			m.agents[c.ID] = a
			m.mu.Unlock()
		} else if err := m.settle(c); err != nil {
			m.log.Printf("chat %s: %v", c.ID, err)
		}
	}
	m.mu.Lock()
	m.owner = true
	m.mu.Unlock()
	return f, nil
}

// adopt takes back the agent the serve before left to c, nil when it left none. One that ended
// meanwhile told in its files how. mail is what c's agent is to be woken for now.
func (m *Manager) adopt(e task.Env, c task.Chat, mail *task.ChatMail) (*agent, error) {
	id, err := m.ident(c.ID)
	if err != nil || id == nil {
		return nil, err
	}
	b, err := store.ReadNoFollow(task.ChatKept(m.home, c.ID), maxKept)
	if err != nil {
		return nil, err
	}
	var k kept
	if err := json.Unmarshal(b, &k); err != nil {
		return nil, fmt.Errorf("%s: %w", task.ChatKept(m.home, c.ID), err)
	}
	a := newAgent(c.ID)
	a.st = k.State
	a.st.On, a.st.Busy, a.st.Dialogs = true, k.Mark.Busy, k.Mark.Dialogs
	if t := k.Mark.Answering; t != "" {
		a.st.Notes = append(a.st.Notes, Note{Text: "munsu serve ended as your answer to \u201c" + t + "\u201d went out, so the agent may not have it, and munsu does not send it again; if the agent still waits for it, stop the turn"})
	}
	a.wake, a.took = mail.Only(k.Wake), k.Took
	r := &run{}
	s, err := harness.AdoptLive(m.liveRun(a, r, e, c), *id, k.Mark)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	r.s = s
	if !r.gone {
		a.run = r
	}
	wake := a.wake
	unsure := wake != nil && !a.took
	a.mu.Unlock()
	if on, err := proc.Probe(id.PID); errors.Is(err, proc.ErrNoProcess) || err == nil && !on.SameStart(*id) {
		<-s.Done()
		// A new serve wakes for what the one before could not.
		a.mu.Lock()
		a.held = ""
		a.mu.Unlock()
	} else if unsure {
		go m.settleWake(a, s, wake)
	}
	return a, nil
}

// settleWake drops the wake of an agent taken back that never got it, so that the next pass wakes it:
// the serve before may have died between its record of the wake and the wake. The agent answers s
// only once it read all that came before.
func (m *Manager) settleWake(a *agent, s *harness.LiveSession, wake *task.ChatMail) {
	ctx, cancel := context.WithTimeout(context.Background(), wakeWait)
	defer cancel()
	// One that answers with an error, or not in time, had its time too.
	_, _ = s.Model(ctx)
	// In a turn it may wait in the agent's queue, which the same turn takes up.
	for busy := true; busy; {
		select {
		case <-s.Done():
			return
		case <-time.After(settle):
		}
		a.mu.Lock()
		if busy = a.st.Busy; !busy && a.wake == wake && !a.took {
			a.wake = nil
		}
		a.mu.Unlock()
	}
}

func (m *Manager) settle(c task.Chat) error {
	if err := m.endLeft(c.ID); err != nil || c.Turn.State != task.TurnRunning {
		return err
	}
	seen := c.Seen
	if e, err := m.load(); err == nil {
		seen = m.seen(e, c)
	}
	return m.update(c.ID, func(c *task.Chat) {
		c.Seen = seen
		c.Turn.State, c.Turn.At, c.Turn.Why = task.TurnCut, time.Now().UTC(), "munsu serve ended during this turn"
	})
}

// ident is the process chat id's record names, nil for none.
func (m *Manager) ident(id string) (*proc.Ident, error) {
	var was proc.Ident
	err := store.ReadYAML(task.ChatIdent(m.home, id), 64<<10, &was)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return &was, err
}

// endLeft ends the process that chat id's ident names, and drops its files once the process is
// proven gone.
func (m *Manager) endLeft(id string) error {
	was, err := m.ident(id)
	if err != nil {
		return err
	}
	if was != nil {
		if err := harness.EndLive(*was, hangup); err != nil {
			return fmt.Errorf("the agent an earlier munsu serve left running: %w", err)
		}
	}
	return m.drop(id)
}

// drop removes the files of chat id's process, which is gone.
func (m *Manager) drop(id string) error {
	err := os.Remove(task.ChatIdent(m.home, id))
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return cmp.Or(err, os.RemoveAll(task.ChatRun(m.home, id)))
}

// end lets no agent start again, leaves each that has work to the next serve and ends the others.
func (m *Manager) end() {
	m.mu.Lock()
	m.owner = false
	as := m.agents
	m.agents = map[string]*agent{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range as {
		wg.Go(func() {
			a.op.Lock()
			defer a.op.Unlock()
			a.mu.Lock()
			r := a.run
			works := a.st.Busy || a.wake != nil || len(a.st.Dialogs) > 0 || time.Since(a.asked) < wakeWait
			a.mu.Unlock()
			if r != nil && works {
				r.s.Leave()
				m.log.Printf("chat %s: its agent, pid %d, goes on with its turn; the next munsu serve takes it back", a.id, r.s.Ident().PID)
				return
			}
			a.end()
		})
	}
	wg.Wait()
}

// end ends a's process, when it has one. The caller holds a.op.
func (a *agent) end() {
	a.mu.Lock()
	r := a.run
	a.mu.Unlock()
	if r != nil {
		r.s.Close()
	}
}

func (m *Manager) agent(id string) (*agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owner {
		return nil, refuse("another munsu serve of this home runs the chats, or this one is starting or ending", "use the workbench of that one, or try again in a moment")
	}
	a := m.agents[id]
	if a == nil {
		a = newAgent(id)
		m.agents[id] = a
	}
	return a, nil
}

func newAgent(id string) *agent {
	return &agent{id: id, changed: make(chan struct{}), used: time.Now()}
}

func (m *Manager) update(id string, f func(*task.Chat)) error {
	m.rec.Lock()
	defer m.rec.Unlock()
	c, err := task.LoadChat(m.home, id)
	if err != nil {
		return err
	}
	f(&c)
	return task.SaveChat(m.home, c)
}

func (m *Manager) note(id string, f func(*task.Chat)) {
	if err := m.update(id, f); err != nil {
		m.log.Printf("chat %s: its record: %v", id, err)
	}
}

// pass wakes each idle open chat that has mail, and ends the process of one long idle.
func (m *Manager) pass() {
	cs, err := task.Chats(m.home)
	if err != nil {
		m.log.Printf("chats: %v", err)
	}
	if cs = slices.DeleteFunc(cs, func(c task.Chat) bool { return !c.Closed.IsZero() }); len(cs) == 0 {
		return
	}
	e, err := m.load()
	if err != nil {
		return // a config.yaml that does not load is told by every page
	}
	mails, err := task.ChatMails(e)
	if err != nil {
		m.log.Printf("chats: mail: %v", err)
	}
	for _, c := range cs {
		a, err := m.agent(c.ID)
		if err != nil {
			return
		}
		mail := mails[c.ID]
		a.mu.Lock()
		idle := !a.st.Busy && a.wake == nil && len(a.st.Dialogs) == 0
		wake := idle && mail != nil && mail.Key() != a.held
		if wake {
			a.wake, a.took = mail, false
		}
		over := idle && !wake && a.run != nil && time.Since(a.used) > idleEnd
		a.mu.Unlock()
		switch {
		case wake:
			go m.wake(a, mail)
		case over:
			go func() { a.op.Lock(); defer a.op.Unlock(); a.end() }()
		}
	}
}

// wake gives a the one line for mail. It is claimed once a turn that took the line up has ended, so
// a serve that dies before then wakes a again.
func (m *Manager) wake(a *agent, mail *task.ChatMail) {
	ctx, cancel := context.WithTimeout(context.Background(), wakeWait)
	defer cancel()
	s, err := m.start(ctx, a)
	if err == nil {
		// Kept before it goes out, so that no later serve gives it twice.
		s.Keep()
		err = a.give(ctx, s, task.ChatWake, false)
	}
	if err == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wake == mail {
		a.wake, a.held = nil, mail.Key()
	}
	a.st.Err = err
	a.change()
}

// Harnesses are the adapters that can hold a chat.
func (m *Manager) Harnesses() []string {
	names, err := harness.Adapters.List(m.home.Harnesses())
	if err != nil {
		m.log.Printf("chats: %v", err)
	}
	out := []string{}
	for _, n := range names {
		if a, err := harness.Load(n, m.home.Harnesses()); err == nil && a.Lives() {
			out = append(out, n)
		}
	}
	return out
}

// New makes a chat of project with the adapter harness. Its agent starts at its first message.
func (m *Manager) New(project, harnessName string) (task.Chat, error) {
	e, err := m.load()
	if err != nil {
		return task.Chat{}, err
	}
	ad, err := harness.Load(harnessName, m.home.Harnesses())
	if err != nil {
		return task.Chat{}, err
	}
	if !ad.Lives() {
		return task.Chat{}, refuse("harness "+harnessName+" cannot hold a chat", "choose one that can")
	}
	return task.NewChat(e, project, harnessName)
}

// Send gives chat id a message of the Human: at once when its agent is idle, else before the next
// step of the turn with steer, or once the turn would end.
func (m *Manager) Send(ctx context.Context, id, text string, steer bool) error {
	if strings.TrimSpace(text) == "" {
		return refuse("the message is empty", "write one")
	}
	a, err := m.agent(id)
	if err != nil {
		return err
	}
	m.renew(a)
	s, err := m.start(ctx, a)
	if err != nil {
		a.mu.Lock()
		a.st.Err = err
		a.change()
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	n, left := len(text), true
	for _, q := range slices.Concat(a.st.Steer, a.st.Queued) {
		n, left = n+len(q), false
	}
	a.mu.Unlock()
	if n > maxWaiting {
		return refuse("over 1 MiB of messages would wait for the agent", "let it take some up first")
	}
	m.note(id, func(c *task.Chat) {
		c.Used = time.Now().UTC()
		if c.Title == "" {
			c.Title = title(text)
		}
		if left {
			// An earlier process left these; the Human has seen them, and sends what he wants.
			c.Queue = nil
		}
	})
	if err := a.give(ctx, s, text, steer); err != nil {
		return err
	}
	a.mu.Lock()
	a.held = ""
	a.mu.Unlock()
	return nil
}

// renew ends a's process when it does nothing and defaults.chat_model changed since it started, so that
// the next message goes to the model named now.
func (m *Manager) renew(a *agent) {
	e, err := m.load()
	if err != nil {
		return // a start tells it
	}
	a.op.Lock()
	defer a.op.Unlock()
	a.mu.Lock()
	old := a.wake == nil && !a.st.Busy && len(a.st.Dialogs) == 0 && a.st.Model != e.Config.Defaults.ChatModel
	a.mu.Unlock()
	if old {
		a.end()
	}
}

// give sends s, a's process, a message. A provider the agent has no login for shows only here, so the
// state keeps why an agent with no turn refused it, until one is taken.
func (a *agent) give(ctx context.Context, s *harness.LiveSession, text string, steer bool) error {
	a.mu.Lock()
	a.asked = time.Now()
	a.mu.Unlock()
	err := s.Send(ctx, text, steer)
	a.mu.Lock()
	defer a.mu.Unlock()
	f, refused := errors.AsType[harness.RunFailed](err)
	if refused {
		a.asked = time.Time{}
	}
	switch {
	case !refused:
	case a.st.Model != "" && (f.Class() == harness.FailedLogin || f.Class() == harness.FailedModel):
		err = noModel(a.st.Model, err)
	default:
		err = &refusal.Refusal{Why: "the agent took no message: " + f.Text, Step: "check the agent's login and model in a terminal, then send your message again", Cause: err}
	}
	if (refused || err == nil) && a.st.On && !a.st.Busy {
		a.st.Err = err
		a.change()
	}
	return err
}

func noModel(model string, err error) error {
	return &refusal.Refusal{Why: "the agent took no message with the model " + model + " that defaults.chat_model names: " + err.Error(),
		Step: "log it in to that provider in a terminal, or set defaults.chat_model in config.yaml to a model it has, then send your message again", Cause: err}
}

func title(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if r := []rune(line); len(r) > maxTitle {
		line = strings.TrimSpace(string(r[:maxTitle])) + "…"
	}
	return line
}

// Stop ends the turn of chat id and returns the Human's messages that waited behind it.
func (m *Manager) Stop(ctx context.Context, id string) ([]string, error) {
	s, err := m.running(id)
	if err != nil {
		return nil, err
	}
	queued, err := s.Stop(ctx)
	mine := slices.DeleteFunc(slices.Clone(queued), func(q string) bool { return q == task.ChatWake })
	if len(mine) < len(queued) {
		// The agent never saw that wake, so its mail is still to be woken for.
		if a, aerr := m.agent(id); aerr == nil {
			a.mu.Lock()
			a.wake = nil
			a.mu.Unlock()
		}
	}
	return mine, err
}

// Answer is what the Human answers a dialog with.
type Answer = harness.DialogAnswer

// Answer answers dialog of chat id. The first answer is the one the agent gets.
func (m *Manager) Answer(id, dialog string, ans Answer) error {
	s, err := m.running(id)
	if err != nil {
		return err
	}
	switch err = s.Answer(dialog, ans); {
	case errors.Is(err, harness.ErrAnswered):
		return refuse("that question was answered already, here or in another window, so this answer was not sent", "read in the chat how the agent went on, and send it a message to change something")
	case errors.Is(err, harness.ErrNoDialog):
		return refuse("the agent no longer asks that: it was dismissed or stopped, so this answer was not sent", "send the agent a message if it still needs to know")
	}
	return err
}

func (m *Manager) running(id string) (*harness.LiveSession, error) {
	a, err := m.agent(id)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run == nil {
		return nil, refuse("the chat's agent does not run now", "send a message to start it")
	}
	return a.run.s, nil
}

// Close ends chat id's agent and gives the shell line that takes its session on in a terminal.
func (m *Manager) Close(id string) (string, error) {
	a, err := m.agent(id)
	if err != nil {
		return "", err
	}
	a.op.Lock()
	defer a.op.Unlock()
	a.mu.Lock()
	busy := a.st.Busy
	a.mu.Unlock()
	if busy {
		return "", refuse("the agent works on a turn, which closing the chat would cut", "stop the turn or wait for its end, then close the chat")
	}
	a.end()
	a.mu.Lock()
	a.st.Err = nil
	a.mu.Unlock()
	if err := m.update(id, func(c *task.Chat) { c.Closed = time.Now().UTC() }); err != nil {
		return "", err
	}
	c, err := task.LoadChat(m.home, id)
	if err != nil {
		return "", err
	}
	return m.ResumeLine(c)
}

// ResumeLine is the shell line that takes c's session on in a terminal, with the model a chat starts with.
func (m *Manager) ResumeLine(c task.Chat) (string, error) {
	ad, err := harness.Load(c.Harness, m.home.Harnesses())
	if err != nil {
		return "", err
	}
	e, err := m.load()
	if err != nil {
		return "", err
	}
	model := e.Config.Defaults.ChatModel
	if !ad.Takes("model") {
		model = ""
	}
	argv, err := ad.ResumeArgv(c.ID, model)
	if err != nil {
		return "", err
	}
	for i, s := range argv {
		argv[i] = task.ShellArg(s)
	}
	return "cd " + task.ShellArg(c.Dir) + " && " + strings.Join(argv, " "), nil
}

// Reopen takes chat id back into the workbench, unless its session runs in a terminal now.
func (m *Manager) Reopen(id string) error {
	a, err := m.agent(id)
	if err != nil {
		return err
	}
	a.op.Lock()
	defer a.op.Unlock()
	c, err := task.LoadChat(m.home, id)
	if err != nil {
		return err
	}
	e, err := m.load()
	if err != nil {
		return err
	}
	if err := m.elsewhere(e, c); err != nil {
		return err
	}
	return m.update(id, func(c *task.Chat) { c.Closed = time.Time{} })
}

// State is what chat id's agent does now, and a channel closed at its next change.
func (m *Manager) State(id string) (State, <-chan struct{}, error) {
	a, err := m.agent(id)
	if err != nil {
		return State{}, nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.st
	st.Tools, st.Dialogs, st.Notes = slices.Clone(st.Tools), slices.Clone(st.Dialogs), slices.Clone(st.Notes)
	return st, a.changed, nil
}

// change tells the followers of a. The caller holds a.mu.
func (a *agent) change() {
	close(a.changed)
	a.changed = make(chan struct{})
}

// start is a's process, started on the chat's session when none runs.
func (m *Manager) start(ctx context.Context, a *agent) (*harness.LiveSession, error) {
	a.op.Lock()
	defer a.op.Unlock()
	a.mu.Lock()
	r := a.run
	a.used = time.Now()
	a.mu.Unlock()
	if r != nil {
		return r.s, nil
	}
	// Under a.op, so an end of the chats that began before now is seen here, and one that begins
	// later waits for this start and ends it.
	if now, err := m.agent(a.id); err != nil {
		return nil, err
	} else if now != a {
		return nil, refuse("munsu serve is ending", "try again in a moment")
	}
	c, err := task.LoadChat(m.home, a.id)
	if err != nil {
		return nil, err
	}
	if !c.Closed.IsZero() {
		return nil, refuse("this chat is closed", "open it again first")
	}
	e, err := m.load()
	if err != nil {
		return nil, err
	}
	ad, err := harness.Load(c.Harness, m.home.Harnesses())
	if err != nil {
		return nil, err
	}
	model := e.Config.Defaults.ChatModel
	if model != "" && !ad.Takes("model") {
		return nil, refuse("harness "+c.Harness+" takes no model, and defaults.chat_model names "+model, "remove defaults.chat_model from config.yaml, or start a chat with another harness")
	}
	if fi, err := os.Stat(c.Dir); err != nil || !fi.IsDir() {
		return nil, refuse("the chat's project dir "+c.Dir+" is gone", "put it back, or start a new chat")
	}
	if err := cmp.Or(m.endLeft(c.ID), m.elsewhere(e, c)); err != nil {
		return nil, err
	}
	r = &run{}
	a.mu.Lock()
	a.st = State{On: true, Model: model}
	a.change()
	a.mu.Unlock()
	lr := m.liveRun(a, r, e, c)
	lr.Model = model
	r.s, err = ad.StartLive(lr)
	if err == nil && model != "" {
		err = a.pinned(ctx, r.s, ad, model)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil && r.gone {
		err = cmp.Or(a.st.Err, harness.ErrLiveEnded)
	}
	if err != nil {
		a.st = State{Err: err}
		a.change()
		return nil, err
	}
	a.run = r
	return r.s, nil
}

// liveRun is how a's process r of chat c runs.
func (m *Manager) liveRun(a *agent, r *run, e task.Env, c task.Chat) harness.LiveRun {
	return harness.LiveRun{Session: c.ID, Cwd: c.Dir, CfgDir: m.home.Chats(c.ID, "cfg"), RunDir: task.ChatRun(m.home, c.ID), Env: e.AgentEnv(), Chat: c.ID, Guard: m.guard, HangupWait: hangup,
		On:      func(ev harness.LiveEvent) { m.on(a, r, e, c, ev) },
		Keep:    func(mark harness.LiveMark) error { return m.keep(a, mark) },
		OnIdent: func(id proc.Ident) error { return store.WriteYAML(task.ChatIdent(m.home, c.ID), id) }}
}

// keep writes a's kept.json. A crash of the machine ends the agent too, so nothing is synced.
func (m *Manager) keep(a *agent, mark harness.LiveMark) error {
	a.mu.Lock()
	k := kept{Mark: mark, State: a.st, Took: a.took}
	if a.wake != nil {
		k.Wake = a.wake.Names()
	}
	b, err := json.Marshal(k)
	a.mu.Unlock()
	if err == nil {
		err = store.WriteFileNoSync(task.ChatKept(m.home, a.id), b, 0o600)
	}
	if err != nil {
		m.log.Printf("chat %s: what its agent did is not kept for another munsu serve: %v", a.id, err)
	}
	return err
}

// pinned ends s, a's process just started, unless it runs model: a harness may match a name loosely, or
// give it to another provider.
func (a *agent) pinned(ctx context.Context, s *harness.LiveSession, ad *harness.Adapter, model string) error {
	got, err := s.Model(ctx)
	if errors.Is(err, harness.ErrLiveEnded) {
		<-s.Done()
		a.mu.Lock()
		defer a.mu.Unlock()
		return noModel(model, cmp.Or(a.st.Err, err))
	}
	if err != nil {
		s.Close()
		return noModel(model, err)
	}
	name, effort := model, ""
	if i := strings.LastIndexByte(model, ':'); i >= 0 {
		name, effort = model[:i], model[i+1:]
	}
	if strings.EqualFold(got, model) || strings.EqualFold(got, name) && slices.Contains(ad.Efforts, effort) {
		return nil
	}
	s.Close()
	return refuse("defaults.chat_model names "+model+", and the agent would run "+got, "set defaults.chat_model in config.yaml to "+got+" if you want that one, else to the full name of another model, then send your message again")
}

// on takes one event of a's process r. It writes the record before it tells anyone.
func (m *Manager) on(a *agent, r *run, e task.Env, c task.Chat, ev harness.LiveEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.change()
	st := &a.st
	switch ev.Kind {
	case harness.LiveTurnStart:
		st.Busy, st.Err, a.asked = true, nil, time.Time{}
		m.note(a.id, func(c *task.Chat) { c.Turn = task.ChatTurn{State: task.TurnRunning, At: ev.At.UTC()} })
	case harness.LiveTurnEnd:
		st.Busy, st.Text, st.Thinking, st.Tools, st.Doing = false, "", false, nil, ""
		// An ordinary notice is news of the turn; a warning or an error stays to be seen.
		st.Notes = slices.DeleteFunc(st.Notes, func(n Note) bool { return !n.Failed })
		a.used = time.Now()
		m.turnEnded(a, ev)
		seen := m.seen(e, c)
		turn := task.ChatTurn{State: task.TurnDone, At: ev.At.UTC()}
		switch {
		case ev.Cut:
			turn.State, turn.Why = task.TurnCut, "the agent's process ended during this turn"
		case ev.Stopped:
			turn.State = task.TurnStopped
		case ev.Err != nil:
			turn.State, turn.Why = task.TurnFailed, ev.Err.Error()
		}
		m.note(a.id, func(c *task.Chat) {
			turn.Said, turn.SaidAt = c.Turn.Said, c.Turn.SaidAt
			c.Turn, c.Seen = turn, seen
		})
		select {
		case m.poke <- struct{}{}:
		default:
		}
	case harness.LiveText:
		st.Thinking, st.Doing = false, ""
		if len(st.Text) < maxText {
			st.Text += ev.Text
		}
	case harness.LiveThinking:
		st.Thinking, st.Doing = true, ""
	case harness.LiveReply:
		st.Text, st.Thinking = "", false
	case harness.LiveUser:
		if ev.Text == task.ChatWake {
			a.took = a.wake != nil
		}
		m.note(a.id, func(c *task.Chat) { c.Turn.Said, c.Turn.SaidAt = ev.Text, ev.At.UTC() })
	case harness.LiveToolStart:
		st.Text, st.Thinking, st.Doing = "", false, ""
		st.Tools = append(st.Tools, Tool{ev.ID, ev.Name, ev.Input})
	case harness.LiveToolEnd:
		st.Tools = slices.DeleteFunc(st.Tools, func(t Tool) bool { return t.ID == ev.ID })
	case harness.LiveDialog:
		st.Dialogs = append(st.Dialogs, *ev.Dialog)
	case harness.LiveDialogEnd:
		st.Dialogs = slices.DeleteFunc(st.Dialogs, func(d harness.Dialog) bool { return d.ID == ev.ID })
	case harness.LiveQueue:
		mine := func(q []string) []string {
			return slices.DeleteFunc(slices.Clone(q), func(s string) bool { return s == task.ChatWake })
		}
		st.Steer, st.Queued = mine(ev.Steer), mine(ev.Queued)
		m.note(a.id, func(c *task.Chat) { c.Queue = slices.Concat(st.Steer, st.Queued) })
	case harness.LiveRetry:
		st.Doing = "the provider failed and the agent tries again: " + ev.Text
	case harness.LiveCompact:
		st.Doing = "the agent shortens the conversation"
	case harness.LiveNotice:
		if st.Notes = append(st.Notes, Note{ev.Text, ev.Failed}); len(st.Notes) > maxNotes {
			st.Notes = st.Notes[1:]
		}
	case harness.LiveUntrusted:
		st.Untrusted = ev.Text
	case harness.LiveExit:
		r.gone = true
		a.run = nil
		if a.wake != nil {
			// The process ended with the wake in no turn.
			a.wake, a.held = nil, a.wake.Key()
		}
		// The messages still queued were taken up by no turn; the record keeps them.
		a.st = State{Err: a.st.Err}
		if ev.Err != nil {
			a.st.Err = ev.Err
			if ev.Text != "" {
				a.st.Err = fmt.Errorf("%w: %s", ev.Err, ev.Text)
			}
		}
		if err := m.drop(a.id); err != nil {
			m.log.Printf("chat %s: %v", a.id, err)
		}
		seen := m.seen(e, c)
		m.note(a.id, func(c *task.Chat) { c.Seen = seen })
	}
}

// turnEnded settles the wake of a when its turn ends as ev says; a wake the agent has not taken up
// yet belongs to the next turn. Mail whose turn failed or was cut was perhaps never read, so it
// stays unclaimed. The caller holds a.mu.
func (m *Manager) turnEnded(a *agent, ev harness.LiveEvent) {
	mail := a.wake
	if mail == nil || !a.took {
		return
	}
	a.wake = nil
	if ev.Cut || ev.Err != nil {
		a.held = mail.Key()
	} else if err := mail.Claim(); err != nil {
		a.held = mail.Key()
		m.log.Printf("chat %s: claim its mail: %v", a.id, err)
	}
}

// seen is c's session file as it is now, c.Seen when it does not read.
func (m *Manager) seen(e task.Env, c task.Chat) task.ChatSeen {
	fi := m.file(e, c)
	if fi == nil {
		return c.Seen
	}
	return task.ChatSeen{Size: fi.Size(), MTime: fi.ModTime().UnixNano(), At: time.Now().UTC()}
}

func (m *Manager) file(e task.Env, c task.Chat) os.FileInfo {
	ad, err := harness.Load(c.Harness, m.home.Harnesses())
	if err != nil {
		return nil
	}
	p, err := task.ChatFile(e, c, ad)
	if err != nil {
		return nil
	}
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	return fi
}

// elsewhere refuses to run c's session while another process seems to hold it: somebody else wrote
// to its file since munsu's own process ended, and one of the same harness started in the chat's
// dir since. A harness may hide its arguments, as pi does, so none is asked which session it runs.
func (m *Manager) elsewhere(e task.Env, c task.Chat) error {
	fi := m.file(e, c)
	if fi == nil || c.Seen.At.IsZero() || fi.Size() == c.Seen.Size && fi.ModTime().UnixNano() == c.Seen.MTime {
		return nil
	}
	ad, err := harness.Load(c.Harness, m.home.Harnesses())
	if err != nil {
		return err
	}
	ps, err := proc.Procs()
	if err != nil {
		return err
	}
	since := c.Seen.At.Truncate(time.Second)
	var pids []string
	for pid, p := range ps {
		if proc.SameProgram(p.Program, ad.Command[0]) && !p.Start.Before(since) {
			pids = append(pids, strconv.Itoa(pid))
		}
	}
	if len(pids) == 0 {
		return nil
	}
	bin, err := proc.LookPath("lsof")
	if err != nil {
		return err
	}
	cwds, err := proc.Cwds(bin)
	if err != nil {
		return err
	}
	dir := real(c.Dir)
	for _, w := range cwds {
		if slices.Contains(pids, w.PID) && real(w.Dir) == dir {
			return refuse(fmt.Sprintf("the session of this chat went on outside the workbench, and %s, pid %s, runs in %s since, so it may hold it still", c.Harness, w.PID, c.Dir),
				"end it there first, or start a new chat")
		}
	}
	return nil
}

func real(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}
