package pane

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type fake struct {
	calls [][]string
	tty   []int // indices of calls run with the terminal handed over
	reply func(args []string) (string, error)
}

func (f *fake) run(tty bool, args ...string) ([]byte, error) {
	if tty {
		f.tty = append(f.tty, len(f.calls))
	}
	f.calls = append(f.calls, args)
	out, err := f.reply(args)
	return []byte(out), err
}

func (f *fake) last() []string {
	if len(f.calls) == 0 {
		return nil
	}
	return f.calls[len(f.calls)-1]
}

const seatTag = "t1/soldier-1"

// seatSock is the seat server's socket in a munsu home whose path holds a space and a comma.
const seatSock = "/h/my home,1/.munsu/tmux.sock"

var start = time.Date(2026, 10, 19, 9, 0, 0, 0, time.Local)

// owns writes a herdr record that makes ws munsu's workspace on the default server.
func owns(t *testing.T, ws string) string {
	p := filepath.Join(t.TempDir(), "herdr.yaml")
	if err := os.WriteFile(p, []byte("format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: "+ws+"}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeHost answers the read-only calls of either host: the seat pane has pid panePID, or on
// tmux is a dead kept pane when panePID is negative, and listErr fails the pane listing as a
// host error would. Each host also lists an untagged pane.
func fakeHost(t *testing.T, kind string, panePID int, listErr error, env map[string]string, probe func(int) (Ident, error)) (Host, *fake) {
	f := &fake{}
	d := deps{f.run, probe, func(k string) string { return env[k] }}
	if kind == "tmux" {
		f.reply = func(a []string) (string, error) {
			switch a[3] {
			case "list-panes":
				seat := fmt.Sprintf("%%7 0 %d %s", panePID, seatTag)
				if panePID < 0 {
					seat = "%7 1  " + seatTag
				}
				return "%0 0 4242 \n%1 0 11 other\n" + seat + "\n", listErr
			case "display-message":
				// A 6-row screen below one scrolled line: trimming its blank rows first would
				// count that line among the last 6.
				return "6\nscrolled\na\nb\nc\nd\n\n\n", nil
			case "capture-pane":
				return "scrolled\na\nb  \nc \nd\n\n\n", nil
			}
			return "", nil
		}
		return &tmux{d, "", seatSock}, f
	}
	f.reply = func(a []string) (string, error) {
		switch strings.Join(a[1:3], " ") {
		case "workspace list":
			return `{"result":{"workspaces":[{"workspace_id":"w2","label":"other"},{"workspace_id":"w9","label":"munsu"}]}}`, listErr
		case "pane list":
			// w9:p5 is a husk: a pane under the seat's tag whose process is not the seat's, as
			// herdr restores after its server restarts. Listed first, it is never the seat's.
			return `{"result":{"panes":[{"pane_id":"w9:p0","workspace_id":"w9","label":null},{"pane_id":"w9:p1","workspace_id":"w9","label":"x"},{"pane_id":"w9:p5","workspace_id":"w9","label":"` + seatTag + `","tab_id":"w9:t5"},{"pane_id":"w9:p2","workspace_id":"w9","label":"` + seatTag + `","tab_id":"w9:t3"}]}}`, nil
		case "pane process-info":
			if a[4] == "w9:p5" {
				return `{"result":{"process_info":{"pane_id":"w9:p5","shell_pid":777}}}`, nil
			}
			return fmt.Sprintf(`{"result":{"process_info":{"pane_id":"%s","shell_pid":%d}}}`, a[4], panePID), nil
		case "pane read":
			return "a\nb\nc\nd\n", nil
		case "pane get":
			off := map[bool]string{true: "3", false: "0"}[a[3] == "w9:p5"]
			return `{"result":{"type":"pane_info","pane":{"pane_id":"` + a[3] + `","scroll":{"offset_from_bottom":` + off + `,"max_offset_from_bottom":252,"viewport_rows":49}}}}`, nil
		case "agent get":
			status, agent := map[bool]string{true: "blocked", false: "idle"}[a[3] == "w9:p1"], map[bool]string{true: "null", false: `"claude"`}[a[3] == "w9:p0"]
			return `{"result":{"type":"agent_info","agent":{"agent":` + agent + `,"agent_status":"` + status + `","pane_id":"` + a[3] + `"}}}`, nil
		case "-o tty=":
			return "ttys004\n", nil
		}
		return `{"id":"1","result":{}}`, nil
	}
	return &herdr{d, owns(t, "w9")}, f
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
		// replaced is what Replaced says of rec; execd: the ident Now proves for it is Alive in the
		// pane, which Kill then closes.
		replaced string
		execd    bool
	}{
		{"matching ident kills", seatTag, 4242, nil, is(Ident{4242, start, "claude --resume x"}, nil), Alive, "", "", false},
		{"interpreter-run program matches", seatTag, 4242, nil, is(Ident{4242, start, "node /usr/local/bin/claude"}, nil), Alive, "", "", false},
		{"start time mismatch never signals", seatTag, 4242, nil, is(Ident{4242, start.Add(time.Second), "claude"}, nil), Dead, ErrMismatch.Error(), "", false},
		{"program mismatch never signals", seatTag, 4242, nil, is(Ident{4242, start, "vim notes.txt"}, nil), Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", true},
		{"a script an interpreter runs is the program", seatTag, 4242, nil, is(Ident{4242, start, "/bin/sh /opt/bin/fake --x"}, nil), Dead, ErrMismatch.Error(), "pid 4242 now runs fake, not claude", true},
		{"another program in another pane never signals", seatTag, 999, nil, is(Ident{4242, start, "vim notes.txt"}, nil), Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", false},
		{"pane pid differs never signals", seatTag, 999, nil, is(Ident{4242, start, "claude"}, nil), Dead, ErrMismatch.Error(), "", false},
		{"process gone never signals", seatTag, 4242, nil, is(Ident{}, ErrNoProcess), Dead, ErrMismatch.Error(), "", false},
		{"dead kept pane reads dead and closes without a probe", seatTag, -1, nil, is(Ident{}, errors.New("ps failed")), Dead, "", "", false},
		{"process table error reads unknown", seatTag, 4242, nil, is(Ident{}, errors.New("ps failed")), Unknown, "cannot read the seat process", "", false},
		{"host error reads unknown", seatTag, 4242, errors.New("error connecting to " + seatSock + " (Permission denied)"), is(Ident{4242, start, "claude"}, nil), Unknown, "Permission denied", "", false},
		{"pane gone reads dead", "t1/gone", 4242, nil, is(Ident{4242, start, "claude"}, nil), Dead, "-", "", false},
		{"empty tag matches no untagged pane", "", 4242, nil, is(Ident{4242, start, "claude"}, nil), Unknown, errBadTag.Error(), "", false},
		{"empty lead tag matches no untagged pane", "lead:", 4242, nil, is(Ident{4242, start, "claude"}, nil), Unknown, errBadTag.Error(), "", false},
	}
	for _, kind := range []string{"tmux", "herdr"} {
		closeCmd := map[string][]string{"tmux": {"tmux", "-S", seatSock, "kill-pane", "-t", "%7"}, "herdr": {"herdr", "pane", "close", "w9:p2"}}[kind]
		for _, r := range rows {
			if r.panePID < 0 && kind == "herdr" {
				continue // herdr keeps no pane after its process exits
			}
			// herdr's seat pane is the one whose process has rec's pid; with none, it has no pane.
			gone, killErr := kind == "herdr" && r.panePID != rec.PID, r.killErr
			if gone {
				killErr = "-"
			}
			t.Run(kind+"/"+r.name, func(t *testing.T) {
				h, _ := fakeHost(t, kind, r.panePID, r.listErr, nil, r.probe)
				if got := h.Alive(r.tag, rec); got != r.state {
					t.Fatalf("Alive = %v, want %v", got, r.state)
				}
				h, f := fakeHost(t, kind, r.panePID, r.listErr, nil, r.probe)
				err := h.Kill(r.tag, rec)
				closed := reflect.DeepEqual(f.last(), closeCmd)
				switch killErr {
				case "":
					if err != nil || !closed {
						t.Fatalf("Kill err=%v closed=%v, want the pane closed", err, closed)
					}
				case "-":
					if err != nil || closed {
						t.Fatalf("Kill err=%v closed=%v, want a no-op", err, closed)
					}
				default:
					if err == nil || !strings.Contains(err.Error(), killErr) || closed {
						t.Fatalf("Kill err=%v closed=%v, want %q and no close", err, closed, killErr)
					}
				}
				if got := Replaced(rec, r.probe); got != r.replaced {
					t.Fatalf("Replaced = %q, want %q", got, r.replaced)
				}
				if now, s := Now(rec, r.probe); r.replaced != "" {
					h, f := fakeHost(t, kind, r.panePID, r.listErr, nil, r.probe)
					alive := h.Alive(r.tag, now) == Alive
					err := h.Kill(r.tag, now)
					if closed := reflect.DeepEqual(f.last(), closeCmd); s != Alive || alive != r.execd || closed != r.execd || (err == nil) != (r.execd || gone) {
						t.Fatalf("the exec'd ident %+v: alive %v, Kill err=%v closed=%v; want %v", now, alive, err, closed, r.execd)
					}
				}
			})
		}
	}
}

// Host answers that are not a plain listing: which read as gone (Alive dead, PanePID ErrGone,
// Kill a no-op), which as unknown (each an error).
func TestHostStates(t *testing.T) {
	tmuxErr := func(msg string) func([]string) (string, error) {
		return func([]string) (string, error) { return "", errors.New(msg) }
	}
	// The Human's own workspace holds a pane carrying the seat's label; it must never match.
	herdrNoWS := func(a []string) (string, error) {
		switch strings.Join(a[1:3], " ") {
		case "workspace list":
			return `{"result":{"workspaces":[{"workspace_id":"w2","label":"other"}]}}`, nil
		case "pane list":
			return `{"result":{"panes":[{"pane_id":"w2:p1","workspace_id":"w2","label":"` + seatTag + `"}]}}`, nil
		}
		return `{"result":{"process_info":{"pane_id":"w2:p1","shell_pid":1}}}`, nil
	}
	tmuxList := func(out string) func([]string) (string, error) {
		return func([]string) (string, error) { return out, nil }
	}
	herdrNullPID := func(a []string) (string, error) {
		switch a[2] {
		case "list":
			if a[1] == "workspace" {
				return `{"result":{"workspaces":[{"workspace_id":"w9","label":"munsu"}]}}`, nil
			}
			return `{"result":{"panes":[{"pane_id":"w9:p2","label":"` + seatTag + `"}]}}`, nil
		}
		return `{"result":{"process_info":{"pane_id":"w9:p2","shell_pid":null}}}`, nil
	}
	// herdrListErr fails the workspace's pane list with herdr's error code, as when the workspace
	// closed with its last pane after workspace list read it.
	herdrListErr := func(code string) func([]string) (string, error) {
		return func(a []string) (string, error) {
			if a[1] == "workspace" {
				return `{"result":{"workspaces":[{"workspace_id":"w9","label":"munsu"}]}}`, nil
			}
			return "", errors.New(`herdr pane: exit status 1: {"error":{"code":"` + code + `","message":"workspace w9 not found"},"id":"cli:pane:list"}`)
		}
	}
	// herdrInfoErr fails the seat pane's process-info with herdr's error code, as when the pane
	// closed with its process after pane list read it.
	herdrInfoErr := func(code string) func([]string) (string, error) {
		return func(a []string) (string, error) {
			switch strings.Join(a[1:3], " ") {
			case "workspace list":
				return `{"result":{"workspaces":[{"workspace_id":"w9","label":"munsu"}]}}`, nil
			case "pane list":
				return `{"result":{"panes":[{"pane_id":"w9:p2","workspace_id":"w9","label":"` + seatTag + `"}]}}`, nil
			}
			return "", errors.New(`herdr pane: exit status 1: {"error":{"code":"` + code + `","message":"pane not found"},"id":"cli:pane:process_info"}`)
		}
	}
	live := Ident{PID: 1, Start: start, Program: "claude"}
	rows := []struct {
		name, kind, tag string
		reply           func([]string) (string, error)
		want            State
	}{
		{"tmux no server reads dead", "tmux", seatTag, tmuxErr("no server running on " + seatSock), Dead},
		{"tmux missing socket reads dead", "tmux", seatTag, tmuxErr("error connecting to " + seatSock + " (No such file or directory)"), Dead},
		{"tmux socket permission denied reads unknown", "tmux", seatTag, tmuxErr("error connecting to " + seatSock + " (Permission denied)"), Unknown},
		{"tmux lead tag without value reads unknown", "tmux", "lead::/tmp/tmux-501/default", tmuxList("%0 0 1 \n"), Unknown},
		{"tmux lead tag without socket reads unknown", "tmux", "lead:ab12:", tmuxList("%0 0 1 ab12\n"), Unknown},
		{"herdr without the recorded workspace reads dead", "herdr", seatTag, herdrNoWS, Dead},
		{"herdr pane without a process reads unknown", "herdr", seatTag, herdrNullPID, Unknown},
		{"herdr seat in an unrecorded munsu-labelled workspace reads dead", "herdr", seatTag, herdrNullPID, Dead},
		{"herdr workspace gone since workspace list reads dead", "herdr", seatTag, herdrListErr("workspace_not_found"), Dead},
		{"herdr pane list failing with another code reads unknown", "herdr", seatTag, herdrListErr("pane_not_found"), Unknown},
		{"herdr pane closed since pane list reads dead", "herdr", seatTag, herdrInfoErr("pane_not_found"), Dead},
		{"herdr process-info failing with another code reads unknown", "herdr", seatTag, herdrInfoErr("workspace_not_found"), Unknown},
	}
	for _, r := range rows {
		f := &fake{reply: r.reply}
		d := deps{f.run, func(int) (Ident, error) { return live, nil }, func(string) string { return "" }}
		record := owns(t, "w9")
		if strings.Contains(r.name, "unrecorded") {
			record = filepath.Join(t.TempDir(), "herdr.yaml")
		}
		h := map[string]Host{"tmux": &tmux{d, "", seatSock}, "herdr": &herdr{d, record}}[r.kind]
		if got := h.Alive(r.tag, live); got != r.want {
			t.Errorf("%s: Alive = %v, want %v", r.name, got, r.want)
		}
		gone := r.want == Dead
		if _, err := h.PanePID(r.tag, live); err == nil || errors.Is(err, ErrGone) != gone {
			t.Errorf("%s: PanePID err = %v, want gone %v", r.name, err, gone)
		}
		if err := h.Kill(r.tag, live); (err == nil) != gone || slices.ContainsFunc(f.calls, func(c []string) bool {
			return slices.Contains(c, "close") || slices.Contains(c, "kill-pane")
		}) {
			t.Errorf("%s: Kill err = %v after calls %q, want nil %v and no close", r.name, err, f.calls, gone)
		}
	}
}

// Every call resolves the tag first, then acts on the resolved pane id.
func TestCommands(t *testing.T) {
	sock := "/tmp/tmux-501/default"
	resolveT := []string{"tmux", "-S", seatSock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_seat}"}
	// The husk w9:p5 is listed first under the seat's tag; only w9:p2's process is the seat's.
	resolveH := [][]string{{"herdr", "workspace", "list"}, {"herdr", "pane", "list", "--workspace", "w9"},
		{"herdr", "pane", "process-info", "--pane", "w9:p5"}, {"herdr", "pane", "process-info", "--pane", "w9:p2"}}
	leadReadH := func(id string) [][]string {
		return [][]string{{"herdr", "pane", "list"}, {"herdr", "agent", "get", id}, {"herdr", "pane", "get", id},
			{"herdr", "pane", "read", id, "--source", "visible", "--format", "ansi"}, {"herdr", "pane", "get", id}}
	}
	seat := Ident{PID: 4242}
	tm := func(a ...string) []string { return append([]string{"tmux", "-S", seatSock}, a...) }
	listLead := []string{"tmux", "-S", sock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_lead}"}
	attachCmd := func(want string) func(Host) error {
		return func(h Host) error {
			if got, err := h.AttachCmd(seatTag, seat); err != nil || got != want {
				return fmt.Errorf("AttachCmd = %q, %v; want %q", got, err, want)
			}
			return nil
		}
	}
	rows := []struct {
		kind string
		op   func(Host) error
		want [][]string
	}{
		{"tmux", func(h Host) error { return h.Ring(seatTag, seat) }, [][]string{resolveT,
			tm("send-keys", "-t", "%7", "-l", ": munsu message waiting, run munsu inbox"), tm("send-keys", "-t", "%7", "Enter")}},
		{"herdr", func(h Host) error { return h.Ring(seatTag, seat) }, append(resolveH,
			[]string{"herdr", "pane", "run", "w9:p2", ": munsu message waiting, run munsu inbox"})},
		// A husk whose process herdr cannot read hides no seat pane after it.
		{"herdr", func(h Host) error {
			hd := h.(*herdr)
			run := hd.run
			hd.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if len(a) > 4 && a[2] == "process-info" && a[4] == "w9:p5" {
					return nil, errors.New(`herdr pane: exit status 1: {"error":{"code":"internal","message":"busy"}}`)
				}
				return out, err
			}
			return h.Ring(seatTag, seat)
		}, append(resolveH, []string{"herdr", "pane", "run", "w9:p2", Doorbell})},
		{"tmux", func(h Host) error { _, err := h.Read(seatTag, seat, 3); return err }, [][]string{resolveT,
			tm("display-message", "-p", "-t", "%7", "#{pane_height}", ";", "capture-pane", "-p", "-t", "%7", "-S", "-3")}},
		{"tmux", func(h Host) error { _, err := h.(JoinedReader).ReadJoined(seatTag, seat, 3); return err }, [][]string{resolveT,
			tm("capture-pane", "-p", "-t", "%7", "-S", "-3", "-J")}},
		{"herdr", func(h Host) error { _, err := h.Read(seatTag, seat, 3); return err }, append(resolveH,
			[]string{"herdr", "pane", "read", "w9:p2", "--source", "visible"})},
		{"tmux", func(h Host) error { return h.Notify(seatTag, "50# done") }, [][]string{resolveT,
			tm("display-message", "-t", "%7", "50## done")}},
		{"herdr", func(h Host) error { return h.Notify("lead:w9:p2", "50# done") }, [][]string{{"herdr", "pane", "list"},
			{"herdr", "notification", "show", "munsu", "--body", "50# done"}}},
		{"tmux", func(h Host) error { return h.Attach(seatTag, seat) }, [][]string{resolveT,
			tm("select-window", "-t", "%7"), tm("attach-session", "-t", "%7")}},
		{"herdr", func(h Host) error { return h.Attach(seatTag, seat) }, append(resolveH,
			[]string{"herdr", "tab", "focus", "w9:t3"})},
		{"tmux", attachCmd("tmux -S '/h/my home,1/.munsu/tmux.sock' select-window -t %7 && tmux -S '/h/my home,1/.munsu/tmux.sock' attach-session -t %7"), [][]string{resolveT}},
		{"herdr", attachCmd("herdr tab focus w9:t3"), resolveH},
		{"herdr", func(h Host) error {
			if got, err := h.(HuskLister).Husks(seatTag, seat); err != nil || !slices.Equal(got, []string{"herdr tab focus w9:t5"}) {
				return fmt.Errorf("Husks = %q, %v; want only the husk w9:p5's tab", got, err)
			}
			return nil
		}, resolveH},
		{"tmux", func(h Host) error { _, err := h.PanePID(seatTag, seat); return err }, [][]string{resolveT}},
		{"herdr", func(h Host) error { _, err := h.PanePID(seatTag, seat); return err }, resolveH},
		{"tmux", func(h Host) error { return h.Ring("lead:ab12:"+sock, Ident{}) }, [][]string{
			{"tmux", "-S", sock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_lead}"},
			{"tmux", "-S", sock, "send-keys", "-t", "%7", "-l", Doorbell}, {"tmux", "-S", sock, "send-keys", "-t", "%7", "Enter"}}},
		{"herdr", func(h Host) error { return h.Ring("lead:w9:p2", Ident{}) }, [][]string{
			{"herdr", "pane", "list"}, {"herdr", "pane", "run", "w9:p2", Doorbell}}},
		{"tmux", func(h Host) error {
			if got, err := h.TTY("lead:ab12:" + sock); err != nil || got != "ttys003" {
				return fmt.Errorf("TTY = %q, %v; want ttys003", got, err)
			}
			return nil
		}, [][]string{listLead, {"tmux", "-S", sock, "display-message", "-p", "-t", "%7", "#{pane_tty}"}}},
		{"tmux", func(h Host) error {
			s, err := h.LeadRead("lead:ab12:" + sock)
			if err != nil || !slices.Equal(s.Lines, []string{"\x1b[1m❯\x1b[0m"}) || s.Cursor != 5 || s.Held != "" || !s.Input.Equal(time.Unix(1793414143, 0)) {
				return fmt.Errorf("LeadRead = %+v, %v; want the SGR screen, the cursor's row, not held, the latest client's input", s, err)
			}
			if err := h.LeadRing("lead:ab12:"+sock, s); err != nil {
				return err
			}
			s.guard = strings.Replace(s.guard, "#{==:#{cursor_x},2}", "#{==:#{cursor_x},9}", 1)
			if err := h.LeadRing("lead:ab12:"+sock, s); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("LeadRing on a moved cursor = %v, want ErrHeld", err)
			}
			return nil
		}, [][]string{listLead, {"tmux", "-S", sock, "display-message", "-p", "-t", "%7", "#{pane_in_mode} #{?synchronized_output_flag,1,0} #{cursor_x} #{cursor_y} #{history_size} #{session_activity}", ";", "list-clients", "-t", "%7", "-F", "#{client_activity}",
			";", "display-message", "-p", "-t", "%7", "munsu:screen", ";", "capture-pane", "-p", "-e", "-t", "%7"},
			listLead, {"tmux", "-S", sock, "if-shell", "-F", "-t", "%7", "#{&&:#{==:#{pane_in_mode},0},#{&&:#{==:#{?synchronized_output_flag,1,0},0},#{&&:#{==:#{cursor_x},2},#{&&:#{==:#{cursor_y},5},#{&&:#{==:#{history_size},10},#{==:#{session_activity},1793414140}}}}}}", "send-keys -t %7 -l ': munsu message waiting, run munsu inbox' ; send-keys -t %7 Enter ; display-message -p rang", "display-message -p held"},
			listLead, {"tmux", "-S", sock, "if-shell", "-F", "-t", "%7", "#{&&:#{==:#{pane_in_mode},0},#{&&:#{==:#{?synchronized_output_flag,1,0},0},#{&&:#{==:#{cursor_x},9},#{&&:#{==:#{cursor_y},5},#{&&:#{==:#{history_size},10},#{==:#{session_activity},1793414140}}}}}}", "send-keys -t %7 -l ': munsu message waiting, run munsu inbox' ; send-keys -t %7 Enter ; display-message -p rang", "display-message -p held"}}},
		{"tmux", func(h Host) error {
			if s, err := h.LeadRead("lead:cd34:" + sock); err != nil || s.Held != "the pane is in a tmux mode" {
				return fmt.Errorf("LeadRead of a pane in copy mode = %+v, %v; want it held", s, err)
			}
			return nil
		}, [][]string{listLead, {"tmux", "-S", sock, "display-message", "-p", "-t", "%8", "#{pane_in_mode} #{?synchronized_output_flag,1,0} #{cursor_x} #{cursor_y} #{history_size} #{session_activity}", ";", "list-clients", "-t", "%8", "-F", "#{client_activity}",
			";", "display-message", "-p", "-t", "%8", "munsu:screen", ";", "capture-pane", "-p", "-e", "-t", "%8"}}},
		{"herdr", func(h Host) error {
			if got, err := h.TTY("lead:w9:p2"); err != nil || got != "ttys004" {
				return fmt.Errorf("TTY = %q, %v; want ttys004", got, err)
			}
			return nil
		}, [][]string{{"herdr", "pane", "list"}, {"herdr", "pane", "process-info", "--pane", "w9:p2"}, {"ps", "-o", "tty=", "-p", "4242"}}},
		{"herdr", func(h Host) error {
			s, err := h.LeadRead("lead:w9:p2")
			if err != nil || s.Held != "" || s.Agent != "claude" || !slices.Equal(s.Lines, []string{"a", "b", "c", "d"}) || s.Cursor != -1 {
				return fmt.Errorf("LeadRead = %+v, %v; want an idle claude, the visible lines and no cursor", s, err)
			}
			return h.LeadRing("lead:w9:p2", s)
		}, append(leadReadH("w9:p2"), []string{"herdr", "pane", "list"}, []string{"herdr", "agent", "prompt", "w9:p2", Doorbell})},
		{"herdr", func(h Host) error {
			if s, err := h.LeadRead("lead:w9:p1"); err != nil || s.Held != "herdr reads its agent blocked" {
				return fmt.Errorf("LeadRead of a blocked agent = %+v, %v; want it held", s, err)
			}
			return nil
		}, leadReadH("w9:p1")},
		{"herdr", func(h Host) error {
			if s, err := h.LeadRead("lead:w9:p0"); err != nil || s.Held != "herdr recognizes no agent in it" {
				return fmt.Errorf("LeadRead of an idle pane with no agent = %+v, %v; want it held", s, err)
			}
			return nil
		}, leadReadH("w9:p0")},
		{"herdr", func(h Host) error {
			if s, err := h.LeadRead("lead:w9:p5"); err != nil || s.Held != "a viewer has scrolled it" {
				return fmt.Errorf("LeadRead of a pane scrolled up = %+v, %v; want it held", s, err)
			}
			return nil
		}, leadReadH("w9:p5")},
		// A viewer scrolls during the read, so only the second offset moves; then herdr answers
		// with no offset.
		{"herdr", func(h Host) error {
			hd, gets := h.(*herdr), []string{"", `{"result":{"pane":{"scroll":{"offset_from_bottom":1}}}}`, `{"result":{"pane":{}}}`}
			run := hd.run
			hd.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if len(a) > 2 && a[1] == "pane" && a[2] == "get" {
					if gets[0] != "" {
						out = []byte(gets[0])
					}
					gets = gets[1:]
				}
				return out, err
			}
			if s, err := h.LeadRead("lead:w9:p2"); err != nil || s.Held != "a viewer has scrolled it" {
				return fmt.Errorf("LeadRead of a pane scrolled during the read = %+v, %v; want it held", s, err)
			}
			if s, err := h.LeadRead("lead:w9:p2"); err == nil || !strings.Contains(err.Error(), "no scroll offset") {
				return fmt.Errorf("LeadRead with no scroll offset = %+v, %v; want an error", s, err)
			}
			return nil
		}, append(leadReadH("w9:p2"), leadReadH("w9:p2")[:3]...)},
		{"herdr", func(h Host) error { return h.Report(seatTag, seat, "needs you: trust_gate", "40%") }, append(resolveH,
			[]string{"herdr", "pane", "report-metadata", "w9:p2", "--source", "munsu", "--token", "summary=needs you: trust_gate", "--token", "progress=40%"})},
		{"herdr", func(h Host) error { return h.Report(seatTag, seat, "", "") }, append(resolveH,
			[]string{"herdr", "pane", "report-metadata", "w9:p2", "--source", "munsu", "--clear-token", "summary", "--clear-token", "progress"})},
		{"herdr", func(h Host) error { return h.ReportNeeds("2 need you") }, [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "report-metadata", "w9", "--source", "munsu", "--token", "summary=2 need you"}}},
		{"herdr", func(h Host) error { return h.ReportNeeds("") }, [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "report-metadata", "w9", "--source", "munsu", "--clear-token", "summary"}}},
	}
	for i, r := range rows {
		h, f := fakeHost(t, r.kind, 4242, nil, nil, nil)
		if r.kind == "tmux" && r.want[0][2] == sock {
			f.reply = func(a []string) (string, error) {
				switch {
				case a[3] == "display-message" && a[len(a)-1] == "#{pane_tty}":
					return "/dev/ttys003\n", nil
				case a[3] == "display-message" && a[6] == "%8":
					return "1 0 2 5 10 1793414140\nmunsu:screen\n❯\n", nil
				case a[3] == "display-message":
					return "0 0 2 5 10 1793414140\n1793414100\n1793414143\nmunsu:screen\n\x1b[1m❯\x1b[0m\n\n", nil
				case a[3] == "if-shell" && strings.Contains(a[7], "#{==:#{cursor_x},2}"):
					return "rang\n", nil
				case a[3] == "if-shell":
					return "held\n", nil
				}
				return "%1 0 11 zz\n%7 0 4242 ab12\n%8 0 4243 cd34\n", nil
			}
		}
		if err := r.op(h); err != nil {
			t.Fatalf("row %d %s: %v", i, r.kind, err)
		}
		if !reflect.DeepEqual(f.calls, r.want) {
			t.Errorf("row %d %s calls:\n got %q\nwant %q", i, r.kind, f.calls, r.want)
		}
		var tty []int
		if r.want[len(r.want)-1][3] == "attach-session" {
			tty = []int{len(r.want) - 1}
		}
		if !reflect.DeepEqual(f.tty, tty) {
			t.Errorf("row %d %s: terminal handed over on calls %v, want %v", i, r.kind, f.tty, tty)
		}
	}
}

// TestSidebarOnlyHerdr: tmux has no sidebar, and herdr writes the count only to the workspace
// its record names on this server.
func TestSidebarOnlyHerdr(t *testing.T) {
	for _, r := range []struct {
		name, kind, record string
		want               int
	}{
		{"tmux reports nothing", "tmux", "", 0},
		{"herdr with no record for this server reports nothing", "herdr", "format: munsu-herdr/1\nworkspaces: [{socket: /other, workspace: w9}]\n", 0},
		{"herdr with the server's record reports", "herdr", "format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: w9}]\n", 1},
	} {
		h, f := fakeHost(t, r.kind, 4242, nil, nil, nil)
		if hd, ok := h.(*herdr); ok {
			os.WriteFile(hd.record, []byte(r.record), 0o600)
		}
		err := h.ReportNeeds("1 need you")
		if r.kind == "tmux" {
			err = errors.Join(err, h.Report(seatTag, Ident{}, "x", "1%"))
		}
		n := 0
		for _, c := range f.calls {
			if slices.Contains(c, "report-metadata") && slices.Contains(c, "workspace") {
				n++
			}
		}
		if err != nil || n != r.want || r.kind == "tmux" && len(f.calls) != 0 {
			t.Errorf("%s: err %v calls %q", r.name, err, f.calls)
		}
	}
}

func TestRead(t *testing.T) {
	for _, kind := range []string{"tmux", "herdr"} {
		h, _ := fakeHost(t, kind, 1, nil, nil, nil)
		// herdr reads only its viewport.
		want := map[string][]string{"tmux": {"scrolled", "a", "b", "c", "d"}, "herdr": {"a", "b", "c", "d"}}[kind]
		got, err := h.Read(seatTag, Ident{PID: 1}, 3)
		if err != nil || !reflect.DeepEqual(got.Lines, want) || !reflect.DeepEqual(got.Shown(), []string{"a", "b", "c", "d"}) {
			t.Errorf("%s Read = %q shown %q, %v; want %q without the blank tail, shown without scrollback", kind, got.Lines, got.Shown(), err, want)
		}
	}
	// -J keeps trailing spaces, which ReadJoined trims.
	h, _ := fakeHost(t, "tmux", 1, nil, nil, nil)
	if got, err := h.(JoinedReader).ReadJoined(seatTag, Ident{}, 3); err != nil || !reflect.DeepEqual(got, []string{"scrolled", "a", "b", "c", "d"}) {
		t.Errorf("tmux ReadJoined = %q, %v; want the lines without trailing spaces", got, err)
	}
}

// TestSpawn: the seat server reads the Human's own tmux config (no -f), and each pane sets
// its own remain-on-exit and pipes its output to the transcript before it execs the seat; a
// dead pane already under the tag is closed first, a live one is left alone.
func TestSpawn(t *testing.T) {
	argv := []string{"/opt/my bin/munsu", "exec-seat", "t1", "soldier-1"}
	kept := append([]string{"/bin/sh", "-c", `"$0" -S "$1" set-option -p -t "$TMUX_PANE" remain-on-exit on && "$0" -S "$1" set-option -p -t "$TMUX_PANE" remain-on-exit-format "" && "$0" -S "$1" pipe-pane -t "$TMUX_PANE" "$2" && shift 2 && exec "$@"`,
		"/opt/tmux bin/tmux", seatSock, `exec /usr/bin/head -c 67108864 >> '/h/it'\''s ##1/transcript'`}, argv...)
	tm := func(a ...string) []string { return append([]string{"tmux", "-S", seatSock}, a...) }
	resolveT := tm("list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_seat}")
	newWindow := tm(append([]string{"new-window", "-t", "munsu:", "-d", "-P", "-F", "#{pane_id} #{pane_pid}", "-c", "/w", "--"}, kept...)...)
	newSession := tm(append([]string{"new-session", "-s", "munsu", "-d", "-P", "-F", "#{pane_id} #{pane_pid}", "-c", "/w", "--"}, kept...)...)
	tagIt := tm("set-option", "-p", "-t", "%5", "@munsu_seat", seatTag)
	for _, r := range []struct {
		name  string
		list  string
		fails map[int]string // call index -> tmux error
		want  [][]string
	}{
		{"session exists", "", nil, [][]string{resolveT, newWindow, tagIt}},
		{"no server", "", map[int]string{0: "no server running on " + seatSock, 1: "no server running on " + seatSock},
			[][]string{resolveT, newWindow, newSession, tagIt}},
		{"another process created the session first", "", map[int]string{1: "can't find session: munsu", 2: "duplicate session: munsu"},
			[][]string{resolveT, newWindow, newSession, newWindow, tagIt}},
		{"a dead pane under the tag is closed first", "%3 1  " + seatTag + "\n", nil, [][]string{resolveT, tm("kill-pane", "-t", "%3"), newWindow, tagIt}},
		{"a live pane under the tag is left alone", "%3 0 77 " + seatTag + "\n", nil, [][]string{resolveT, newWindow, tagIt}},
	} {
		f := &fake{}
		f.reply = func(a []string) (string, error) {
			if msg, ok := r.fails[len(f.calls)-1]; ok {
				return "", errors.New(msg)
			}
			if a[3] == "list-panes" {
				return r.list, nil
			}
			return "%5 88\n", nil
		}
		if pid, err := (&tmux{deps{run: f.run}, "/opt/tmux bin/tmux", seatSock}).Spawn(seatTag, "/w", "/h/it's #1/transcript", argv); err != nil || pid != 88 {
			t.Fatalf("tmux %s: pid %d, %v", r.name, pid, err)
		}
		if !reflect.DeepEqual(f.calls, r.want) {
			t.Errorf("tmux %s calls:\n got %q\nwant %q", r.name, f.calls, r.want)
		}
	}
}

// TestTranscriptPipe runs the pane script with a stand-in tmux that fails a call not naming the
// seat socket and whose pipe-pane feeds the command the seat's output: the quoted transcript
// path takes it, and the seat still execs.
func TestTranscriptPipe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a $HOME")
	fake := filepath.Join(t.TempDir(), "tmux")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(fake, []byte("#!/bin/sh\n[ \"$1\" = -S ] && [ \"$2\" = '"+seatSock+"' ] || exit 1\n[ \"$3\" = pipe-pane ] && printf 'seat output\\n' | /bin/sh -c \"$6\"\nexit 0\n"), 0o700)
	p := filepath.Join(dir, "transcript")
	out, err := exec.Command("/bin/sh", "-c", keep, fake, seatSock, pipeTo(p), "echo", "seat ran").CombinedOutput()
	if got, _ := os.ReadFile(p); err != nil || string(out) != "seat ran\n" || string(got) != "seat output\n" {
		t.Fatalf("err %v, out %q, transcript %q", err, out, got)
	}
}

// TestHerdrWorkspaceOwner: seats go only into the workspace munsu's record names. A workspace
// labelled munsu without that record is never used, and a record that does not parse refuses.
func TestHerdrWorkspaceOwner(t *testing.T) {
	argv := []string{"/opt/my bin/munsu", "exec-seat", "t1", "soldier-1"}
	list := [][]string{{"herdr", "workspace", "list"}}
	create := [][]string{{"herdr", "workspace", "create", "--label", "munsu", "--cwd", "/w", "--no-focus"}, {"herdr", "tab", "rename", "w5:t1", seatTag}}
	tab := [][]string{{"herdr", "tab", "create", "--workspace", "w9", "--cwd", "/w", "--label", seatTag, "--no-focus"}}
	other := "format: munsu-herdr/1\nworkspaces: [{socket: /other.sock, workspace: w9}]\n"
	for _, r := range []struct {
		name, record, refusal string
		calls                 [][]string
		pane, owned           string
		// tabCode fails the tab create with that herdr error code.
		tabCode string
	}{
		{"the recorded workspace is used, in a new tab", "format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: w9}]\n", "", append(list, tab...), "w9:p4", "w9", ""},
		{"another server's workspace is not used, and its entry is kept", other, "", create, "w5:p1", "w5", ""},
		{"a record that cannot be written closes the new workspace", "", "permission denied", nil, "", "", ""},
		{"a munsu-labelled workspace without a record is not used", "", "", create, "w5:p1", "w5", ""},
		{"a recorded workspace closed since workspace list is replaced", "format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: w9}]\n", "",
			slices.Concat(list, tab, create), "w5:p1", "w5", "workspace_not_found"},
		{"a recorded workspace whose tab create fails otherwise refuses", "format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: w9}]\n", "server_error",
			slices.Concat(list, tab), "", "", "server_error"},
		{"a recorded workspace the server lost is replaced", "format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: w7}]\n", "", append(list, create...), "w5:p1", "w5", ""},
		{"an unreadable record refuses", "\x00{", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"a record in another format refuses", "format: other\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"a record entry without a workspace refuses", "format: munsu-herdr/1\nworkspaces: [{socket: \"\"}]\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"a record without the format refuses", "workspaces: [{socket: \"\", workspace: w9}]\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"a record naming one socket twice refuses", "format: munsu-herdr/1\nworkspaces: [{socket: \"\", workspace: w9}, {socket: \"\", workspace: w5}]\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"a record that is a symlink refuses", "symlink", "does not say which herdr workspace is munsu's", nil, "", "", ""},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir := t.TempDir()
			record := filepath.Join(dir, "herdr.yaml")
			switch r.record {
			case "":
			case "symlink":
				os.WriteFile(filepath.Join(dir, "real.yaml"), []byte("format: munsu-herdr/1\nworkspaces: []\n"), 0o600)
				os.Symlink(filepath.Join(dir, "real.yaml"), record)
			default:
				os.WriteFile(record, []byte(r.record), 0o600)
			}
			if r.refusal == "permission denied" {
				os.Chmod(dir, 0o500)
				t.Cleanup(func() { os.Chmod(dir, 0o700) })
			}
			f := &fake{reply: func(a []string) (string, error) {
				switch strings.Join(a[1:3], " ") {
				case "workspace list":
					return `{"result":{"workspaces":[{"workspace_id":"w1","label":"main"},{"workspace_id":"w9","label":"munsu"}]}}`, nil
				case "workspace create":
					return `{"result":{"root_pane":{"pane_id":"w5:p1","workspace_id":"w5","tab_id":"w5:t1"}}}`, nil
				case "pane process-info":
					return `{"result":{"process_info":{"shell_pid":88}}}`, nil
				case "tab create":
					if r.tabCode != "" {
						return "", errors.New(`herdr tab: exit status 1: {"error":{"code":"` + r.tabCode + `","message":"workspace w9 not found"},"id":"cli:tab:create"}`)
					}
					return `{"result":{"root_pane":{"pane_id":"w9:p4","workspace_id":"w9","tab_id":"w9:t4"}}}`, nil
				}
				return `{}`, nil
			}}
			h := &herdr{deps{run: f.run, env: func(string) string { return "" }}, record}
			pid, err := h.Spawn(seatTag, "/w", "/h/transcript", argv)
			if r.refusal == "permission denied" {
				if want := append(slices.Clone(create[:1]), []string{"herdr", "workspace", "close", "w5"}); err == nil || !strings.Contains(err.Error(), r.refusal) || !reflect.DeepEqual(f.calls, want) {
					t.Fatalf("err %v, calls %q", err, f.calls)
				}
				return
			}
			if r.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), r.refusal) || !reflect.DeepEqual(f.calls, r.calls) {
					t.Fatalf("err %v, calls %q", err, f.calls)
				}
				return
			}
			want := append(slices.Clone(r.calls), []string{"herdr", "pane", "rename", r.pane, seatTag},
				[]string{"herdr", "pane", "process-info", "--pane", r.pane}, []string{"herdr", "pane", "run", r.pane, "exec '/opt/my bin/munsu' exec-seat t1 soldier-1"})
			if err != nil || pid != 88 || !reflect.DeepEqual(f.calls, want) {
				t.Fatalf("err %v, pid %d, calls:\n got %q\nwant %q", err, pid, f.calls, want)
			}
			owned := []ownedWorkspace{{"", r.owned}}
			if r.record == other {
				owned = append([]ownedWorkspace{{"/other.sock", "w9"}}, owned...)
			}
			if rec, err := h.owned(); err != nil || !reflect.DeepEqual(rec.Workspaces, owned) {
				t.Fatalf("record %+v, %v; want %+v", rec.Workspaces, err, owned)
			}
		})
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
		tag, err := (&tmux{deps{run: f.run, env: func(k string) string { return inTmux[k] }}, "", ""}).Adopt()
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
	h := &herdr{deps: deps{env: func(k string) string { return map[string]string{"HERDR_PANE_ID": "w1:p4"}[k] }}}
	if tag, err := h.Adopt(); tag != "lead:w1:p4" || err != nil {
		t.Errorf("herdr Adopt = %q, %v", tag, err)
	}
	for _, env := range []map[string]string{{}, {"TMUX_PANE": "%3"}, {"TMUX": sock + ",123,0"}} {
		d := deps{env: func(k string) string { return env[k] }}
		for _, h := range []Host{&tmux{d, "", ""}, &herdr{deps: d}} {
			if _, err := h.Adopt(); !errors.Is(err, ErrNoPane) {
				t.Errorf("%T Adopt with env %v = %v, want ErrNoPane", h, env, err)
			}
		}
	}
}

func fakeBins(t *testing.T, names ...string) string {
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestNewRefusals(t *testing.T) {
	both := fakeBins(t, "tmux", "herdr")
	// The longest socket path sun_path holds, without its NUL.
	limit := map[string]int{"darwin": 103, "linux": 107}[runtime.GOOS]
	home := func(sock int) string { return "/" + strings.Repeat("h", sock-len("//tmux.sock")) }
	rows := []struct {
		name, host, path, home, refusal string
		want                            Host
	}{
		{"missing binary blocks", "tmux", fakeBins(t, "herdr"), "/h", "pane host tmux is not installed; install it", nil},
		{"installed tmux allows", "tmux", both, "/h", "", &tmux{}},
		{"missing herdr blocks", "herdr", fakeBins(t, "tmux"), "/h", "pane host herdr is not installed; install it", nil},
		{"installed herdr allows", "herdr", both, "/h", "", &herdr{}},
		{"unknown host blocks", "zellij", both, "/h", `unknown pane host "zellij"; use tmux or herdr`, nil},
		{"binary found only through a relative PATH entry blocks with its reason", "tmux", ".", "/h",
			`pane host tmux: exec: "tmux": cannot run executable found relative to current directory`, nil},
		{"home whose tmux socket is one byte over the limit blocks", "tmux", both, home(limit + 1), "home path too long for a tmux socket; use a shorter home", nil},
		{"home whose tmux socket is at the limit allows", "tmux", both, home(limit), "", &tmux{}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			t.Chdir(both)
			t.Setenv("PATH", r.path)
			h, err := New(r.host, r.home)
			if r.refusal == "" && (err != nil || reflect.TypeOf(h) != reflect.TypeOf(r.want)) ||
				r.refusal != "" && (err == nil || err.Error() != r.refusal) {
				t.Fatalf("New(%q) = %T, %v; want %T, %q", r.host, h, err, r.want, r.refusal)
			}
			if tm, ok := h.(*tmux); ok && tm.sock != r.home+"/tmux.sock" {
				t.Fatalf("tmux seat socket %q, want it in home %q", tm.sock, r.home)
			}
			if errors.Is(err, ErrNotInstalled) != strings.HasPrefix(r.name, "missing") {
				t.Fatalf("New(%q) = %v; ErrNotInstalled only for a missing binary", r.host, err)
			}
		})
	}
}

func TestDetect(t *testing.T) {
	for path, want := range map[string]string{fakeBins(t, "tmux", "herdr"): "herdr", fakeBins(t, "tmux"): "tmux"} {
		t.Setenv("PATH", path)
		if got := Detect(); got != want {
			t.Errorf("Detect = %q, want %q", got, want)
		}
	}
}

func TestParsePS(t *testing.T) {
	id, err := parsePS(7, []byte("Mon Oct  5 09:01:02 2026     /usr/local/bin/node /x/bin/pi --flag\n"))
	want := Ident{7, time.Date(2026, 10, 5, 9, 1, 2, 0, time.Local), "/usr/local/bin/node /x/bin/pi --flag"}
	if err != nil || !id.Start.Equal(want.Start) || id.Program != want.Program {
		t.Fatalf("parsePS = %+v, %v", id, err)
	}
	for _, bad := range []string{"garbage\n", "Mon Oct 45 09:01:02 2026 /bin/pi\n"} {
		if _, err := parsePS(7, []byte(bad)); err == nil || !strings.Contains(err.Error(), "read process table") {
			t.Errorf("parsePS(%q) = %v, want a process-table error", bad, err)
		}
	}
	// ps -o tty=,pgid=,tpgid=: in the foreground only while the terminal's group is the process's.
	for _, r := range []struct {
		out  string
		want Term
		bad  bool
	}{
		{"ttys003   4040  4040\n", Term{"ttys003", true}, false},
		{"ttys003   4040  4077\n", Term{"ttys003", false}, false},
		{"??        4040     0\n", Term{"", false}, false},
		{"ttys003 4040\n", Term{}, true},
	} {
		got, err := parseTerm([]byte(r.out))
		if got != r.want || (err != nil) != r.bad {
			t.Errorf("parseTerm(%q) = %+v, %v; want %+v, error %v", r.out, got, err, r.want, r.bad)
		}
	}
	if got, err := TermOf(os.Getpid()); err != nil || got.TTY == "" && got.Foreground {
		t.Errorf("TermOf(self) = %+v, %v", got, err)
	}
}

func TestProbe(t *testing.T) {
	id, err := Probe(os.Getpid())
	if err != nil || !SameProgram(id.Program, os.Args[0]) || time.Since(id.Start) > time.Hour {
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

// Only a silent exit 1 from ps means no such process; any other failure reads as unknown.
func TestProbePSFailures(t *testing.T) {
	rows := []struct {
		name, script string
		gone         bool
	}{
		{"silent exit 1 is no such process", "exit 1", true},
		{"exit 1 with stderr is a table error", "echo 'ps: proc table unavailable' >&2; exit 1", false},
		{"exit 2 is a table error", "exit 2", false},
		{"killed by a signal is a table error", "kill -9 $$", false},
		{"ps not installed is a table error", "", false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			dir := t.TempDir()
			if r.script != "" {
				if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\n"+r.script+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			_, err := Probe(4242)
			if errors.Is(err, ErrNoProcess) != r.gone || err == nil {
				t.Fatalf("Probe = %v, want no-such-process %v", err, r.gone)
			}
			if !r.gone && !strings.Contains(err.Error(), "read process table") || r.script == "" && !errors.Is(err, exec.ErrNotFound) {
				t.Fatalf("Probe = %v, want a process-table error", err)
			}
		})
	}
}

// A host call that does not answer within callWait is a failed call naming the host, the
// command and the bound, even when the hung host leaves a child holding its output.
func TestCallWait(t *testing.T) {
	for _, r := range []struct{ name, script, out, err string }{
		{"hung host", "sleep 30", "", "herdr pane read p1 did not answer within 2s"},
		{"host that answers", "echo screen", "screen\n", ""},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte("#!/bin/sh\n"+r.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			start := time.Now()
			out, err := execRun(2*time.Second)(false, "herdr", "pane", "read", "p1")
			if string(out) != r.out || fmt.Sprint(err) != map[bool]string{true: "<nil>", false: r.err}[r.err == ""] || time.Since(start) > 10*time.Second {
				t.Fatalf("execRun = %q, %v after %s", out, err, time.Since(start))
			}
		})
	}
}

// TestAncestry: the walk follows ppid from the parent up, nearest first, and stops at a pid the
// table lacks or one it has seen.
func TestAncestry(t *testing.T) {
	table := []byte("  1     0 ??       /sbin/launchd\n 40     1 ttys003  /Users/u/.local/bin/claude --resume x\n 41    40 ??       /bin/zsh -c munsu start\n 50    50 pts/2    loop\nbad line\n")
	for _, c := range []struct {
		pid  int
		want []Ancestor
	}{
		{41, []Ancestor{{41, "", "/bin/zsh -c munsu start"}, {40, "ttys003", "/Users/u/.local/bin/claude --resume x"}, {1, "", "/sbin/launchd"}}},
		{50, []Ancestor{{50, "pts/2", "loop"}}},
		{99, nil},
	} {
		if got := ancestry(c.pid, table); !slices.Equal(got, c.want) {
			t.Errorf("ancestry(%d) = %+v, want %+v", c.pid, got, c.want)
		}
	}
	if cmds, err := Ancestry(); err != nil || len(cmds) == 0 {
		t.Fatalf("Ancestry() = %+v, %v", cmds, err)
	}
}

// TestAttachNeedsTerminal: tmux's attach-session takes the caller's terminal; herdr's tab focus
// does not.
func TestAttachNeedsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name string
		host Host
		want bool
	}{
		{"tmux", &tmux{}, true},
		{"herdr", &herdr{}, false},
	} {
		if _, got := tc.host.(TerminalAttacher); got != tc.want {
			t.Errorf("%s: needs a terminal %v, want %v", tc.name, got, tc.want)
		}
	}
}
