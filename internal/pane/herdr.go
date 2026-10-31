package pane

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// herdr runs seats in the workspace munsu created on this herdr server, each in its own tab, so
// each has the workspace's full width, and tags each pane by its label. Only the record proves
// which workspace that is; its "munsu" label is for readers. The lead's tag is "lead:<pane id>":
// herdr never gives a new pane a closed pane's id, though a server restart restores a pane, its
// id and label with a new shell. herdr has no server-side pipe of a pane's output, so a herdr
// seat keeps no transcript.
type herdr struct {
	deps
	record string
}

const (
	herdrWorkspace = "munsu"
	herdrFormat    = "munsu-herdr/1"
)

type herdrRecord struct {
	Format     string           `yaml:"format"`
	Workspaces []ownedWorkspace `yaml:"workspaces"`
}

// ownedWorkspace is the workspace munsu created on the server at Socket, the
// HERDR_SOCKET_PATH it ran with ("" for the default server).
type ownedWorkspace struct {
	Socket    string `yaml:"socket"`
	Workspace string `yaml:"workspace"`
}

type hpane struct {
	PaneID      string `json:"pane_id"`
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	Label       string `json:"label"`
}

func call[T any](h *herdr, args ...string) (T, error) {
	var r struct {
		Result T `json:"result"`
	}
	out, err := h.run(false, append([]string{"herdr"}, args...)...)
	if err != nil {
		return r.Result, err
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return r.Result, fmt.Errorf("herdr %s: %w", args[0], err)
	}
	return r.Result, nil
}

// owned reads the record. No record owns nothing. A record that does not parse proves
// nothing, so every herdr call fails rather than guess.
func (h *herdr) owned() (herdrRecord, error) {
	var r herdrRecord
	data, err := store.ReadNoFollow(h.record, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return herdrRecord{Format: herdrFormat}, nil
	}
	if err == nil {
		err = store.DecodeYAML(data, &r)
	}
	if err == nil && r.Format != herdrFormat {
		err = fmt.Errorf("format %q, want %s", r.Format, herdrFormat)
	}
	seen := map[string]bool{}
	for _, w := range r.Workspaces {
		if err == nil && (w.Workspace == "" || seen[w.Socket]) {
			err = fmt.Errorf("the entry for socket %q is empty or repeated", w.Socket)
		}
		seen[w.Socket] = true
	}
	if err != nil {
		return r, fmt.Errorf("%s does not say which herdr workspace is munsu's: %v; once no munsu seat runs, remove it", h.record, err)
	}
	return r, nil
}

// workspace returns this server's recorded workspace, or "" when there is none or the server
// no longer lists it. A workspace's label never makes it munsu's.
func (h *herdr) workspace() (string, error) {
	rec, err := h.owned()
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(rec.Workspaces, func(w ownedWorkspace) bool { return w.Socket == h.env("HERDR_SOCKET_PATH") })
	if i < 0 {
		return "", nil
	}
	r, err := call[struct {
		Workspaces []struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspaces"`
	}](h, "workspace", "list")
	for _, w := range r.Workspaces {
		if w.WorkspaceID == rec.Workspaces[i].Workspace {
			return w.WorkspaceID, nil
		}
	}
	return "", err
}

// own records ws as this server's workspace, replacing a gone one.
func (h *herdr) own(ws string) error {
	rec, err := h.owned()
	if err != nil {
		return err
	}
	sock := h.env("HERDR_SOCKET_PATH")
	rec.Workspaces = append(slices.DeleteFunc(rec.Workspaces, func(w ownedWorkspace) bool { return w.Socket == sock }), ownedWorkspace{sock, ws})
	data, err := yaml.Marshal(rec)
	if err == nil {
		err = store.WriteFile(h.record, data, 0o600)
	}
	return err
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

// answered reports herdr's error code: workspace_not_found or pane_not_found for one that no
// longer exists. herdr closes a pane with its process and a workspace with its last pane, so
// one a list named can be gone by the next call.
func answered(err error, code string) bool {
	return err != nil && strings.Contains(err.Error(), `"code":"`+code+`"`)
}

// resolve finds tag's pane: a lead's by its pane id, a seat's as the pane labelled tag whose
// process has id's pid, which it returns too. A pane under the label running another process,
// as one herdr restores with a new shell after its server restarts, is not the seat's.
func (h *herdr) resolve(tag string, id Ident) (hpane, int, error) {
	if pane, lead := strings.CutPrefix(tag, leadPrefix); lead {
		if pane == "" {
			return hpane{}, 0, errBadTag
		}
		ps, err := h.panes("")
		if err != nil {
			return hpane{}, 0, err
		}
		for _, p := range ps {
			if p.PaneID == pane {
				return p, 0, nil
			}
		}
		return hpane{}, 0, ErrGone
	}
	var found hpane
	pid, err := h.labelled(tag, func(p hpane, pid int) bool {
		if pid != id.PID {
			return false
		}
		found = p
		return true
	})
	return found, pid, err
}

// proven is resolve with the pane's pid, which resolve does not read for a lead's tag.
func (h *herdr) proven(tag string, id Ident) (hpane, int, error) {
	p, pid, err := h.resolve(tag, id)
	if err == nil && strings.HasPrefix(tag, leadPrefix) {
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

func (h *herdr) Husks(tag string, id Ident) ([]string, error) {
	var lines []string
	_, err := h.labelled(tag, func(p hpane, pid int) bool {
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

func (h *herdr) Spawn(tag, cwd, _ string, argv []string) (int, error) {
	ws, err := h.workspace()
	if err != nil {
		return 0, err
	}
	type created struct {
		RootPane hpane `json:"root_pane"`
	}
	var p hpane
	if ws != "" {
		r, err := call[created](h, "tab", "create", "--workspace", ws, "--cwd", cwd, "--label", tag, "--no-focus")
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
		if err := h.own(r.RootPane.WorkspaceID); err != nil {
			h.run(false, "herdr", "workspace", "close", r.RootPane.WorkspaceID)
			return 0, err
		}
		p = r.RootPane
		if _, err := h.run(false, "herdr", "tab", "rename", p.TabID, tag); err != nil {
			return 0, err
		}
	}
	if _, err := h.run(false, "herdr", "pane", "rename", p.PaneID, tag); err != nil {
		return 0, err
	}
	// The pane's shell execs the seat, which keeps its pid.
	pid, err := h.pid(p.PaneID)
	if err != nil {
		return 0, err
	}
	_, err = h.run(false, "herdr", "pane", "run", p.PaneID, "exec "+shellJoin(argv))
	return pid, err
}

func (h *herdr) PanePID(tag string, id Ident) (int, error) {
	_, pid, err := h.proven(tag, id)
	return pid, err
}

func (h *herdr) Alive(tag string, id Ident) State {
	_, pid, err := h.proven(tag, id)
	return check(pid, err, id, h.probe)
}

// Read reads only the viewport: no herdr read gives scrollback with a known viewport boundary.
func (h *herdr) Read(tag string, id Ident, _ int) (Screen, error) {
	p, _, err := h.resolve(tag, id)
	if err != nil {
		return Screen{}, err
	}
	// pane read prints the screen text, not JSON.
	out, err := h.run(false, "herdr", "pane", "read", p.PaneID, "--source", "visible")
	if err != nil {
		return Screen{}, err
	}
	l := screenLines(string(out))
	return Screen{l, len(l)}, nil
}

// Ring uses `pane run`, which sends the text and Enter in one call.
func (h *herdr) Ring(tag string, id Ident) error {
	p, _, err := h.resolve(tag, id)
	if err != nil {
		return err
	}
	_, err = h.run(false, "herdr", "pane", "run", p.PaneID, Doorbell)
	return err
}

func (h *herdr) TTY(tag string) (string, error) {
	p, _, err := h.resolve(tag, Ident{})
	if err != nil {
		return "", err
	}
	pid, err := h.pid(p.PaneID)
	if err != nil {
		return "", err
	}
	out, err := h.run(false, "ps", "-o", "tty=", "-p", strconv.Itoa(pid))
	return TTYName(string(out)), err
}

// LeadRead reads the agent herdr recognizes in a lead's pane, held unless it is idle or done, and
// its visible screen with SGR, held unless the pane's scroll offset reads 0 just before and just
// after it: a viewer scrolled up moves what the visible read shows.
func (h *herdr) LeadRead(tag string) (LeadScreen, error) {
	p, _, err := h.resolve(tag, Ident{})
	if err != nil {
		return LeadScreen{}, err
	}
	r, err := call[struct {
		Agent struct {
			Agent  *string `json:"agent"`
			Status string  `json:"agent_status"`
		} `json:"agent"`
	}](h, "agent", "get", p.PaneID)
	if err != nil {
		return LeadScreen{}, err
	}
	s := LeadScreen{Cursor: -1, paneID: p.PaneID}
	switch {
	case r.Agent.Agent == nil:
		s.Held = "herdr recognizes no agent in it"
	case r.Agent.Status != "idle" && r.Agent.Status != "done":
		s.Held = "herdr reads its agent " + cmp.Or(r.Agent.Status, "unknown")
	}
	if r.Agent.Agent != nil {
		s.Agent = *r.Agent.Agent
	}
	before, err := h.offset(p.PaneID)
	if err != nil {
		return LeadScreen{}, err
	}
	out, err := h.run(false, "herdr", "pane", "read", p.PaneID, "--source", "visible", "--format", "ansi")
	if err != nil {
		return LeadScreen{}, err
	}
	after, err := h.offset(p.PaneID)
	if err != nil {
		return LeadScreen{}, err
	}
	if s.Held == "" && (before != 0 || after != 0) {
		s.Held = "a viewer has scrolled it"
	}
	s.Lines = screenLines(string(out))
	return s, nil
}

// offset is how far a viewer has scrolled pane id up from its bottom.
func (h *herdr) offset(id string) (int, error) {
	r, err := call[struct {
		Pane struct {
			Scroll struct {
				Offset *int `json:"offset_from_bottom"`
			} `json:"scroll"`
		} `json:"pane"`
	}](h, "pane", "get", id)
	if err == nil && r.Pane.Scroll.Offset == nil {
		err = fmt.Errorf("herdr pane %s reports no scroll offset", id)
	}
	if err != nil {
		return 0, err
	}
	return *r.Pane.Scroll.Offset, nil
}

// LeadRing submits the doorbell with agent prompt, which herdr refuses before any byte while the
// agent waits at a dialog it recognizes.
func (h *herdr) LeadRing(tag string, s LeadScreen) error {
	p, _, err := h.resolve(tag, Ident{})
	if err != nil {
		return err
	}
	if p.PaneID != s.paneID {
		return ErrHeld
	}
	_, err = h.run(false, "herdr", "agent", "prompt", p.PaneID, Doorbell)
	return err
}

func (h *herdr) Notify(tag, text string) error {
	if _, _, err := h.resolve(tag, Ident{}); err != nil {
		return err
	}
	_, err := h.run(false, "herdr", "notification", "show", "munsu", "--body", text)
	return err
}

// herdrSource names munsu's metadata in herdr's sidebar.
const herdrSource = "munsu"

func (h *herdr) Report(tag string, id Ident, summary, progress string) error {
	p, _, err := h.resolve(tag, id)
	if err != nil {
		return err
	}
	_, err = h.run(false, append(append([]string{"herdr", "pane", "report-metadata", p.PaneID, "--source", herdrSource}, token("summary", summary)...), token("progress", progress)...)...)
	return err
}

// ReportNeeds writes only to the recorded workspace; with none there is nothing to show it on.
func (h *herdr) ReportNeeds(text string) error {
	ws, err := h.workspace()
	if err != nil || ws == "" {
		return err
	}
	_, err = h.run(false, append([]string{"herdr", "workspace", "report-metadata", ws, "--source", herdrSource}, token("summary", text)...)...)
	return err
}

func token(name, value string) []string {
	if value == "" {
		return []string{"--clear-token", name}
	}
	return []string{"--token", name + "=" + value}
}

func (h *herdr) Kill(tag string, id Ident) error {
	p, pid, err := h.proven(tag, id)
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
	_, err = h.run(false, "herdr", "pane", "close", p.PaneID)
	return err
}

func (h *herdr) Attach(tag string, id Ident) error {
	cmds, err := h.attach(tag, id)
	for _, c := range cmds {
		if err == nil {
			_, err = h.run(false, c...)
		}
	}
	return err
}

func (h *herdr) AttachCmd(tag string, id Ident) (string, error) { return shellLine(h.attach(tag, id)) }

func (h *herdr) attach(tag string, id Ident) ([][]string, error) {
	p, _, err := h.resolve(tag, id)
	if err != nil {
		return nil, err
	}
	return [][]string{{"herdr", "tab", "focus", p.TabID}}, nil
}

func (h *herdr) Adopt() (string, error) {
	id := h.env("HERDR_PANE_ID")
	if id == "" {
		return "", ErrNoPane
	}
	return leadPrefix + id, nil
}
