package pane

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/minhtri2710/munsu/internal/proc"
)

// herdr runs seats in the workspace munsu created on this herdr server, each in its own tab, so
// each has the workspace's full width, and tags each pane by its label. Only the record proves
// which workspace that is; its "munsu" label is for readers. The lead's address's id is its pane
// id: herdr never gives a new pane a closed pane's id, though a server restart restores a pane,
// its id and label with a new shell. herdr has no server-side pipe of a pane's output, so a herdr
// seat keeps no transcript.
type herdr struct {
	deps
	record    record
	harnesses string
}

const herdrWorkspace = "munsu"

type hpane struct {
	PaneID      string `json:"pane_id"`
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	Label       string `json:"label"`
}

// herdrError is a failed herdr call, with the error code herdr answered: workspace_not_found or
// pane_not_found for one that no longer exists. herdr closes a pane with its process and a
// workspace with its last pane, so one a list named can be gone by the next call.
type herdrError struct {
	error
	code string
}

func (e *herdrError) Unwrap() error { return e.error }

// hr runs herdr with args. herdr answers a failed call with a JSON error on stderr, whose code
// it decodes.
func (h *herdr) hr(args ...string) ([]byte, error) {
	out, err := h.run(false, append([]string{"herdr"}, args...)...)
	if err != nil {
		_, code, _ := strings.Cut(stderr(err), `"code":"`)
		code, _, _ = strings.Cut(code, `"`)
		err = &herdrError{err, code}
	}
	return out, err
}

func answered(err error, code string) bool {
	e, ok := errors.AsType[*herdrError](err)
	return ok && e.code == code
}

func call[T any](h *herdr, args ...string) (T, error) {
	var r struct {
		Result T `json:"result"`
	}
	out, err := h.hr(args...)
	if err != nil {
		return r.Result, err
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return r.Result, fmt.Errorf("herdr %s: %w", args[0], err)
	}
	return r.Result, nil
}

// workspace returns this server's recorded workspace, or "" when there is none or the server
// no longer lists it. A workspace's label never makes it munsu's.
func (h *herdr) workspace() (string, error) {
	ws, err := h.record.lookup(h.env(herdrServer))
	if err != nil || ws == "" {
		return "", err
	}
	r, err := call[struct {
		Workspaces []struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspaces"`
	}](h, "workspace", "list")
	for _, w := range r.Workspaces {
		if w.WorkspaceID == ws {
			return w.WorkspaceID, nil
		}
	}
	return "", err
}

func (h *herdr) panes(ws string) ([]hpane, error) {
	args := []string{"pane", "list"}
	if ws != "" {
		args = append(args, "--workspace", ws)
	}
	r, err := call[struct {
		Panes []hpane `json:"panes"`
	}](h, args...)
	return r.Panes, err
}

// resolve finds a's pane: a lead's by its pane id, a seat's as the pane labelled with its tag
// whose process has id's pid, which it returns too. A pane under the label running another
// process, as one herdr restores with a new shell after its server restarts, is not the seat's.
func (h *herdr) resolve(a Addr, id proc.Ident) (hpane, int, error) {
	if a.foreign {
		return hpane{}, 0, ErrForeign
	}
	if a.lead {
		if a.id == "" {
			return hpane{}, 0, errBadTag
		}
		ps, err := h.panes("")
		if err != nil {
			return hpane{}, 0, err
		}
		for _, p := range ps {
			if p.PaneID == a.id {
				return p, 0, nil
			}
		}
		return hpane{}, 0, ErrGone
	}
	var found hpane
	pid, err := h.labelled(a.id, func(p hpane, pid int) bool {
		if pid != id.PID {
			return false
		}
		found = p
		return true
	})
	return found, pid, err
}

func (h *herdr) proven(a Addr, id proc.Ident) (hpane, int, error) {
	p, pid, err := h.resolve(a, id)
	if err == nil && a.lead {
		pid, err = h.pid(p.PaneID)
	}
	return p, pid, err
}

// labelled calls match on each pane labelled tag in munsu's workspace, with its process's pid,
// until match is true, and returns that pid. A pane whose pid cannot be read is skipped, so it
// hides no other; with no match, labelled returns the first such error, else ErrGone.
func (h *herdr) labelled(tag string, match func(hpane, int) bool) (int, error) {
	if tag == "" {
		return 0, errBadTag
	}
	ws, err := h.workspace()
	if err != nil {
		return 0, err
	}
	if ws == "" {
		return 0, ErrGone
	}
	ps, err := h.panes(ws)
	if answered(err, "workspace_not_found") {
		return 0, ErrGone
	}
	if err != nil {
		return 0, err
	}
	var failed error
	for _, p := range ps {
		if p.Label != tag {
			continue
		}
		pid, err := h.pid(p.PaneID)
		if err != nil {
			if failed == nil && !errors.Is(err, ErrGone) {
				failed = err
			}
			continue
		}
		if match(p, pid) {
			return pid, nil
		}
	}
	return 0, cmp.Or(failed, ErrGone)
}

func (h *herdr) reach() error {
	_, err := h.hr("workspace", "list")
	return unreached("the herdr server does not answer", "start herdr", err)
}

func (h *herdr) Can() Caps {
	return Caps{Reach: h.reach, Report: h.report, ReportNeeds: h.reportNeeds, LeadRead: h.leadRead, LeadRing: h.leadRing, Husks: h.husks,
		Type: h.typeIn, View: h.view}
}

// typeIn types input into the pane whose process is the seat's, which herdr closes with that
// process, so it never types into another's. pane send-text writes its one argument's bytes as
// they are, control and escape sequences included and with no paste brackets; a NUL, which no
// argument can hold, is send-keys ctrl+@. Each run of text is one call, in order.
func (h *herdr) typeIn(a Addr, id proc.Ident, input []byte) error {
	p, _, err := h.resolve(a, id)
	if err != nil {
		return err
	}
	for len(input) > 0 {
		text, rest, nul := bytes.Cut(input, []byte{0})
		if len(text) > 0 {
			if _, err := h.hr("pane", "send-text", p.PaneID, string(text)); err != nil {
				return h.typeErr(err)
			}
		}
		if nul {
			if _, err := h.hr("pane", "send-keys", p.PaneID, "ctrl+@"); err != nil {
				return h.typeErr(err)
			}
		}
		input = rest
	}
	return nil
}

// typeErr is a send to a pane herdr closed since the resolve: its process exited.
func (h *herdr) typeErr(err error) error {
	if answered(err, "pane_not_found") {
		return proc.ErrNoProcess
	}
	return err
}

// view reads the visible screen with its SGR escapes: herdr gives no scrollback with a known
// viewport boundary, nor the pane's width or cursor.
func (h *herdr) view(a Addr, id proc.Ident, _ int) (View, error) {
	p, _, err := h.resolve(a, id)
	if err != nil {
		return View{}, err
	}
	out, err := h.hr("pane", "read", p.PaneID, "--source", "visible", "--format", "ansi")
	if answered(err, "pane_not_found") {
		return View{}, ErrGone
	}
	if err != nil {
		return View{}, err
	}
	l := sgrLines(strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n"), "\n"))
	return View{Lines: l, Rows: len(l), CursorY: -1}, nil
}

func (h *herdr) husks(a Addr, id proc.Ident) ([]string, error) {
	var lines []string
	_, err := h.labelled(a.id, func(p hpane, pid int) bool {
		if pid != id.PID {
			l, _ := shellLine([][]string{{"herdr", "tab", "focus", p.TabID}}, nil)
			lines = append(lines, l)
		}
		return false
	})
	if errors.Is(err, ErrGone) {
		err = nil
	}
	return lines, err
}

func (h *herdr) pid(id string) (int, error) {
	r, err := call[struct {
		ProcessInfo struct {
			ShellPID *int `json:"shell_pid"`
		} `json:"process_info"`
	}](h, "pane", "process-info", "--pane", id)
	if answered(err, "pane_not_found") {
		return 0, ErrGone
	}
	if err != nil {
		return 0, err
	}
	if r.ProcessInfo.ShellPID == nil {
		return 0, fmt.Errorf("herdr pane %s reports no process", id)
	}
	return *r.ProcessInfo.ShellPID, nil
}

func (h *herdr) Spawn(a Addr, cwd, _ string, argv []string) (int, error) {
	ws, err := h.workspace()
	if err != nil {
		return 0, err
	}
	type created struct {
		RootPane hpane `json:"root_pane"`
	}
	var p hpane
	if ws != "" {
		r, err := call[created](h, "tab", "create", "--workspace", ws, "--cwd", cwd, "--label", a.id, "--no-focus")
		if answered(err, "workspace_not_found") {
			ws = ""
		} else if err != nil {
			return 0, err
		}
		p = r.RootPane
	}
	if ws == "" {
		r, err := call[created](h, "workspace", "create", "--label", herdrWorkspace, "--cwd", cwd, "--no-focus")
		if err != nil {
			return 0, err
		}
		if err := h.record.own(h.env(herdrServer), r.RootPane.WorkspaceID); err != nil {
			h.hr("workspace", "close", r.RootPane.WorkspaceID)
			return 0, err
		}
		p = r.RootPane
		if _, err := h.hr("tab", "rename", p.TabID, a.id); err != nil {
			return 0, err
		}
	}
	if _, err := h.hr("pane", "rename", p.PaneID, a.id); err != nil {
		return 0, err
	}
	// The pane's shell execs the seat, which keeps its pid.
	pid, err := h.pid(p.PaneID)
	if err != nil {
		return 0, err
	}
	// herdr starts the pane in a login shell, whose profile may reset PATH; the seat gets this
	// process's, as in a tmux pane.
	if path := h.env("PATH"); path != "" {
		argv = append([]string{"env", "PATH=" + path}, argv...)
	}
	_, err = h.hr("pane", "run", p.PaneID, "exec "+shellJoin(argv))
	return pid, err
}

func (h *herdr) PanePID(a Addr, id proc.Ident) (int, error) {
	_, pid, err := h.proven(a, id)
	return pid, err
}

func (h *herdr) Alive(a Addr, id proc.Ident) proc.State {
	_, pid, err := h.proven(a, id)
	return check(pid, err, id, h.probe)
}

// Read reads only the viewport: no herdr read gives scrollback with a known viewport boundary.
func (h *herdr) Read(a Addr, id proc.Ident, _ int) (Screen, error) {
	p, _, err := h.resolve(a, id)
	if err != nil {
		return Screen{}, err
	}
	// pane read prints the screen text, not JSON.
	out, err := h.hr("pane", "read", p.PaneID, "--source", "visible")
	if err != nil {
		return Screen{}, err
	}
	l := screenLines(string(out))
	return Screen{l, len(l)}, nil
}

// Ring uses `pane run`, which sends the text and Enter in one call.
func (h *herdr) Ring(a Addr, id proc.Ident) error {
	p, _, err := h.resolve(a, id)
	if err != nil {
		return err
	}
	_, err = h.hr("pane", "run", p.PaneID, Doorbell)
	return err
}

func (h *herdr) Notify(a Addr, text string) error {
	if _, _, err := h.resolve(a, proc.Ident{}); err != nil {
		return err
	}
	_, err := h.hr("notification", "show", "munsu", "--body", text)
	return err
}

const herdrSource = "munsu"

func (h *herdr) report(a Addr, id proc.Ident, summary, progress string) error {
	p, _, err := h.resolve(a, id)
	if err != nil {
		return err
	}
	_, err = h.hr(append(append([]string{"pane", "report-metadata", p.PaneID, "--source", herdrSource}, token("summary", summary)...), token("progress", progress)...)...)
	return err
}

// reportNeeds writes only to the recorded workspace; with none there is nothing to show it on.
func (h *herdr) reportNeeds(text string) error {
	ws, err := h.workspace()
	if err != nil || ws == "" {
		return err
	}
	_, err = h.hr(append([]string{"workspace", "report-metadata", ws, "--source", herdrSource}, token("summary", text)...)...)
	return err
}

func token(name, value string) []string {
	if value == "" {
		return []string{"--clear-token", name}
	}
	return []string{"--token", name + "=" + value}
}

func (h *herdr) Kill(a Addr, id proc.Ident) error {
	p, pid, err := h.proven(a, id)
	if errors.Is(err, ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := killable(pid, id, h.probe); err != nil {
		return err
	}
	// herdr closes a tab with its last pane.
	_, err = h.hr("pane", "close", p.PaneID)
	return err
}

func (h *herdr) Attach(a Addr, id proc.Ident) error {
	cmds, err := h.attach(a, id)
	for _, c := range cmds {
		if err == nil {
			_, err = h.hr(c[1:]...)
		}
	}
	return err
}

func (h *herdr) AttachCmd(a Addr, id proc.Ident) (string, error) {
	return shellLine(h.attach(a, id))
}

func (h *herdr) attach(a Addr, id proc.Ident) ([][]string, error) {
	p, _, err := h.resolve(a, id)
	if err != nil {
		return nil, err
	}
	return [][]string{{"herdr", "tab", "focus", p.TabID}}, nil
}

func (h *herdr) Adopt() (Addr, error) {
	id := h.env("HERDR_PANE_ID")
	if id == "" {
		return Addr{}, ErrNoPane
	}
	if err := h.inside(h.pid(id)); err != nil {
		return Addr{}, err
	}
	return LeadAddr(id), nil
}
