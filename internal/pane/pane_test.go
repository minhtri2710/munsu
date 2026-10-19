package pane

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fake struct {
	calls [][]string
	reply func(args []string) (string, error)
}

func (f *fake) run(tty bool, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	out, err := f.reply(args)
	return []byte(out), err
}

func (f *fake) last() []string { return f.calls[len(f.calls)-1] }

const seatTag = "t1/soldier-1"

var start = time.Date(2026, 10, 19, 9, 0, 0, 0, time.Local)

// fakeHost answers the read-only calls of either host: the seat pane has pid panePID, and
// listErr fails the pane listing as a host error would.
func fakeHost(kind string, panePID int, listErr error, env map[string]string, probe func(int) (Ident, error)) (Host, *fake) {
	f := &fake{}
	d := deps{f.run, probe, func(k string) string { return env[k] }}
	if kind == "tmux" {
		f.reply = func(a []string) (string, error) {
			switch a[3] {
			case "list-panes":
				return fmt.Sprintf("%%1 11 other\n%%7 %d %s\n", panePID, seatTag), listErr
			case "capture-pane":
				return "a\nb\nc\nd\n\n\n", nil
			}
			return "", nil
		}
		return &tmux{d}, f
	}
	f.reply = func(a []string) (string, error) {
		switch strings.Join(a[1:3], " ") {
		case "workspace list":
			return `{"result":{"workspaces":[{"workspace_id":"w2","label":"other"},{"workspace_id":"w9","label":"munsu"}]}}`, listErr
		case "pane list":
			return `{"result":{"panes":[{"pane_id":"w9:p1","workspace_id":"w9","label":"x"},{"pane_id":"w9:p2","workspace_id":"w9","label":"` + seatTag + `"}]}}`, nil
		case "pane process-info":
			return fmt.Sprintf(`{"result":{"process_info":{"pane_id":"w9:p2","shell_pid":%d}}}`, panePID), nil
		case "pane read":
			return `{"result":{"read":{"text":"a\nb\nc\nd\n\n\n"}}}`, nil
		}
		return `{"id":"1","result":{}}`, nil
	}
	return &herdr{d}, f
}

func TestAliveAndKill(t *testing.T) {
	rec := Ident{PID: 4242, Start: start, Program: "/usr/local/bin/claude"}
	is := func(id Ident, err error) func(int) (Ident, error) {
		return func(int) (Ident, error) { return id, err }
	}
	rows := []struct {
		name    string
		tag     string
		panePID int
		listErr error
		probe   func(int) (Ident, error)
		state   State
		killErr string // "" means Kill closes the pane, "-" means Kill returns nil without closing
	}{
		{"matching ident kills", seatTag, 4242, nil, is(Ident{4242, start, "claude --resume x"}, nil), Alive, ""},
		{"interpreter-run program matches", seatTag, 4242, nil, is(Ident{4242, start, "node /usr/local/bin/claude"}, nil), Alive, ""},
		{"start time mismatch never signals", seatTag, 4242, nil, is(Ident{4242, start.Add(time.Second), "claude"}, nil), Dead, ErrMismatch.Error()},
		{"program mismatch never signals", seatTag, 4242, nil, is(Ident{4242, start, "vim notes.txt"}, nil), Dead, ErrMismatch.Error()},
		{"pane pid differs never signals", seatTag, 999, nil, is(Ident{4242, start, "claude"}, nil), Dead, ErrMismatch.Error()},
		{"process gone never signals", seatTag, 4242, nil, is(Ident{}, ErrNoProcess), Dead, ErrMismatch.Error()},
		{"process table error reads unknown", seatTag, 4242, nil, is(Ident{}, errors.New("ps failed")), Unknown, "cannot read the seat process"},
		{"host error reads unknown", seatTag, 4242, errors.New("connection refused"), is(Ident{4242, start, "claude"}, nil), Unknown, "connection refused"},
		{"pane gone reads dead", "t1/gone", 4242, nil, is(Ident{4242, start, "claude"}, nil), Dead, "-"},
	}
	for _, kind := range []string{"tmux", "herdr"} {
		closeCmd := map[string][]string{"tmux": {"tmux", "-L", "munsu", "kill-pane", "-t", "%7"}, "herdr": {"herdr", "pane", "close", "w9:p2"}}[kind]
		for _, r := range rows {
			t.Run(kind+"/"+r.name, func(t *testing.T) {
				h, _ := fakeHost(kind, r.panePID, r.listErr, nil, r.probe)
				if got := h.Alive(r.tag, rec); got != r.state {
					t.Fatalf("Alive = %v, want %v", got, r.state)
				}
				h, f := fakeHost(kind, r.panePID, r.listErr, nil, r.probe)
				err := h.Kill(r.tag, rec)
				closed := reflect.DeepEqual(f.last(), closeCmd)
				switch r.killErr {
				case "":
					if err != nil || !closed {
						t.Fatalf("Kill err=%v closed=%v, want the pane closed", err, closed)
					}
				case "-":
					if err != nil || closed {
						t.Fatalf("Kill err=%v closed=%v, want a no-op", err, closed)
					}
				default:
					if err == nil || !strings.Contains(err.Error(), r.killErr) || closed {
						t.Fatalf("Kill err=%v closed=%v, want %q and no close", err, closed, r.killErr)
					}
				}
			})
		}
	}
}

func TestTmuxNoServerReadsDead(t *testing.T) {
	for _, msg := range []string{"no server running on /tmp/tmux-501/munsu", "error connecting to /tmp/tmux-501/munsu (No such file or directory)"} {
		h, _ := fakeHost("tmux", 1, errors.New(msg), nil, nil)
		if got := h.Alive(seatTag, Ident{PID: 1}); got != Dead {
			t.Errorf("%s: Alive = %v, want Dead", msg, got)
		}
	}
}

// Every call resolves the tag first, then acts on the resolved pane id.
func TestCommands(t *testing.T) {
	sock := "/tmp/tmux-501/default"
	resolveT := []string{"tmux", "-L", "munsu", "list-panes", "-a", "-F", "#{pane_id} #{pane_pid} #{@munsu_seat}"}
	resolveH := [][]string{{"herdr", "workspace", "list"}, {"herdr", "pane", "list", "--workspace", "w9"}}
	tm := func(a ...string) []string { return append([]string{"tmux", "-L", "munsu"}, a...) }
	rows := []struct {
		kind string
		op   func(Host) error
		want [][]string
	}{
		{"tmux", func(h Host) error { return h.Ring(seatTag) }, [][]string{resolveT,
			tm("send-keys", "-t", "%7", "-l", ": munsu message waiting, run munsu inbox"), tm("send-keys", "-t", "%7", "Enter")}},
		{"herdr", func(h Host) error { return h.Ring(seatTag) }, append(resolveH,
			[]string{"herdr", "pane", "run", "w9:p2", ": munsu message waiting, run munsu inbox"})},
		{"tmux", func(h Host) error { _, err := h.Read(seatTag, 3); return err }, [][]string{resolveT,
			tm("capture-pane", "-p", "-t", "%7", "-S", "-3")}},
		{"herdr", func(h Host) error { _, err := h.Read(seatTag, 3); return err }, append(resolveH,
			[]string{"herdr", "pane", "read", "w9:p2", "--source", "recent", "--lines", "3"})},
		{"tmux", func(h Host) error { return h.Notify(seatTag, "50# done") }, [][]string{resolveT,
			tm("display-message", "-t", "%7", "50## done")}},
		{"herdr", func(h Host) error { return h.Notify(seatTag, "50# done") }, append(resolveH,
			[]string{"herdr", "notification", "show", "munsu", "--body", "50# done"})},
		{"tmux", func(h Host) error { return h.Attach(seatTag) }, [][]string{resolveT,
			tm("select-window", "-t", "%7"), tm("attach-session", "-t", "%7")}},
		{"herdr", func(h Host) error { return h.Attach(seatTag) }, append(resolveH,
			[]string{"herdr", "workspace", "focus", "w9"}, []string{"herdr", "pane", "zoom", "w9:p2", "--on"})},
		{"tmux", func(h Host) error { _, err := h.PanePID(seatTag); return err }, [][]string{resolveT}},
		{"herdr", func(h Host) error { _, err := h.PanePID(seatTag); return err }, append(resolveH,
			[]string{"herdr", "pane", "process-info", "--pane", "w9:p2"})},
		{"tmux", func(h Host) error { return h.Ring("lead:ab12:" + sock) }, [][]string{
			{"tmux", "-S", sock, "list-panes", "-a", "-F", "#{pane_id} #{pane_pid} #{@munsu_lead}"},
			{"tmux", "-S", sock, "send-keys", "-t", "%7", "-l", Doorbell}, {"tmux", "-S", sock, "send-keys", "-t", "%7", "Enter"}}},
		{"herdr", func(h Host) error { return h.Ring("lead:w9:p2") }, [][]string{
			{"herdr", "pane", "list"}, {"herdr", "pane", "run", "w9:p2", Doorbell}}},
	}
	for i, r := range rows {
		h, f := fakeHost(r.kind, 4242, nil, nil, nil)
		if r.kind == "tmux" && strings.HasPrefix(r.want[0][2], "/") {
			f.reply = func(a []string) (string, error) { return "%1 11 zz\n%7 4242 ab12\n", nil }
		}
		if err := r.op(h); err != nil {
			t.Fatalf("row %d %s: %v", i, r.kind, err)
		}
		if !reflect.DeepEqual(f.calls, r.want) {
			t.Errorf("row %d %s calls:\n got %q\nwant %q", i, r.kind, f.calls, r.want)
		}
	}
}

func TestRead(t *testing.T) {
	for _, kind := range []string{"tmux", "herdr"} {
		h, _ := fakeHost(kind, 1, nil, nil, nil)
		got, err := h.Read(seatTag, 3)
		if err != nil || !reflect.DeepEqual(got, []string{"b", "c", "d"}) {
			t.Errorf("%s Read = %q, %v; want the last 3 non-blank-tail lines", kind, got, err)
		}
	}
}

func TestSpawn(t *testing.T) {
	argv := []string{"/opt/my bin/munsu", "exec-seat", "t1", "soldier-1"}
	tm := func(a ...string) []string { return append([]string{"tmux", "-L", "munsu"}, a...) }
	for _, hasSession := range []bool{false, true} {
		f := &fake{reply: func(a []string) (string, error) {
			if a[3] == "has-session" && !hasSession {
				return "", errors.New("no server running on /tmp/tmux-501/munsu")
			}
			return "%5\n", nil
		}}
		if err := (&tmux{deps{run: f.run}}).Spawn(seatTag, "/w", argv); err != nil {
			t.Fatal(err)
		}
		create := []string{"new-session", "-s", "munsu"}
		if hasSession {
			create = []string{"new-window", "-t", "munsu:"}
		}
		want := [][]string{tm("has-session", "-t", "munsu"),
			tm(append(append(create, "-d", "-P", "-F", "#{pane_id}", "-c", "/w", "--"), argv...)...),
			tm("set-option", "-p", "-t", "%5", "@munsu_seat", seatTag)}
		if !reflect.DeepEqual(f.calls, want) {
			t.Errorf("tmux session=%v calls:\n got %q\nwant %q", hasSession, f.calls, want)
		}
	}
	for _, hasWS := range []bool{false, true} {
		f := &fake{reply: func(a []string) (string, error) {
			switch strings.Join(a[1:3], " ") {
			case "workspace list":
				if hasWS {
					return `{"result":{"workspaces":[{"workspace_id":"w9","label":"munsu"}]}}`, nil
				}
				return `{"result":{"workspaces":[{"workspace_id":"w1","label":"main"}]}}`, nil
			case "workspace create":
				return `{"result":{"root_pane":{"pane_id":"w9:p1"}}}`, nil
			case "pane list":
				return `{"result":{"panes":[{"pane_id":"w9:p1"},{"pane_id":"w9:p3"}]}}`, nil
			case "pane split":
				return `{"result":{"pane":{"pane_id":"w9:p4"}}}`, nil
			}
			return `{}`, nil
		}}
		if err := (&herdr{deps{run: f.run}}).Spawn(seatTag, "/w", argv); err != nil {
			t.Fatal(err)
		}
		want := [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "create", "--label", "munsu", "--cwd", "/w", "--no-focus"}}
		id := "w9:p1"
		if hasWS {
			want = [][]string{want[0], {"herdr", "pane", "list", "--workspace", "w9"},
				{"herdr", "pane", "split", "--pane", "w9:p3", "--direction", "right", "--cwd", "/w", "--no-focus"}}
			id = "w9:p4"
		}
		want = append(want, []string{"herdr", "pane", "rename", id, seatTag},
			[]string{"herdr", "pane", "run", id, "exec '/opt/my bin/munsu' exec-seat t1 soldier-1"})
		if !reflect.DeepEqual(f.calls, want) {
			t.Errorf("herdr workspace=%v calls:\n got %q\nwant %q", hasWS, f.calls, want)
		}
	}
}

func TestAdopt(t *testing.T) {
	sock := "/tmp/tmux-501/default"
	inTmux := map[string]string{"TMUX": sock + ",123,0", "TMUX_PANE": "%3"}
	for _, existing := range []string{"", "ab12"} {
		f := &fake{reply: func(a []string) (string, error) {
			if a[3] == "show-options" {
				return existing + "\n", nil
			}
			return "", nil
		}}
		tag, err := (&tmux{deps{run: f.run, env: func(k string) string { return inTmux[k] }}}).Adopt()
		if err != nil {
			t.Fatal(err)
		}
		v, gotSock, _ := strings.Cut(strings.TrimPrefix(tag, leadPrefix), ":")
		if gotSock != sock || (existing != "" && v != existing) || (existing == "" && len(v) != 8) {
			t.Errorf("existing %q: tag %q", existing, tag)
		}
		if set := f.last(); (existing == "") != (set[3] == "set-option") || (existing == "" && !reflect.DeepEqual(set,
			[]string{"tmux", "-S", sock, "set-option", "-p", "-t", "%3", "@munsu_lead", v})) {
			t.Errorf("existing %q: last call %q", existing, set)
		}
	}
	h := &herdr{deps{env: func(k string) string { return map[string]string{"HERDR_PANE_ID": "w1:p4"}[k] }}}
	if tag, err := h.Adopt(); tag != "lead:w1:p4" || err != nil {
		t.Errorf("herdr Adopt = %q, %v", tag, err)
	}
	none := deps{env: func(string) string { return "" }}
	for _, h := range []Host{&tmux{none}, &herdr{none}} {
		if _, err := h.Adopt(); !errors.Is(err, ErrNoPane) {
			t.Errorf("%T Adopt outside a pane = %v, want ErrNoPane", h, err)
		}
	}
}

func TestNewRefusesMissingHost(t *testing.T) {
	withTmux := t.TempDir()
	if err := os.WriteFile(filepath.Join(withTmux, "tmux"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name, host, path, refusal string
	}{
		{"missing binary blocks", "tmux", t.TempDir(), "pane host tmux is not installed"},
		{"installed binary allows", "tmux", withTmux, ""},
		{"unknown host blocks", "zellij", withTmux, `unknown pane host "zellij"`},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			t.Setenv("PATH", r.path)
			_, err := New(r.host)
			if r.refusal == "" && err != nil || r.refusal != "" && (err == nil || !strings.Contains(err.Error(), r.refusal)) {
				t.Fatalf("New(%q) = %v, want %q", r.host, err, r.refusal)
			}
		})
	}
}

func TestParsePS(t *testing.T) {
	id, err := parsePS(7, []byte("Mon Oct  5 09:01:02 2026     /usr/local/bin/node /x/bin/pi --flag\n"))
	want := Ident{7, time.Date(2026, 10, 5, 9, 1, 2, 0, time.Local), "/usr/local/bin/node /x/bin/pi --flag"}
	if err != nil || !id.Start.Equal(want.Start) || id.Program != want.Program {
		t.Fatalf("parsePS = %+v, %v", id, err)
	}
	if _, err := parsePS(7, []byte("garbage\n")); err == nil {
		t.Fatal("parsePS accepted garbage")
	}
}

func TestProbe(t *testing.T) {
	id, err := Probe(os.Getpid())
	if err != nil || !sameProgram(id.Program, os.Args[0]) || time.Since(id.Start) > time.Hour {
		t.Fatalf("Probe(self) = %+v, %v", id, err)
	}
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(c.Process.Pid); !errors.Is(err, ErrNoProcess) {
		t.Fatalf("Probe(exited) = %v, want ErrNoProcess", err)
	}
}
