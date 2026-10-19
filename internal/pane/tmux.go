package pane

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// tmux runs seats on the private server `tmux -L munsu`, one window per seat tagged
// @munsu_seat. The lead pane lives on the Human's server, tagged @munsu_lead; its tag is
// "lead:<value>:<socket>".
type tmux struct{ deps }

var seatServer = []string{"tmux", "-L", "munsu"}

type tpane struct {
	srv []string
	id  string
	pid int
}

func (t *tmux) tm(srv []string, args ...string) ([]byte, error) {
	return t.run(false, append(append([]string{}, srv...), args...)...)
}

func (t *tmux) resolve(tag string) (tpane, error) {
	srv, opt, val := seatServer, "@munsu_seat", tag
	if rest, ok := strings.CutPrefix(tag, leadPrefix); ok {
		v, sock, _ := strings.Cut(rest, ":")
		if sock == "" {
			return tpane{}, errBadTag
		}
		srv, opt, val = []string{"tmux", "-S", sock}, "@munsu_lead", v
	}
	if val == "" {
		return tpane{}, errBadTag
	}
	out, err := t.tm(srv, "list-panes", "-a", "-F", "#{pane_id} #{pane_pid} #{"+opt+"}")
	if err != nil {
		if s := err.Error(); strings.Contains(s, "no server running") || strings.Contains(s, "No such file or directory") {
			return tpane{}, errGone
		}
		return tpane{}, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, " ", 3)
		if len(f) == 3 && f[2] == val {
			pid, err := strconv.Atoi(f[1])
			if err != nil {
				return tpane{}, fmt.Errorf("tmux pane %s has pid %q", f[0], f[1])
			}
			return tpane{srv, f[0], pid}, nil
		}
	}
	return tpane{}, errGone
}

func (t *tmux) Spawn(tag, cwd string, argv []string) error {
	// The last new-window covers another process creating the session between our two tries.
	var out []byte
	var err error
	for _, create := range [][]string{{"new-window", "-t", "munsu:"}, {"new-session", "-s", "munsu"}, {"new-window", "-t", "munsu:"}} {
		args := append(create, "-d", "-P", "-F", "#{pane_id}", "-c", cwd, "--")
		if out, err = t.tm(seatServer, append(args, argv...)...); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	_, err = t.tm(seatServer, "set-option", "-p", "-t", strings.TrimSpace(string(out)), "@munsu_seat", tag)
	return err
}

func (t *tmux) PanePID(tag string) (int, error) {
	p, err := t.resolve(tag)
	return p.pid, err
}

func (t *tmux) Alive(tag string, id Ident) State {
	p, err := t.resolve(tag)
	return check(p.pid, err, id, t.probe)
}

func (t *tmux) Read(tag string, lines int) ([]string, error) {
	p, err := t.resolve(tag)
	if err != nil {
		return nil, err
	}
	out, err := t.tm(p.srv, "capture-pane", "-p", "-t", p.id, "-S", strconv.Itoa(-lines))
	if err != nil {
		return nil, err
	}
	return lastLines(string(out), lines), nil
}

func (t *tmux) Ring(tag string) error {
	p, err := t.resolve(tag)
	if err != nil {
		return err
	}
	if _, err := t.tm(p.srv, "send-keys", "-t", p.id, "-l", Doorbell); err != nil {
		return err
	}
	_, err = t.tm(p.srv, "send-keys", "-t", p.id, "Enter")
	return err
}

func (t *tmux) Notify(tag, text string) error {
	p, err := t.resolve(tag)
	if err != nil {
		return err
	}
	_, err = t.tm(p.srv, "display-message", "-t", p.id, strings.ReplaceAll(text, "#", "##"))
	return err
}

func (t *tmux) Kill(tag string, id Ident) error {
	p, err := t.resolve(tag)
	if errors.Is(err, errGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := killable(p.pid, id, t.probe); err != nil {
		return err
	}
	_, err = t.tm(p.srv, "kill-pane", "-t", p.id)
	return err
}

func (t *tmux) Attach(tag string) error {
	p, err := t.resolve(tag)
	if err != nil {
		return err
	}
	if _, err := t.tm(p.srv, "select-window", "-t", p.id); err != nil {
		return err
	}
	_, err = t.run(true, append(append([]string{}, p.srv...), "attach-session", "-t", p.id)...)
	return err
}

func (t *tmux) Adopt() (string, error) {
	pane, sock := t.env("TMUX_PANE"), strings.Split(t.env("TMUX"), ",")[0]
	if pane == "" || sock == "" {
		return "", ErrNoPane
	}
	srv := []string{"tmux", "-S", sock}
	out, err := t.tm(srv, "show-options", "-p", "-q", "-v", "-t", pane, "@munsu_lead")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(out))
	if v == "" {
		v = randHex()
		if _, err := t.tm(srv, "set-option", "-p", "-t", pane, "@munsu_lead", v); err != nil {
			return "", err
		}
	}
	return leadPrefix + v + ":" + sock, nil
}
