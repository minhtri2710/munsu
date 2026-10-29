package pane

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// herdr runs seats in the workspace munsu created on this herdr server, each pane tagged by
// its label. Only the record proves which workspace that is; its "munsu" label is for readers.
// The lead's tag is "lead:<pane id>": herdr never reuses pane ids. herdr has no server-side
// pipe of a pane's output, so a herdr seat keeps no transcript.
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

func (h *herdr) resolve(tag string) (hpane, error) {
	ws, match := "", func(p hpane) bool { return p.Label == tag }
	if id, ok := strings.CutPrefix(tag, leadPrefix); tag == "" || ok && id == "" {
		return hpane{}, errBadTag
	} else if ok {
		match = func(p hpane) bool { return p.PaneID == id }
	} else {
		var err error
		if ws, err = h.workspace(); err != nil {
			return hpane{}, err
		}
		if ws == "" {
			return hpane{}, ErrGone
		}
	}
	ps, err := h.panes(ws)
	if answered(err, "workspace_not_found") {
		return hpane{}, ErrGone
	}
	if err != nil {
		return hpane{}, err
	}
	for _, p := range ps {
		if match(p) {
			return p, nil
		}
	}
	return hpane{}, ErrGone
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

func (h *herdr) Spawn(tag, cwd, _ string, argv []string) error {
	ws, err := h.workspace()
	if err != nil {
		return err
	}
	var ps []hpane
	if ws != "" {
		if ps, err = h.panes(ws); answered(err, "workspace_not_found") {
			ws = ""
		} else if err != nil {
			return err
		}
	}
	var id string
	if ws == "" {
		r, err := call[struct {
			RootPane hpane `json:"root_pane"`
		}](h, "workspace", "create", "--label", herdrWorkspace, "--cwd", cwd, "--no-focus")
		if err != nil {
			return err
		}
		if err := h.own(r.RootPane.WorkspaceID); err != nil {
			h.run(false, "herdr", "workspace", "close", r.RootPane.WorkspaceID)
			return err
		}
		id = r.RootPane.PaneID
	} else {
		if len(ps) == 0 {
			return fmt.Errorf("herdr workspace %s has no pane to split", ws)
		}
		r, err := call[struct {
			Pane hpane `json:"pane"`
		}](h, "pane", "split", "--pane", ps[len(ps)-1].PaneID, "--direction", "right", "--cwd", cwd, "--no-focus")
		if err != nil {
			return err
		}
		id = r.Pane.PaneID
	}
	if _, err := h.run(false, "herdr", "pane", "rename", id, tag); err != nil {
		return err
	}
	_, err = h.run(false, "herdr", "pane", "run", id, "exec "+shellJoin(argv))
	return err
}

func (h *herdr) PanePID(tag string) (int, error) {
	p, err := h.resolve(tag)
	if err != nil {
		return 0, err
	}
	return h.pid(p.PaneID)
}

func (h *herdr) Alive(tag string, id Ident) State {
	p, err := h.resolve(tag)
	pid := 0
	if err == nil {
		pid, err = h.pid(p.PaneID)
	}
	return check(pid, err, id, h.probe)
}

// Read reads only the viewport: no herdr read gives scrollback with a known viewport boundary.
func (h *herdr) Read(tag string, _ int) (Screen, error) {
	p, err := h.resolve(tag)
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
func (h *herdr) Ring(tag string) error {
	p, err := h.resolve(tag)
	if err != nil {
		return err
	}
	_, err = h.run(false, "herdr", "pane", "run", p.PaneID, Doorbell)
	return err
}

func (h *herdr) Notify(tag, text string) error {
	if _, err := h.resolve(tag); err != nil {
		return err
	}
	_, err := h.run(false, "herdr", "notification", "show", "munsu", "--body", text)
	return err
}

// herdrSource names munsu's metadata in herdr's sidebar.
const herdrSource = "munsu"

func (h *herdr) Report(tag, summary, progress string) error {
	p, err := h.resolve(tag)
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
	p, err := h.resolve(tag)
	if errors.Is(err, ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	pid, err := h.pid(p.PaneID)
	if errors.Is(err, ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := killable(pid, id, h.probe); err != nil {
		return err
	}
	_, err = h.run(false, "herdr", "pane", "close", p.PaneID)
	return err
}

func (h *herdr) Attach(tag string) error {
	cmds, err := h.attach(tag)
	for _, c := range cmds {
		if err == nil {
			_, err = h.run(false, c...)
		}
	}
	return err
}

func (h *herdr) AttachCmd(tag string) (string, error) { return shellLine(h.attach(tag)) }

func (h *herdr) attach(tag string) ([][]string, error) {
	p, err := h.resolve(tag)
	if err != nil {
		return nil, err
	}
	return [][]string{{"herdr", "workspace", "focus", p.WorkspaceID}, {"herdr", "pane", "zoom", p.PaneID, "--on"}}, nil
}

func (h *herdr) Adopt() (string, error) {
	id := h.env("HERDR_PANE_ID")
	if id == "" {
		return "", ErrNoPane
	}
	return leadPrefix + id, nil
}
