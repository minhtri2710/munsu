package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

// FormatPiRPC is pi --mode rpc: commands on stdin, answers and session events on stdout, one
// JSON object a line.
const FormatPiRPC = "pi-rpc"

var LiveFormats = []string{FormatPiRPC}

// ChatEnv names the chat an agent runs for, in that agent's environment.
const ChatEnv = "MUNSU_CHAT"

// Live is how a harness holds a conversation with no pane for as long as its process lives: Args
// follow command, name the conversation {session}, which the same args take back later, and make
// it speak Format on stdio. None of the adapter's seat args go with them: it is the Human's own
// agent, with the harness's own settings.
type Live struct {
	Args   []string `yaml:",omitempty"`
	Format string   `yaml:",omitempty"`
}

// The kinds of a LiveEvent.
const (
	// LiveTurnStart opens a turn, which LiveTurnEnd ends once the agent does nothing more by
	// itself: a queued message, a retry and a compaction all belong to the turn.
	LiveTurnStart = "turn_start"
	LiveTurnEnd   = "turn_end"
	// LiveText is a piece of the reply being written, LiveThinking the start of a thought, and
	// LiveReply a whole reply, which stands for the pieces before it.
	LiveText     = "text"
	LiveThinking = "thinking"
	LiveReply    = "reply"
	// LiveUser is a message the agent took up.
	LiveUser = "user"
	// LiveToolStart and LiveToolEnd are one tool call, by ID.
	LiveToolStart = "tool_start"
	LiveToolEnd   = "tool_end"
	// LiveDialog asks the Human something, until LiveDialogEnd of the same ID.
	LiveDialog    = "dialog"
	LiveDialogEnd = "dialog_end"
	// LiveQueue is what waits to be taken up now, whole.
	LiveQueue = "queue"
	// LiveRetry is a provider's failure the agent tries again, LiveCompact a compaction's start.
	LiveRetry   = "retry"
	LiveCompact = "compact"
	LiveNotice  = "notice"
	// LiveUntrusted is a harness that left the project's own settings out, as no one trusted it.
	LiveUntrusted = "untrusted"
	// LiveExit is the process's end, the last event of all.
	LiveExit = "exit"
)

// LiveEvent is one thing a live agent did. Its text is the agent's: neither stripped nor redacted.
type LiveEvent struct {
	Kind, ID, Text string
	// Name and Input are a tool call's; Failed is a tool, or a notice of an error or a warning.
	Name   string
	Input  json.RawMessage
	Failed bool
	Dialog *Dialog
	// Steer and Queued are a LiveQueue's messages.
	Steer, Queued []string
	// At is when it came, or, of output written while no munsu ran, when the agent says it did or
	// at the latest did.
	At time.Time
	// Stopped is a turn the Human stopped, and Cut one its process did not live to end.
	Stopped, Cut bool
	// Err is why a turn failed, a RunFailed when the agent said so, or why the process ended,
	// nil when munsu ended it.
	Err error
}

// The kinds of a Dialog.
const (
	DialogSelect  = "select"
	DialogConfirm = "confirm"
	DialogInput   = "input"
	DialogEditor  = "editor"
)

// Dialog is a question of the agent. Text is what a confirm says, an input's hint or an
// editor's text to start from.
type Dialog struct {
	ID, Kind, Title, Text string
	Options               []string
	// Wait is how long the agent itself waits, 0 for no end, and Since when it began to.
	Wait  time.Duration
	Since time.Time
}

// DialogAnswer answers a Dialog: Value one of a select's options or the text of an input or
// editor, Yes a confirm's, Cancel none.
type DialogAnswer struct {
	Value       string
	Yes, Cancel bool
}

const (
	// liveLine bounds one record of a live agent; a longer one is dropped and said so.
	liveLine = 8 << 20
	// liveDialogs bounds the dialogs open at once; one past it is cancelled.
	liveDialogs = 32
	// liveWrite bounds a write to an agent that reads nothing.
	liveWrite = 30 * time.Second
)

var (
	// ErrLiveEnded is a process that is gone.
	ErrLiveEnded = errors.New("the agent's process has ended")
	// ErrNoDialog is a dialog that was cancelled, ran out or never was, and ErrAnswered one that has its
	// answer.
	ErrNoDialog = errors.New("the agent no longer asks that")
	ErrAnswered = fmt.Errorf("%w: it was answered", ErrNoDialog)
)

// LiveRun is one start of a live agent.
type LiveRun struct {
	Session, Cwd string
	// CfgDir takes the files the adapter's args name. No seat writes it.
	CfgDir string
	// RunDir holds the files the agent speaks through while it runs. No seat writes it. Its parent
	// dir is there; the start makes it, and whoever gets LiveExit removes it.
	RunDir string
	Model  string
	// Env is the agent's environment, less every MUNSU_ variable: the agent is no seat. Chat goes
	// to it as ChatEnv, which tells the munsu it calls whose lead it is, and Guard, or munsu's own
	// bounds for the zero one, as LiveEnv.
	Env   []string
	Chat  string
	Guard LiveGuard
	// On gets every event, one at a time and in order. The agent's output is not read while it
	// runs, so it returns soon, and it calls no method of the LiveSession.
	On func(LiveEvent)
	// Keep records the mark with what the events so far amount to, for the AdoptLive of a later
	// munsu. It is called as On is. What is read before a mark that was kept is dropped from disk.
	Keep func(LiveMark) error
	// OnIdent keeps the process's identity before it is sent anything; its error ends the start.
	OnIdent func(proc.Ident) error
	// DialogWait is how long a dialog waits for the Human before munsu cancels it, 24h for 0.
	DialogWait time.Duration
	// HangupWait is how long a Close waits before SIGKILL, 10s for 0.
	HangupWait time.Duration
}

// LiveSession is a running live agent.
type LiveSession struct {
	run LiveRun
	id  proc.Ident
	liveFiles
	// tag tells this munsu's commands from those of one before, which the agent may answer yet.
	tag string

	// turn holds one message or stop at a time: an agent may take commands in another order
	// than it reads them.
	turn chan struct{}
	// wmu serializes writes to in.
	wmu sync.Mutex

	mu      sync.Mutex
	seq     int
	wait    map[string]chan liveAnswer
	dialogs map[string]*openDialog
	// answered is the dialogs that got an answer, not a cancel.
	answered map[string]bool
	ended    bool
	closing  bool

	// emu holds one record of the agent, or one end of a dialog, with all that follows from it: the
	// fields below and the calls of run.On and run.Keep.
	emu       sync.Mutex
	pi        piLive
	busy      bool
	offset    int64
	kept      int64
	answering string
	// past is when out was last written before an AdoptLive, while that reads what was missed.
	past time.Time

	// r, line, long and at belong to the goroutine that reads out.
	r    *bufio.Reader
	line []byte
	long bool
	at   int64

	hangup, leave sync.Once
	// exit is why the process ended, once reaped is closed; left is closed when munsu lets the
	// agent go on without it.
	exit               error
	reaped, left, done chan struct{}
}

type liveAnswer struct {
	data json.RawMessage
	err  error
}

type openDialog struct {
	Dialog
	timer *time.Timer
}

// EndLive ends the process a munsu that was killed left running, and its group: SIGTERM, then
// SIGKILL after wait. It signals nothing unless id's pid still is that process.
func EndLive(id proc.Ident, wait time.Duration) error {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if on, err := leads(id); err != nil || !on {
			return err
		}
		syscall.Kill(-id.PID, sig)
		for until := time.Now().Add(wait); time.Now().Before(until); time.Sleep(100 * time.Millisecond) {
			if on, err := runs(id); err != nil || !on {
				return err
			}
		}
	}
	return fmt.Errorf("pid %d still runs after SIGKILL", id.PID)
}

// ResumeArgv is the harness's own command that takes session back up in a terminal, run in the
// dir the session ran in, on model unless that is "".
func (a *Adapter) ResumeArgv(session, model string) ([]string, error) {
	x := &expander{a: a, s: Spawn{Session: session, Model: model}}
	return x.all(slices.Concat(a.Command, a.SessionResume, x.role("model", model, a.Model))), x.err
}

// Lives reports whether the adapter can hold a conversation with no pane.
func (a *Adapter) Lives() bool { return a.Live != nil }

func (a *Adapter) liveArgs() []string {
	if a.Live == nil {
		return nil
	}
	return a.Live.Args
}

// StartLive starts a's harness on conversation r.Session, a new or an earlier one, in a process
// group of its own.
func (a *Adapter) StartLive(r LiveRun) (*LiveSession, error) {
	if a.Live == nil {
		return nil, &refusal.Refusal{Why: "harness " + a.Name + " has no live block, which a chat needs", Step: "pick another harness"}
	}
	x := &expander{a: a, s: Spawn{Session: r.Session, Cwd: r.Cwd, CfgDir: r.CfgDir, Model: r.Model}}
	argv := x.all(slices.Concat(a.Command, a.Live.Args, x.role("model", r.Model, a.Model)))
	if x.err != nil {
		return nil, x.err
	}
	env := slices.DeleteFunc(slices.Clone(r.Env), func(kv string) bool { return strings.HasPrefix(kv, "MUNSU_") })
	if r.Chat != "" {
		env = append(env, ChatEnv+"="+r.Chat)
	}
	env = append(env, r.Guard.env(r.RunDir))
	path, _ := store.LookupEnv(env, "PATH")
	bin, err := store.LookPath(argv[0], path)
	if err != nil {
		return nil, &refusal.Refusal{Why: argv[0] + " is not an executable on munsu's PATH", Step: "install " + a.Name + ", then try again", Cause: err}
	}
	argv[0] = bin
	if err := a.writeLiveAssets(r.CfgDir, x.assets); err != nil {
		return nil, err
	}
	if err := makeRunDir(r.RunDir); err != nil {
		return nil, err
	}
	l := newLive(r)
	in, out, errs, err := stdio(r.RunDir)
	var pid int
	var reap func() error
	if err == nil {
		if l.liveFiles, err = openLive(r.RunDir, false); err == nil {
			pid, reap, err = proc.Start(argv, env, r.Cwd, in, out, errs)
		}
	}
	(&liveFiles{in: in, out: out, err: errs}).close()
	if err != nil {
		l.close()
		return nil, fmt.Errorf("start %s in %s: %w", a.Name, r.Cwd, err)
	}
	if l.id, err = proc.Probe(pid); err == nil {
		l.id.Program = a.Command[0]
		if err = r.OnIdent(l.id); err == nil {
			err = r.Keep(LiveMark{})
		}
	}
	if err != nil {
		syscall.Kill(-pid, syscall.SIGKILL)
		reap()
		l.close()
		return nil, err
	}
	l.r = bufio.NewReaderSize(l.out, 64<<10)
	go func() {
		l.exit = reap()
		// What the agent left in its group ends with it.
		syscall.Kill(-pid, syscall.SIGKILL)
		close(l.reaped)
	}()
	go l.follow()
	return l, nil
}

func newLive(r LiveRun) *LiveSession {
	r.DialogWait, r.HangupWait = cmp.Or(r.DialogWait, 24*time.Hour), cmp.Or(r.HangupWait, 10*time.Second)
	return &LiveSession{run: r, tag: strconv.FormatInt(time.Now().UnixNano(), 36) + ".", turn: make(chan struct{}, 1), wait: map[string]chan liveAnswer{},
		dialogs: map[string]*openDialog{}, answered: map[string]bool{}, reaped: make(chan struct{}), left: make(chan struct{}), done: make(chan struct{})}
}

// AdoptLive takes back the agent id that an earlier munsu started with r and left at m. When it
// returns, r.On has had all that the agent wrote since. It writes no message or answer again. An
// agent that is gone gives what it wrote and then its LiveExit, which has no error unless the end
// cut a turn. An error leaves the agent as it was.
func AdoptLive(r LiveRun, id proc.Ident, m LiveMark) (*LiveSession, error) {
	on, err := leads(id)
	if err != nil {
		return nil, err
	}
	l := newLive(r)
	if l.liveFiles, err = openLive(r.RunDir, !on); err != nil {
		return nil, err
	}
	fi, err := l.out.Stat()
	if err == nil && (m.Offset < 0 || fi.Size() < m.Offset) {
		err = fmt.Errorf("%s ends at %d, before %d, where munsu left it", l.out.Name(), fi.Size(), m.Offset)
	}
	if err == nil {
		_, err = l.out.Seek(m.Offset, io.SeekStart)
	}
	if err == nil && on {
		// The munsu before may have died in the middle of a line.
		err = feed(l.in, []byte("\n"), liveWrite)
	}
	if err != nil {
		l.close()
		return nil, err
	}
	l.id, l.busy, l.offset, l.kept, l.at, l.past = id, m.Busy, m.Offset, m.Offset, m.Offset, fi.ModTime()
	l.r = bufio.NewReaderSize(l.out, 64<<10)
	if m.Failed != "" {
		l.pi.failed = RunFailed{Text: m.Failed}
	}
	for _, d := range m.Dialogs {
		l.open(d)
	}
	l.read()
	l.emu.Lock()
	l.past = time.Time{}
	idle := !l.busy
	l.emu.Unlock()
	if on {
		go l.watch()
	} else {
		l.closing = idle
		close(l.reaped)
	}
	go l.follow()
	return l, nil
}

// watch closes reaped once an agent that is no child of this munsu is gone.
func (l *LiveSession) watch() {
	for {
		select {
		case <-l.left:
			return
		case <-time.After(liveProbe):
		}
		if on, err := runs(l.id); err == nil && !on {
			// Its group's number is no one else's while anything of the group is left.
			if _, err := proc.Probe(l.id.PID); errors.Is(err, proc.ErrNoProcess) {
				syscall.Kill(-l.id.PID, syscall.SIGKILL)
			}
			close(l.reaped)
			return
		}
	}
}

func (a *Adapter) writeLiveAssets(dir string, names []string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	rt, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer rt.Close()
	return a.writeAssets(rt, dir, names)
}

// Ident is the process's identity.
func (l *LiveSession) Ident() proc.Ident { return l.id }

// Done is closed once the process and its group are gone and LiveExit was given.
func (l *LiveSession) Done() <-chan struct{} { return l.done }

// Send gives the agent text: at once when it is idle, else, with steer, before its next step,
// or once its turn would end. It returns when the agent took it, not when it is done with it. An
// error of ctx leaves open whether the agent takes it yet.
func (l *LiveSession) Send(ctx context.Context, text string, steer bool) error {
	if err := l.hold(ctx); err != nil {
		return err
	}
	defer l.release()
	_, err := l.call(ctx, l.pi.prompt(text, steer))
	return err
}

// Model is the model the agent runs now, as its harness names it in full.
func (l *LiveSession) Model(ctx context.Context) (string, error) {
	data, err := l.call(ctx, l.pi.state())
	if err != nil {
		return "", err
	}
	return l.pi.model(data), nil
}

// Stop ends the turn and returns the messages that waited in the queue, which the agent then
// no longer takes up. Its open dialogs are cancelled, as a tool that waits on one would not end.
func (l *LiveSession) Stop(ctx context.Context) (queued []string, err error) {
	l.mu.Lock()
	var open []string
	for id := range l.dialogs {
		open = append(open, id)
	}
	l.mu.Unlock()
	for _, id := range open {
		if err := l.Answer(id, DialogAnswer{Cancel: true}); err != nil && !errors.Is(err, ErrNoDialog) {
			return nil, err
		}
	}
	if err := l.hold(ctx); err != nil {
		return nil, err
	}
	defer l.release()
	data, err := l.call(ctx, l.pi.clearQueue())
	if err != nil {
		return nil, err
	}
	queued = l.pi.cleared(data)
	_, err = l.call(ctx, l.pi.abort())
	return queued, err
}

// Answer answers dialog id, once.
func (l *LiveSession) Answer(id string, a DialogAnswer) error {
	l.emu.Lock()
	defer l.emu.Unlock()
	l.mu.Lock()
	d := l.dialogs[id]
	switch {
	case d == nil && l.answered[id]:
		l.mu.Unlock()
		return ErrAnswered
	case d == nil:
		l.mu.Unlock()
		return ErrNoDialog
	case !a.Cancel && d.Kind == DialogSelect && !slices.Contains(d.Options, a.Value):
		l.mu.Unlock()
		return fmt.Errorf("%q is not one of the options", a.Value)
	}
	d.timer.Stop()
	delete(l.dialogs, id)
	l.answered[id] = !a.Cancel
	l.mu.Unlock()
	// The end is told first: a fast agent may end its turn as soon as it has the answer. It is kept
	// first too, as an answer going out, so no later munsu asks for it again.
	l.emit(LiveEvent{Kind: LiveDialogEnd, ID: id})
	l.answering = cmp.Or(d.Title, d.Kind)
	l.keep()
	err := l.write(l.pi.answer(d.Dialog, a))
	l.answering = ""
	l.keep()
	return err
}

// Keep has run.Keep record where the agent stands now.
func (l *LiveSession) Keep() {
	l.emu.Lock()
	defer l.emu.Unlock()
	l.mu.Lock()
	ended := l.ended
	l.mu.Unlock()
	if !ended {
		l.keep()
	}
}

// keep is Keep for a caller that holds emu. A mark that was not kept leaves the one before: what
// came since is read again by the next munsu.
func (l *LiveSession) keep() {
	m := LiveMark{Offset: l.offset, Busy: l.busy, Answering: l.answering}
	var f RunFailed
	if errors.As(l.pi.failed, &f) {
		m.Failed = f.Text
	}
	l.mu.Lock()
	for _, d := range l.dialogs {
		m.Dialogs = append(m.Dialogs, d.Dialog)
	}
	l.mu.Unlock()
	slices.SortFunc(m.Dialogs, func(a, b Dialog) int { return a.Since.Compare(b.Since) })
	if l.run.Keep(m) != nil {
		return
	}
	l.kept = m.Offset
	// A file system that has no holes keeps it all, up to the bound of the LiveGuard.
	if n := m.Offset &^ (liveBlock - 1); n > 0 {
		_ = store.PunchHole(l.out, 0, n)
	}
	if fi, err := l.err.Stat(); err == nil && fi.Size() > liveErrMax {
		_ = l.err.Truncate(0)
	}
}

// Leave lets the agent go on without this munsu, for the AdoptLive of the next one. It gives no
// event any more. An agent that ended meanwhile has given its LiveExit.
func (l *LiveSession) Leave() {
	l.leave.Do(func() { close(l.left) })
	<-l.done
}

// Close ends the agent and all of its process group with SIGTERM, which lets the harness put its
// own things away, then with SIGKILL after HangupWait. It returns once nothing of the group is
// left.
func (l *LiveSession) Close() {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	l.terminate()
	<-l.done
}

func (l *LiveSession) terminate() {
	l.hangup.Do(func() {
		l.kill(syscall.SIGTERM)
		select {
		case <-l.reaped:
		case <-time.After(l.run.HangupWait):
			l.kill(syscall.SIGKILL)
		}
	})
}

// kill signals the group while its leader is proven to be there.
func (l *LiveSession) kill(sig syscall.Signal) {
	if on, err := leads(l.id); err == nil && on {
		syscall.Kill(-l.id.PID, sig)
	}
}

func (l *LiveSession) hold(ctx context.Context) error {
	select {
	case l.turn <- struct{}{}:
		return nil
	case <-l.done:
		return ErrLiveEnded
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (l *LiveSession) release() { <-l.turn }

// call sends a command and waits for the agent's answer to it.
func (l *LiveSession) call(ctx context.Context, cmd map[string]any) (json.RawMessage, error) {
	l.mu.Lock()
	if l.ended {
		l.mu.Unlock()
		return nil, ErrLiveEnded
	}
	l.seq++
	id := l.tag + strconv.Itoa(l.seq)
	got := make(chan liveAnswer, 1)
	l.wait[id] = got
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.wait, id)
		l.mu.Unlock()
	}()
	cmd["id"] = id
	if err := l.write(cmd); err != nil {
		return nil, err
	}
	select {
	case a := <-got:
		return a.data, a.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// write sends one record. One that does not go out whole leaves the stream broken, so the agent
// is ended, unless this munsu leaves it: the next one ends a broken line.
func (l *LiveSession) write(rec map[string]any) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	l.wmu.Lock()
	defer l.wmu.Unlock()
	if err := feed(l.in, append(b, '\n'), liveWrite); err != nil {
		select {
		case <-l.left:
		default:
			go l.terminate()
		}
		return fmt.Errorf("%w: %w", ErrLiveEnded, err)
	}
	return nil
}

// emit gives e to run.On. The caller holds emu.
func (l *LiveSession) emit(e LiveEvent) {
	switch {
	case l.past.IsZero():
		e.At = time.Now()
	case e.At.IsZero():
		e.At = l.past
	}
	l.run.On(e)
}

// follow reads the agent until it and its group are gone, or munsu leaves it.
func (l *LiveSession) follow() {
	defer close(l.done)
	defer l.close()
	for {
		gone := false
		select {
		case <-l.reaped:
			gone = true
		default:
		}
		l.read()
		if gone {
			break
		}
		select {
		case <-l.left:
			l.emu.Lock()
			defer l.emu.Unlock()
			l.keep()
			l.over()
			return
		case <-l.reaped:
		case <-time.After(livePoll):
		}
	}
	l.emu.Lock()
	defer l.emu.Unlock()
	for _, id := range l.over() {
		l.emit(LiveEvent{Kind: LiveDialogEnd, ID: id})
	}
	if l.busy {
		l.busy = false
		l.emit(LiveEvent{Kind: LiveTurnEnd, Cut: true, Err: ErrLiveEnded})
	}
	end := LiveEvent{Kind: LiveExit}
	if !l.closing {
		diag := &proc.Ends{N: 4 << 10}
		io.Copy(diag, l.err)
		end.Text = strings.TrimSpace(string(diag.Bytes()))
		end.Err = ErrLiveEnded
		if l.exit != nil {
			end.Err = fmt.Errorf("%w: %w", ErrLiveEnded, l.exit)
		}
	}
	l.emit(end)
}

// over fails each command that waits, and every later one, and returns the dialogs that were open.
func (l *LiveSession) over() (open []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended = true
	for _, got := range l.wait {
		select {
		case got <- liveAnswer{err: ErrLiveEnded}:
		default:
		}
	}
	for id, d := range l.dialogs {
		d.timer.Stop()
		open = append(open, id)
	}
	clear(l.dialogs)
	return open
}

// read takes the agent's records up to the end of out as it is now. A record ends at LF alone:
// U+2028 and its like stand unescaped in JSON strings.
func (l *LiveSession) read() {
	for {
		part, err := l.r.ReadSlice('\n')
		l.at += int64(len(part))
		if l.long = l.long || len(l.line)+len(part) > liveLine; !l.long {
			l.line = append(l.line, part...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return
		}
		l.record(bytes.TrimSpace(l.line), l.long)
		if l.line, l.long = l.line[:0], false; cap(l.line) > 1<<20 {
			l.line = nil
		}
	}
}

func (l *LiveSession) record(line []byte, long bool) {
	l.emu.Lock()
	defer l.emu.Unlock()
	l.offset = l.at
	if long {
		l.emit(LiveEvent{Kind: LiveNotice, Failed: true, Text: fmt.Sprintf("munsu left out one record of the agent, over %d MiB; its session file holds it", liveLine>>20)})
		return
	}
	id, answer, events := l.pi.read(line)
	if answer != nil {
		l.mu.Lock()
		got := l.wait[id]
		delete(l.wait, id)
		l.mu.Unlock()
		if got != nil {
			got <- *answer
		}
	}
	for _, e := range events {
		switch e.Kind {
		case LiveTurnStart:
			// A retry or a queued message may start the agent again within the turn.
			if l.busy {
				continue
			}
			l.busy = true
		case LiveTurnEnd:
			if !l.busy {
				continue
			}
			l.busy = false
		case LiveDialog:
			if e.Dialog.Since = l.past; l.past.IsZero() {
				e.Dialog.Since = time.Now()
			}
			if !l.open(*e.Dialog) {
				continue
			}
		}
		l.emit(e)
		if e.Kind == LiveTurnEnd {
			l.keep()
		}
	}
	if l.offset-l.kept > liveKeep {
		l.keep()
	}
}

// open keeps d open until it is answered or its time is up. The agent does not say when its
// own wait ends, and may have none.
func (l *LiveSession) open(d Dialog) bool {
	wait := l.run.DialogWait
	if d.Wait > 0 {
		wait = min(wait, d.Wait)
	}
	wait = max(0, time.Until(d.Since.Add(wait)))
	l.mu.Lock()
	full := len(l.dialogs) >= liveDialogs
	if !full {
		l.dialogs[d.ID] = &openDialog{d, time.AfterFunc(wait, func() { l.Answer(d.ID, DialogAnswer{Cancel: true}) })}
	}
	l.mu.Unlock()
	if full {
		// The write must not hold the reader up.
		go l.write(l.pi.answer(d, DialogAnswer{Cancel: true}))
	}
	return !full
}
