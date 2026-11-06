package pane

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/desktop"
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

// rexSrv is the REX_SERVER the rex fakes run with.
const rexSrv = "unix:///h/rex.sock"

// owns writes host kind's record that makes place munsu's on the server the fakes use: herdr's
// default server, or rexSrv.
func owns(t *testing.T, kind, place string) record {
	p := filepath.Join(t.TempDir(), kind+".yaml")
	server := map[string]string{"rex": rexSrv}[kind]
	if err := os.WriteFile(p, []byte("format: munsu-"+kind+"/1\nowned: [{server: \""+server+"\", place: "+place+"}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]func(string) record{"herdr": herdrRecord, "rex": rexRecord}[kind](p)
}

// rexScreen is the vt read of a 6-row rex screen below one scrolled line, as fakeHost's tmux
// draws it, with styles, a hyperlink and trailing spaces.
const rexScreen = "\x1b]8;;http://x\x1b\\scrolled\x1b]8;;\x1b\\\r\n\x1b[0m\x1b[38;5;1ma\x1b[0m\r\nb  \r\nc \r\nd\r\n\r\n"

// rexOutput is the rex fakes' output by blob id: 1 the vt read, 2 the text read.
var rexOutput = map[int]string{1: rexScreen, 2: "scrolled\na\nb\nc\nd"}

func rexArgs(a ...string) []string {
	return append([]string{"rex", "-S", rexSrv, "--autostart=false"}, a...)
}

// rexCall is a block call in the session s9 the rex fakes record.
func rexCall(block, method string, args ...string) []string {
	return rexArgs(append([]string{"block", "call", "-s", "s9", "-b", block, method}, args...)...)
}

// fakeHost answers the read-only calls of each host: the seat pane has pid panePID, or on tmux
// and rex is a dead kept pane when panePID is negative, and listErr fails the pane listing as a
// host error would. Each host also lists an untagged pane.
func fakeHost(t *testing.T, kind string, panePID int, listErr error, env map[string]string, probe func(int) (Ident, error)) (Host, *fake) {
	f := &fake{}
	d := deps{f.run, probe, func(k string) string { return env[k] }, func() time.Time { return start }}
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
	if kind == "rex" {
		f.reply = func(a []string) (string, error) {
			if a[0] != "rex" {
				return "", nil
			}
			switch strings.Join(a[4:6], " ") {
			case "block ls":
				// b5 is a block under the seat's tag whose process is not the seat's: any client
				// can relabel a block. Listed first, it is never the seat's.
				return `{"blocks":[{"block_id":"b0","label":"shell","window_id":"w0"},{"block_id":"b1","label":"x","window_id":"w1"},{"block_id":"b5","label":"` + seatTag + `","window_id":"w5"},{"block_id":"b2","label":"` + seatTag + `","window_id":"w2"}]}`, listErr
			case "block inspect":
				return `{"session_id":"s1","block":{"block_id":"` + a[6] + `","window_id":"w1"}}`, nil
			case "block call":
				switch a[10] {
				case "process":
					switch {
					case a[9] == "b5":
						return `{"last_exit":null,"child":{"pid":777}}`, nil
					case panePID < 0:
						return `{"last_exit":{"exit_code":1},"home":"/h"}`, nil
					}
					return fmt.Sprintf(`{"last_exit":null,"child":{"pid":%d,"name":"x"}}`, panePID), nil
				case "size":
					return `{"columns":80,"rows":6}`, nil
				// format answers the size probe with id 1 for vt and 2 for text; blob_read gives
				// that output from its offset.
				case "format":
					id := map[bool]int{true: 1, false: 2}[strings.Contains(a[11], `"vt"`)]
					return fmt.Sprintf(`{"content":"","id":%d,"total":%d}`, id, len(rexOutput[id])), nil
				case "blob_read":
					var q struct{ ID, Offset int }
					json.Unmarshal([]byte(a[11]), &q)
					b, _ := json.Marshal(map[string]any{"id": q.ID, "data": rexOutput[q.ID][min(q.Offset, len(rexOutput[q.ID])):], "total": len(rexOutput[q.ID]), "eof": true})
					return string(b), nil
				}
			}
			return `{}`, nil
		}
		return &rex{d, owns(t, "rex", "s9"), rexSrv}, f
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
			// Each lead pane's agent: p0 none, p6 one herdr no longer has, p9 a pane gone; p5 is
			// scrolled up.
			agent, status := `"claude"`, map[string]string{"w9:p1": "working", "w9:p3": "done", "w9:p4": "blocked"}[a[3]]
			switch a[3] {
			case "w9:p0":
				agent = "null"
			case "w9:p6":
				return "", errors.New(`herdr agent: exit status 1: {"error":{"code":"agent_not_found","message":"no agent"}}`)
			case "w9:p9":
				return "", errors.New(`herdr agent: exit status 1: {"error":{"code":"pane_not_found","message":"no pane"}}`)
			}
			return `{"result":{"type":"agent_info","agent":{"agent":` + agent + `,"agent_status":"` + cmp.Or(status, "idle") + `","pane_id":"` + a[3] + `"}}}`, nil
		case "agent prompt":
			if a[3] == "w9:p3" {
				return "", errors.New(`herdr agent: exit status 1: {"error":{"code":"agent_blocked","message":"blocked"}}`)
			}
		}
		return `{"id":"1","result":{}}`, nil
	}
	return &herdr{d, owns(t, "herdr", "w9")}, f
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
		{"matching ident kills", seatTag, 4242, nil, is(Ident{PID: 4242, Start: start, Program: "claude --resume x"}, nil), Alive, "", "", false},
		{"interpreter-run program matches", seatTag, 4242, nil, is(Ident{PID: 4242, Start: start, Program: "node /usr/local/bin/claude"}, nil), Alive, "", "", false},
		{"start time mismatch never signals", seatTag, 4242, nil, is(Ident{PID: 4242, Start: start.Add(time.Second), Program: "claude"}, nil), Dead, ErrMismatch.Error(), "", false},
		{"program mismatch never signals", seatTag, 4242, nil, is(Ident{PID: 4242, Start: start, Program: "vim notes.txt"}, nil), Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", true},
		{"a script an interpreter runs is the program", seatTag, 4242, nil, is(Ident{PID: 4242, Start: start, Program: "/bin/sh /opt/bin/fake --x"}, nil), Dead, ErrMismatch.Error(), "pid 4242 now runs fake, not claude", true},
		{"another program in another pane never signals", seatTag, 999, nil, is(Ident{PID: 4242, Start: start, Program: "vim notes.txt"}, nil), Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", false},
		{"pane pid differs never signals", seatTag, 999, nil, is(Ident{PID: 4242, Start: start, Program: "claude"}, nil), Dead, ErrMismatch.Error(), "", false},
		{"process gone never signals", seatTag, 4242, nil, is(Ident{}, ErrNoProcess), Dead, ErrMismatch.Error(), "", false},
		{"dead kept pane reads dead and closes without a probe", seatTag, -1, nil, is(Ident{}, errors.New("ps failed")), Dead, "", "", false},
		{"process table error reads unknown", seatTag, 4242, nil, is(Ident{}, errors.New("ps failed")), Unknown, "cannot read the seat process", "", false},
		{"host error reads unknown", seatTag, 4242, errors.New("error connecting to " + seatSock + " (Permission denied)"), is(Ident{PID: 4242, Start: start, Program: "claude"}, nil), Unknown, "Permission denied", "", false},
		{"pane gone reads dead", "t1/gone", 4242, nil, is(Ident{PID: 4242, Start: start, Program: "claude"}, nil), Dead, "-", "", false},
		{"empty tag matches no untagged pane", "", 4242, nil, is(Ident{PID: 4242, Start: start, Program: "claude"}, nil), Unknown, errBadTag.Error(), "", false},
		{"empty lead tag matches no untagged pane", "lead:", 4242, nil, is(Ident{PID: 4242, Start: start, Program: "claude"}, nil), Unknown, errBadTag.Error(), "", false},
	}
	for _, kind := range []string{"tmux", "herdr", "rex"} {
		closeCmd := map[string][]string{"tmux": {"tmux", "-S", seatSock, "kill-pane", "-t", "%7"}, "herdr": {"herdr", "pane", "close", "w9:p2"},
			"rex": rexArgs("block", "close", "-s", "s9", "b2")}[kind]
		for _, r := range rows {
			if r.panePID < 0 && kind == "herdr" {
				continue // herdr keeps no pane after its process exits
			}
			// A herdr or rex seat's live pane is the one whose process has rec's pid; with none,
			// it has no pane.
			gone, killErr := kind != "tmux" && r.panePID >= 0 && r.panePID != rec.PID, r.killErr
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
	// rexAnswer answers the block list, then the process read of the seat block b2 listed there.
	rexAnswer := func(list, process error) func([]string) (string, error) {
		return func(a []string) (string, error) {
			if a[5] == "ls" {
				return `{"blocks":[{"block_id":"b2","label":"` + seatTag + `"}]}`, list
			}
			return `{"child":{"pid":1}}`, process
		}
	}
	// rexBeside lists a dead block b3, then the seat's block b2 whose process read fails with err.
	rexBeside := func(err error) func([]string) (string, error) {
		return func(a []string) (string, error) {
			switch {
			case a[5] == "ls":
				return `{"blocks":[{"block_id":"b3","label":"` + seatTag + `"},{"block_id":"b2","label":"` + seatTag + `"}]}`, nil
			case a[9] == "b3":
				return `{"last_exit":{"exit_code":0}}`, nil
			}
			return "", err
		}
	}
	rexGone := func(kind, id string) error {
		return errors.New(`rex -S: exit status 3: Error: ` + kind + ` target "` + id + `" not found`)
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
		{"rex seat in an unrecorded munsu-labelled session reads dead", "rex", seatTag, rexAnswer(nil, nil), Dead},
		{"rex session gone reads dead", "rex", seatTag, rexAnswer(rexGone("session", "s9"), nil), Dead},
		{"rex block list failing otherwise reads unknown", "rex", seatTag, rexAnswer(errors.New("rex -S: exit status 1: Error: dial unix /h/rex.sock: connect: connection refused"), nil), Unknown},
		{"rex block closed since the block list reads dead", "rex", seatTag, rexAnswer(nil, rexGone("block", "b2")), Dead},
		{"rex process read failing otherwise reads unknown", "rex", seatTag, rexAnswer(nil, errors.New("rex -S: exit status 1: Error: internal: busy")), Unknown},
		{"rex dead block beside one whose process read fails reads unknown", "rex", seatTag, rexBeside(errors.New("rex -S: exit status 1: Error: internal: busy")), Unknown},
	}
	for _, r := range rows {
		f := &fake{reply: r.reply}
		d := deps{f.run, func(int) (Ident, error) { return live, nil }, func(string) string { return "" }, func() time.Time { return start }}
		herdrRec, rexRec := owns(t, "herdr", "w9"), owns(t, "rex", "s9")
		if strings.Contains(r.name, "unrecorded") {
			herdrRec.path, rexRec.path = filepath.Join(t.TempDir(), "herdr.yaml"), filepath.Join(t.TempDir(), "rex.yaml")
		}
		h := map[string]Host{"tmux": &tmux{d, "", seatSock}, "herdr": &herdr{d, herdrRec}, "rex": &rex{d, rexRec, rexSrv}}[r.kind]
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
	agentGet := func(ids ...string) [][]string {
		var c [][]string
		for _, id := range ids {
			c = append(c, []string{"herdr", "agent", "get", id})
		}
		return c
	}
	leadReadH := func(id string) [][]string {
		return append(agentGet(id), []string{"herdr", "pane", "get", id}, []string{"herdr", "pane", "read", id, "--source", "visible", "--format", "ansi"},
			[]string{"herdr", "pane", "get", id})
	}
	// The block b5 is listed first under the seat's tag; only b2's process is the seat's.
	resolveR := [][]string{rexArgs("block", "ls", "-s", "s9", "--json"), rexCall("b5", "process"), rexCall("b2", "process")}
	// notify-send stands in for the desktop notifier off darwin.
	t.Setenv("PATH", fakeBins(t, "notify-send")+":"+os.Getenv("PATH"))
	notice, err := desktop.Argv("munsu", "50# done", false)
	if err != nil {
		t.Fatal(err)
	}
	blob := func(id, off int) []string {
		return rexCall("b2", "blob_read", fmt.Sprintf(`{"id":%d,"max_bytes":983040,"offset":%d}`, id, off))
	}
	seat := Ident{PID: 4242}
	tm := func(a ...string) []string { return append([]string{"tmux", "-S", seatSock}, a...) }
	clients := []string{"list-clients", "-F", "#{client_readonly} #{client_activity} #{pane_id}"}
	// ring is one of Ring's two tmux calls into %7: the paste, or in a dead pane only the buffer's
	// delete and the token.
	ring := func(text string) []string {
		return []string{"set-buffer", "-b", "munsu-ring-%7", text, ";", "if-shell", "-F", "-t", "%7", "#{pane_dead}",
			"delete-buffer -b munsu-ring-%7 ; display-message -p munsu-ring-dead", "paste-buffer -d -b munsu-ring-%7 -t %7"}
	}
	// cut is where a read of a 1000000-byte output takes its last reply's worth from.
	const cut = 1000000 - rexReply
	// long is that output: y, then at cut-1 the bytes at, x, then sep and screen at the end.
	long := func(at, sep, screen string) string {
		head, end := strings.Repeat("y", cut-1)+at, sep+screen
		return head + strings.Repeat("x", 1000000-len(head)-len(end)) + end
	}
	// serve answers format and blob_read as Rex does for output: each stray byte of a character
	// a read starts inside comes back as U+FFFD, and a part, at most 600000 bytes, ends on a
	// character boundary. short ends the first part with eof.
	serve := func(h Host, output string, short bool) {
		r := h.(*rex)
		run := r.run
		r.run = func(tty bool, a ...string) ([]byte, error) {
			out, err := run(tty, a...)
			switch {
			case slices.Contains(a, "format"):
				return []byte(`{"content":"","id":7,"total":1000000}`), nil
			case slices.Contains(a, "blob_read"):
				var q struct {
					Offset int
					Max    int `json:"max_bytes"`
				}
				json.Unmarshal([]byte(a[len(a)-1]), &q)
				d, data := output[q.Offset:], ""
				for len(d) > 0 && !utf8.RuneStart(d[0]) {
					d, data = d[1:], data+"�"
				}
				n := min(len(d), q.Max, 600000)
				for n < len(d) && !utf8.RuneStart(d[n]) {
					n--
				}
				return json.Marshal(map[string]any{"id": 7, "data": data + d[:n], "total": 1000000, "eof": n == len(d) || short && q.Max == rexReply})
			}
			return out, err
		}
	}
	// tailed is a long read's calls after its size probe: a probe at the cut and at each of the
	// steps it moves on, then parts from where it stopped.
	tailed := func(steps, parts int) [][]string {
		var c [][]string
		for i := range steps + 1 {
			c = append(c, rexCall("b2", "blob_read", fmt.Sprintf(`{"id":7,"max_bytes":16,"offset":%d}`, cut+i)))
		}
		for i := range parts {
			c = append(c, blob(7, cut+steps+600000*i))
		}
		return c
	}
	vtProbe := [][]string{rexCall("b2", "size"), rexCall("b2", "format", `{"format":"vt","max_bytes":1}`)}
	// readLong reads output with the cut 1 byte into at, and wants the screen, or else a failure
	// naming refusal.
	readLong := func(at string, short bool, refusal string) func(Host) error {
		return func(h Host) error {
			serve(h, long(at, "\r\n", rexScreen), short)
			s, err := h.Read(seatTag, seat, 3)
			if refusal != "" {
				if err == nil || !strings.Contains(err.Error(), refusal) {
					return fmt.Errorf("Read = %q, %v; want %q", s.Lines, err, refusal)
				}
				return nil
			}
			if err != nil || !slices.Equal(s.Lines, []string{"scrolled", "a", "b", "c", "d"}) || s.Visible != 4 {
				return fmt.Errorf("Read = %q visible %d, %v; want the tail without its cut line", s.Lines, s.Visible, err)
			}
			return nil
		}
	}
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
		// A key a writable client on the seat's pane pressed under 3s ago holds the ring; one 3s old
		// or stamped ahead of the clock, a read-only client's, and one on another pane ring.
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			run, now := tx.run, start.Unix()
			keys := fmt.Sprintf("1 %d %%7\n0 %d %%7\n0 %d %%7\n0 %d %%0\n", now, now-3, now+1, now)
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if a[3] == "list-clients" {
					return []byte(keys), nil
				}
				return out, err
			}
			if err := h.Ring(seatTag, seat); err != nil {
				return err
			}
			keys = fmt.Sprintf("0 %d %%7\n", now-2)
			if err := h.Ring(seatTag, seat); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("Ring after a key 2s ago = %v, want ErrHeld", err)
			}
			return nil
		}, [][]string{resolveT, tm(clients...), tm(ring(": munsu message waiting, run munsu inbox")...), tm(ring("\n")...),
			resolveT, tm(clients...)}},
		// A pane dead at the listing gets no tmux call; one that tmux finds dead in the ring's own call
		// gets no paste and no Enter.
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			run, listed := tx.run, false
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				switch {
				case a[3] == "list-panes" && !listed:
					listed = true
					return []byte("%7 1  " + seatTag + "\n"), nil
				case a[3] == "set-buffer":
					return []byte("munsu-ring-dead\n"), nil
				}
				return out, err
			}
			for range 2 {
				if err := h.Ring(seatTag, seat); !errors.Is(err, ErrNoProcess) {
					return fmt.Errorf("Ring into a dead pane = %v, want ErrNoProcess", err)
				}
			}
			return nil
		}, [][]string{resolveT, resolveT, tm(clients...), tm(ring(Doorbell)...)}},
		{"herdr", func(h Host) error { return h.Ring(seatTag, seat) }, append(resolveH,
			[]string{"herdr", "pane", "run", "w9:p2", ": munsu message waiting, run munsu inbox"})},
		{"rex", func(h Host) error { return h.Ring(seatTag, seat) }, append(resolveR,
			rexCall("b2", "write", `{"data":": munsu message waiting, run munsu inbox"}`), rexArgs("send-key", "-s", "s9", "-b", "b2", "enter"))},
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
		{"rex", func(h Host) error { _, err := h.Read(seatTag, seat, 3); return err }, append(resolveR,
			rexCall("b2", "size"), rexCall("b2", "format", `{"format":"vt","max_bytes":1}`), blob(1, 0), rexCall("b2", "size"))},
		{"rex", func(h Host) error { _, err := h.(JoinedReader).ReadJoined(seatTag, seat, 3); return err }, append(resolveR,
			rexCall("b2", "size"), rexCall("b2", "format", `{"format":"text","max_bytes":1,"trim":true,"unwrap":true}`), blob(2, 0))},
		// Output over one reply is read from its last reply's worth, in two parts, without the
		// line the cut split. The cut moves on to a character boundary: past the 2 stray bytes of
		// a 3-byte character, a real U+FFFD, or the 3 stray bytes of a 4-byte one and a real U+FFFD.
		{"rex", readLong("─", false, ""), slices.Concat(resolveR, vtProbe, tailed(2, 2), [][]string{rexCall("b2", "size")})},
		{"rex", readLong("😀�", false, ""), slices.Concat(resolveR, vtProbe, tailed(6, 2), [][]string{rexCall("b2", "size")})},
		{"rex", func(h Host) error {
			serve(h, long("y�", "\n", rexOutput[2]), false)
			if l, err := h.(JoinedReader).ReadJoined(seatTag, seat, 3); err != nil || !slices.Equal(l, []string{"scrolled", "a", "b", "c", "d"}) {
				return fmt.Errorf("ReadJoined = %q, %v; want the tail without its cut line", l, err)
			}
			return nil
		}, slices.Concat(resolveR, [][]string{rexCall("b2", "size"), rexCall("b2", "format", `{"format":"text","max_bytes":1,"trim":true,"unwrap":true}`)}, tailed(3, 2))},
		// No boundary within rexSteps bytes of the cut, or a tail that ends short of the output's
		// total, fails the read.
		{"rex", readLong("y���", false, "no character starts within 8 bytes"), slices.Concat(resolveR, vtProbe, tailed(8, 0))},
		{"rex", readLong("─", true, "not its 1000000"), slices.Concat(resolveR, vtProbe, tailed(2, 1))},
		{"tmux", func(h Host) error { return h.Notify(seatTag, "50# done") }, [][]string{resolveT,
			tm("display-message", "-t", "%7", "50## done")}},
		{"herdr", func(h Host) error { return h.Notify("lead:w9:p2", "50# done") }, [][]string{{"herdr", "pane", "list"},
			{"herdr", "notification", "show", "munsu", "--body", "50# done"}}},
		// A rex lead's Notify is a desktop notification: nothing is written or keyed to its block.
		{"rex", func(h Host) error { return h.Notify("lead:b7", "50# done") }, [][]string{rexArgs("block", "inspect", "b7", "--json"), notice}},
		{"tmux", func(h Host) error { return h.Attach(seatTag, seat) }, [][]string{resolveT,
			tm("select-window", "-t", "%7"), tm("attach-session", "-t", "%7")}},
		{"herdr", func(h Host) error { return h.Attach(seatTag, seat) }, append(resolveH,
			[]string{"herdr", "tab", "focus", "w9:t3"})},
		{"rex", func(h Host) error { return h.Attach(seatTag, seat) }, append(resolveR,
			rexArgs("focus", "-s", "s9", "b2"), rexArgs("do", "session.select", "session_id=s9", "window_id=w2"))},
		{"rex", attachCmd("rex -S unix:///h/rex.sock --autostart=false focus -s s9 b2 && rex -S unix:///h/rex.sock --autostart=false do session.select session_id=s9 window_id=w2"), resolveR},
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
		{"rex", func(h Host) error { _, err := h.PanePID(seatTag, seat); return err }, resolveR},
		{"tmux", func(h Host) error { return h.Ring("lead:ab12:"+sock, Ident{}) }, [][]string{
			{"tmux", "-S", sock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_lead}"},
			append([]string{"tmux", "-S", sock}, clients...), append([]string{"tmux", "-S", sock}, ring(Doorbell)...), append([]string{"tmux", "-S", sock}, ring("\n")...)}},
		{"herdr", func(h Host) error { return h.Ring("lead:w9:p2", Ident{}) }, [][]string{
			{"herdr", "pane", "list"}, {"herdr", "pane", "run", "w9:p2", Doorbell}}},
		// herdr reads the screen of a lead whose agent it reads idle or done, unscrolled, and rings
		// it; any other agent state holds before the screen read, and herdr's agent_blocked on the
		// send types nothing.
		{"herdr", func(h Host) error {
			lr := h.(LeadRinger)
			for _, r := range [][2]string{{"w9:p1", "herdr reads its agent working"}, {"w9:p4", "herdr reads its agent blocked"},
				{"w9:p0", "herdr recognizes no agent in it"}, {"w9:p6", "herdr recognizes no agent in it"}} {
				if l, err := lr.LeadRead("lead:" + r[0]); err != nil || l.Held != r[1] {
					return fmt.Errorf("LeadRead %s = %+v, %v; want held %q", r[0], l, err, r[1])
				}
			}
			if l, err := lr.LeadRead("lead:w9:p9"); err == nil || !answered(err, "pane_not_found") {
				return fmt.Errorf("LeadRead of a gone pane = %+v, %v; want herdr's error", l, err)
			}
			idle, err := lr.LeadRead("lead:w9:p2")
			done, derr := lr.LeadRead("lead:w9:p3")
			for _, l := range []Lead{idle, done} {
				if err != nil || derr != nil || l.Held != "" || l.Agent != "claude" || !slices.Equal(l.Lines, []string{"a", "b", "c", "d"}) {
					return fmt.Errorf("LeadRead idle = %+v, %v; done = %+v, %v; want both an unheld claude and the visible lines", idle, err, done, derr)
				}
			}
			if l, err := lr.LeadRead("lead:w9:p5"); err != nil || l.Held != "a viewer has scrolled it" {
				return fmt.Errorf("LeadRead of a pane scrolled up = %+v, %v; want it held", l, err)
			}
			if err := lr.LeadRing("lead:w9:p2", idle); err != nil {
				return err
			}
			if err := lr.LeadRing("lead:w9:p3", done); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("LeadRing on agent_blocked = %v, want ErrHeld", err)
			}
			if err := lr.LeadRing("lead:w9:p3", idle); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("LeadRing of another pane's read = %v, want ErrHeld", err)
			}
			return nil
		}, slices.Concat(agentGet("w9:p1", "w9:p4", "w9:p0", "w9:p6", "w9:p9"), leadReadH("w9:p2"), leadReadH("w9:p3"), leadReadH("w9:p5"),
			[][]string{{"herdr", "agent", "prompt", "w9:p2", Doorbell}, {"herdr", "agent", "prompt", "w9:p3", Doorbell}})},
		// A viewer scrolls during the read, so only the second offset moves; then one scrolled before
		// it returns to the bottom, so only the first does; then herdr answers with no offset.
		{"herdr", func(h Host) error {
			one := `{"result":{"pane":{"scroll":{"offset_from_bottom":1}}}}`
			hd, gets := h.(*herdr), []string{"", one, one, "", `{"result":{"pane":{}}}`}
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
			for _, when := range []string{"during", "before"} {
				if l, err := h.(LeadRinger).LeadRead("lead:w9:p2"); err != nil || l.Held != "a viewer has scrolled it" {
					return fmt.Errorf("LeadRead of a pane scrolled %s the read = %+v, %v; want it held", when, l, err)
				}
			}
			if l, err := h.(LeadRinger).LeadRead("lead:w9:p2"); err == nil || !strings.Contains(err.Error(), "no scroll offset") {
				return fmt.Errorf("LeadRead with no scroll offset = %+v, %v; want an error", l, err)
			}
			return nil
		}, slices.Concat(leadReadH("w9:p2"), leadReadH("w9:p2"), leadReadH("w9:p2")[:2])},
		{"herdr", func(h Host) error { return h.Report(seatTag, seat, "needs you: trust_gate", "40%") }, append(resolveH,
			[]string{"herdr", "pane", "report-metadata", "w9:p2", "--source", "munsu", "--token", "summary=needs you: trust_gate", "--token", "progress=40%"})},
		{"herdr", func(h Host) error { return h.Report(seatTag, seat, "", "") }, append(resolveH,
			[]string{"herdr", "pane", "report-metadata", "w9:p2", "--source", "munsu", "--clear-token", "summary", "--clear-token", "progress"})},
		{"herdr", func(h Host) error { return h.ReportNeeds("2 need you") }, [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "report-metadata", "w9", "--source", "munsu", "--token", "summary=2 need you"}}},
		{"herdr", func(h Host) error { return h.ReportNeeds("") }, [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "report-metadata", "w9", "--source", "munsu", "--clear-token", "summary"}}},
	}
	for _, kind := range []string{"tmux", "rex"} {
		if h, _ := fakeHost(t, kind, 4242, nil, nil, nil); func() bool { _, ok := h.(LeadRinger); return ok }() {
			t.Errorf("%s is a LeadRinger; a %[1]s lead gets Notify alone", kind)
		}
	}
	for i, r := range rows {
		h, f := fakeHost(t, r.kind, 4242, nil, nil, nil)
		if r.kind == "tmux" && r.want[0][2] == sock {
			f.reply = func(a []string) (string, error) { return "%1 0 11 zz\n%7 0 4242 ab12\n", nil }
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

// TestSidebarOnlyHerdr: tmux and rex have no sidebar, and herdr writes the count only to the
// workspace its record names on this server.
func TestSidebarOnlyHerdr(t *testing.T) {
	for _, r := range []struct {
		name, kind, record string
		want               int
	}{
		{"tmux reports nothing", "tmux", "", 0},
		{"rex reports nothing", "rex", "", 0},
		{"herdr with no record for this server reports nothing", "herdr", "format: munsu-herdr/1\nowned: [{server: /other, place: w9}]\n", 0},
		{"herdr with the server's record reports", "herdr", "format: munsu-herdr/1\nowned: [{server: \"\", place: w9}]\n", 1},
	} {
		h, f := fakeHost(t, r.kind, 4242, nil, nil, nil)
		if hd, ok := h.(*herdr); ok {
			os.WriteFile(hd.record.path, []byte(r.record), 0o600)
		}
		err := h.ReportNeeds("1 need you")
		if r.kind != "herdr" {
			err = errors.Join(err, h.Report(seatTag, Ident{}, "x", "1%"))
		}
		n := 0
		for _, c := range f.calls {
			if slices.Contains(c, "report-metadata") && slices.Contains(c, "workspace") {
				n++
			}
		}
		if err != nil || n != r.want || r.kind != "herdr" && len(f.calls) != 0 {
			t.Errorf("%s: err %v calls %q", r.name, err, f.calls)
		}
	}
}

func TestRead(t *testing.T) {
	for _, kind := range []string{"tmux", "herdr", "rex"} {
		h, _ := fakeHost(t, kind, 1, nil, nil, nil)
		// herdr reads only its viewport.
		want := map[string][]string{"tmux": {"scrolled", "a", "b", "c", "d"}, "herdr": {"a", "b", "c", "d"}, "rex": {"scrolled", "a", "b", "c", "d"}}[kind]
		got, err := h.Read(seatTag, Ident{PID: 1}, 3)
		if err != nil || !reflect.DeepEqual(got.Lines, want) || !reflect.DeepEqual(got.Shown(), []string{"a", "b", "c", "d"}) {
			t.Errorf("%s Read = %q shown %q, %v; want %q without the blank tail, shown without scrollback", kind, got.Lines, got.Shown(), err, want)
		}
	}
	// -J keeps trailing spaces, which ReadJoined trims.
	for _, kind := range []string{"tmux", "rex"} {
		h, _ := fakeHost(t, kind, 1, nil, nil, nil)
		if got, err := h.(JoinedReader).ReadJoined(seatTag, Ident{PID: 1}, 3); err != nil || !reflect.DeepEqual(got, []string{"scrolled", "a", "b", "c", "d"}) {
			t.Errorf("%s ReadJoined = %q, %v; want the lines without trailing spaces", kind, got, err)
		}
	}
	// A rex vt row keeps its blank cells as spaces; any escape but SGR, a move right and OSC 8
	// fails the read rather than misplace what follows.
	for in, want := range map[string]string{"\x1b[3Cx\x1b[C y  ": "   x  y", "\x1b[38;2;1;2;3mz\x1b[0m": "z", "": ""} {
		if got, err := plain(in); err != nil || got != want {
			t.Errorf("plain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"\x1b[2Jx", "a\tb", "\x1b]0;title\x07", "a\rb"} {
		if got, err := plain(bad); err == nil {
			t.Errorf("plain(%q) = %q; want an error", bad, got)
		}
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
		err   string // the error Spawn returns, "" for none
	}{
		{"session exists", "", nil, [][]string{resolveT, newWindow, tagIt}, ""},
		{"no server", "", map[int]string{0: "no server running on " + seatSock, 1: "no server running on " + seatSock},
			[][]string{resolveT, newWindow, newSession, tagIt}, ""},
		{"another process created the session first", "", map[int]string{1: "can't find session: munsu", 2: "duplicate session: munsu"},
			[][]string{resolveT, newWindow, newSession, newWindow, tagIt}, ""},
		{"a dead pane under the tag is closed first", "%3 1  " + seatTag + "\n", nil, [][]string{resolveT, tm("kill-pane", "-t", "%3"), newWindow, tagIt}, ""},
		{"a live pane under the tag is left alone", "%3 0 77 " + seatTag + "\n", nil, [][]string{resolveT, newWindow, tagIt}, ""},
		// The new pane already runs the seat; untagged, nothing could find it.
		{"a tag that fails closes the new pane", "", map[int]string{2: "set-option refused"}, [][]string{resolveT, newWindow, tagIt, tm("kill-pane", "-t", "%5")}, "set-option refused"},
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
		pid, err := (&tmux{deps{run: f.run}, "/opt/tmux bin/tmux", seatSock}).Spawn(seatTag, "/w", "/h/it's #1/transcript", argv)
		if r.err == "" && (err != nil || pid != 88) || r.err != "" && (err == nil || !strings.Contains(err.Error(), r.err)) {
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

// TestPaneRecordOwner: seats go only into the place, a herdr workspace or a rex session, that
// munsu's record names for the server. One labelled munsu without that record is never used,
// and a record that does not parse refuses.
func TestPaneRecordOwner(t *testing.T) {
	bin := fakeBins(t, "munsu")
	t.Setenv("PATH", bin)
	list := [][]string{{"herdr", "workspace", "list"}}
	create := [][]string{{"herdr", "workspace", "create", "--label", "munsu", "--cwd", "/w", "--no-focus"}, {"herdr", "tab", "rename", "w5:t1", seatTag}}
	tab := [][]string{{"herdr", "tab", "create", "--workspace", "w9", "--cwd", "/w", "--label", seatTag, "--no-focus"}}
	// A rex block gets the Rex server's PATH, so its bare munsu is resolved in the caller.
	seat := []string{filepath.Join(bin, "munsu"), "exec-seat", "t1", "soldier-1"}
	ls := func(s string) []string { return rexArgs("block", "ls", "-s", s, "--json") }
	run := func(s string) []string {
		return rexArgs(append([]string{"run", "-s", s, "-c", "/w", "--label", seatTag, "--shell=none", "--keep-open", "--focus=false", "--json", "--"}, seat...)...)
	}
	session := [][]string{rexArgs(append([]string{"new", "munsu", "-c", "/w", "--shell=none", "--keep-open", "--json", "--"}, seat...)...), rexArgs("block", "rename", "-s", "s5", "b1", seatTag)}
	herdrOwns := func(ws string) string { return "format: munsu-herdr/1\nowned: [{server: \"\", place: " + ws + "}]\n" }
	rexOwns := func(s string) string {
		return "format: munsu-rex/1\nowned: [{server: \"" + rexSrv + "\", place: " + s + "}]\n"
	}
	// Another server's entry, which a spawn keeps.
	others := map[string]owned{"format: munsu-herdr/1\nowned: [{server: /other.sock, place: w9}]\n": {"/other.sock", "w9"},
		"format: munsu-rex/1\nowned: [{server: \"unix:///other.sock\", place: s9}]\n": {"unix:///other.sock", "s9"}}
	other := func(kind string) string {
		for rec := range others {
			if strings.Contains(rec, kind) {
				return rec
			}
		}
		return ""
	}
	for _, r := range []struct {
		kind, name, record, refusal string
		calls                       [][]string
		pane, owned                 string
		// code fails herdr's tab create with that error code; on rex, "gone" answers the
		// recorded session as not found, "dead" lists a dead block b3 under the tag, and
		// "rename" fails the block rename.
		code string
	}{
		{"herdr", "the recorded workspace is used, in a new tab", herdrOwns("w9"), "", append(list, tab...), "w9:p4", "w9", ""},
		{"herdr", "another server's workspace is not used, and its entry is kept", other("herdr"), "", create, "w5:p1", "w5", ""},
		{"herdr", "a record that cannot be written closes the new workspace", "", "permission denied", nil, "", "", ""},
		{"herdr", "a munsu-labelled workspace without a record is not used", "", "", create, "w5:p1", "w5", ""},
		{"herdr", "a recorded workspace closed since workspace list is replaced", herdrOwns("w9"), "", slices.Concat(list, tab, create), "w5:p1", "w5", "workspace_not_found"},
		{"herdr", "a recorded workspace whose tab create fails otherwise refuses", herdrOwns("w9"), "server_error", slices.Concat(list, tab), "", "", "server_error"},
		{"herdr", "a recorded workspace the server lost is replaced", herdrOwns("w7"), "", append(list, create...), "w5:p1", "w5", ""},
		{"herdr", "an unreadable record refuses", "\x00{", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"herdr", "a record in another format refuses", "format: other\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"herdr", "a record entry without a workspace refuses", "format: munsu-herdr/1\nowned: [{server: \"\"}]\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"herdr", "a record without the format refuses", "owned: [{server: \"\", place: w9}]\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"herdr", "a record naming one socket twice refuses", "format: munsu-herdr/1\nowned: [{server: \"\", place: w9}, {server: \"\", place: w5}]\n", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"herdr", "a record that is a symlink refuses", "symlink", "does not say which herdr workspace is munsu's", nil, "", "", ""},
		{"rex", "the recorded session is used, in a new window", rexOwns("s9"), "", [][]string{ls("s9"), run("s9")}, "b4", "s9", ""},
		{"rex", "another server's session is not used, and its entry is kept", other("rex"), "", session, "b1", "s5", ""},
		{"rex", "a record that cannot be written kills the new session", "", "permission denied", nil, "", "", ""},
		{"rex", "a block rename that fails kills the new session", "", "rename refused", append(slices.Clone(session), rexArgs("kill", "s5")), "", "", "rename"},
		{"rex", "no record: the spawn makes the session and the record", "", "", session, "b1", "s5", ""},
		{"rex", "a recorded session gone since is replaced", rexOwns("s7"), "", append([][]string{ls("s7"), run("s7")}, session...), "b1", "s5", "gone"},
		{"rex", "a dead block under the tag is closed first", rexOwns("s9"), "", [][]string{ls("s9"), rexCall("b3", "process"), rexArgs("block", "close", "-s", "s9", "b3"), run("s9")}, "b4", "s9", "dead"},
		{"rex", "an unreadable record refuses", "\x00{", "does not say which rex session is munsu's", nil, "", "", ""},
		{"rex", "another host's record refuses", herdrOwns("s9"), "does not say which rex session is munsu's", nil, "", "", ""},
	} {
		t.Run(r.kind+"/"+r.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, r.kind+".yaml")
			switch r.record {
			case "":
			case "symlink":
				os.WriteFile(filepath.Join(dir, "real.yaml"), []byte("format: munsu-herdr/1\nowned: []\n"), 0o600)
				os.Symlink(filepath.Join(dir, "real.yaml"), path)
			default:
				os.WriteFile(path, []byte(r.record), 0o600)
			}
			if r.refusal == "permission denied" {
				os.Chmod(dir, 0o500)
				t.Cleanup(func() { os.Chmod(dir, 0o700) })
			}
			herdrReply := func(a []string) (string, error) {
				switch strings.Join(a[1:3], " ") {
				case "workspace list":
					return `{"result":{"workspaces":[{"workspace_id":"w1","label":"main"},{"workspace_id":"w9","label":"munsu"}]}}`, nil
				case "workspace create":
					return `{"result":{"root_pane":{"pane_id":"w5:p1","workspace_id":"w5","tab_id":"w5:t1"}}}`, nil
				case "pane process-info":
					return `{"result":{"process_info":{"shell_pid":88}}}`, nil
				case "tab create":
					if r.code != "" {
						return "", errors.New(`herdr tab: exit status 1: {"error":{"code":"` + r.code + `","message":"workspace w9 not found"},"id":"cli:tab:create"}`)
					}
					return `{"result":{"root_pane":{"pane_id":"w9:p4","workspace_id":"w9","tab_id":"w9:t4"}}}`, nil
				}
				return `{}`, nil
			}
			gone := errors.New(`rex -S: exit status 3: Error: session target "s7" not found`)
			rexReply := func(a []string) (string, error) {
				switch strings.Join(a[4:6], " ") {
				case "block ls":
					if r.code == "gone" {
						return "", gone
					}
					if r.code == "dead" {
						return `{"blocks":[{"block_id":"b0","label":"shell"},{"block_id":"b3","label":"` + seatTag + `"}]}`, nil
					}
					return `{"blocks":[{"block_id":"b0","label":"shell"}]}`, nil
				case "block call":
					if a[9] == "b3" {
						return `{"last_exit":{"exit_code":0}}`, nil
					}
					return `{"last_exit":null,"child":{"pid":88}}`, nil
				case "run -s":
					if r.code == "gone" {
						return "", gone
					}
					return `{"window_id":"w4","block_ids":["b4"]}`, nil
				case "new munsu":
					return `{"session_id":"s5","initial_windows":[{"window_id":"w1","block_ids":["b1"]}]}`, nil
				case "block rename":
					if r.code == "rename" {
						return "", errors.New("rex -S: exit status 1: Error: rename refused")
					}
				}
				return `{}`, nil
			}
			f := &fake{reply: map[string]func([]string) (string, error){"herdr": herdrReply, "rex": rexReply}[r.kind]}
			var h Host
			rec, argv, server := herdrRecord(path), []string{"/opt/my bin/munsu", "exec-seat", "t1", "soldier-1"}, ""
			if r.kind == "rex" {
				rec, argv, server = rexRecord(path), []string{"munsu", "exec-seat", "t1", "soldier-1"}, rexSrv
				h = &rex{deps{run: f.run}, rec, rexSrv}
			} else {
				h = &herdr{deps{run: f.run, env: func(string) string { return "" }}, rec}
			}
			pid, err := h.Spawn(seatTag, "/w", "/h/transcript", argv)
			if r.refusal == "permission denied" {
				undo := map[string][][]string{"herdr": {create[0], {"herdr", "workspace", "close", "w5"}}, "rex": {session[0], rexArgs("kill", "s5")}}[r.kind]
				if err == nil || !strings.Contains(err.Error(), r.refusal) || !reflect.DeepEqual(f.calls, undo) {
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
			if r.kind == "rex" {
				want = append(slices.Clone(r.calls), rexArgs("block", "call", "-s", r.owned, "-b", r.pane, "process"))
			}
			if err != nil || pid != 88 || !reflect.DeepEqual(f.calls, want) {
				t.Fatalf("err %v, pid %d, calls:\n got %q\nwant %q", err, pid, f.calls, want)
			}
			own := []owned{{server, r.owned}}
			if o, ok := others[r.record]; ok {
				own = append([]owned{o}, own...)
			}
			if o, err := rec.read(); err != nil || !reflect.DeepEqual(o.Owned, own) {
				t.Fatalf("record %+v, %v; want %+v", o.Owned, err, own)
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
	// rex adopts the block REX_BLOCK names only once its server answers with that block's id: an
	// id it does not know, or a short name it resolves to another id, leaves the lead inbox-only.
	for blk, want := range map[string]string{"block:b4": "lead:block:b4", "block:gone": "", "b4": ""} {
		f := &fake{reply: func(a []string) (string, error) {
			if a[6] == "block:gone" {
				return "", errors.New(`rex -S: exit status 3: Error: block target "block:gone" not found`)
			}
			return `{"block":{"block_id":"block:` + strings.TrimPrefix(a[6], "block:") + `"}}`, nil
		}}
		tag, err := (&rex{deps: deps{run: f.run, env: func(string) string { return blk }}, server: rexSrv}).Adopt()
		if tag != want || (want == "") != errors.Is(err, ErrNoPane) || !reflect.DeepEqual(f.calls, [][]string{rexArgs("block", "inspect", blk, "--json")}) {
			t.Errorf("rex Adopt with REX_BLOCK %q = %q, %v after %q; want %q", blk, tag, err, f.calls, want)
		}
	}
	for _, env := range []map[string]string{{}, {"TMUX_PANE": "%3"}, {"TMUX": sock + ",123,0"}} {
		d := deps{env: func(k string) string { return env[k] }}
		for _, h := range []Host{&tmux{d, "", ""}, &herdr{deps: d}, &rex{deps: d}} {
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
	both := fakeBins(t, "tmux", "herdr", "rex")
	// The longest socket path sun_path holds, without its NUL.
	limit := map[string]int{"darwin": 103, "linux": 107}[runtime.GOOS]
	home := func(sock int) string { return "/" + strings.Repeat("h", sock-len("//tmux.sock")) }
	rows := []struct {
		name, host, path, home, server, refusal string
		want                                    Host
	}{
		{"missing binary blocks", "tmux", fakeBins(t, "herdr"), "/h", "", "tmux is not installed", nil},
		{"installed tmux allows", "tmux", both, "/h", "", "", &tmux{}},
		{"missing herdr blocks", "herdr", fakeBins(t, "tmux"), "/h", "", "herdr is not installed", nil},
		{"installed herdr allows", "herdr", both, "/h", "", "", &herdr{}},
		{"missing rex blocks", "rex", fakeBins(t, "tmux"), "/h", rexSrv, "rex is not installed", nil},
		{"rex without REX_SERVER blocks", "rex", both, "/h", "", "rex needs REX_SERVER", nil},
		{"rex with REX_SERVER allows", "rex", both, "/h", rexSrv, "", &rex{}},
		{"unknown host blocks", "zellij", both, "/h", "", `unknown pane host "zellij"`, nil},
		{"binary found only through a relative PATH entry blocks with its reason", "tmux", ".", "/h", "", "cannot run executable found relative to current directory", nil},
		{"home whose tmux socket is one byte over the limit blocks", "tmux", both, home(limit + 1), "", "home path too long for a tmux socket", nil},
		{"home whose tmux socket is at the limit allows", "tmux", both, home(limit), "", "", &tmux{}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			t.Chdir(both)
			t.Setenv("PATH", r.path)
			t.Setenv("REX_SERVER", r.server)
			h, err := New(r.host, r.home)
			if r.refusal == "" && (err != nil || reflect.TypeOf(h) != reflect.TypeOf(r.want)) ||
				r.refusal != "" && (err == nil || !strings.Contains(err.Error(), r.refusal)) {
				t.Fatalf("New(%q) = %T, %v; want %T, %q", r.host, h, err, r.want, r.refusal)
			}
			if tm, ok := h.(*tmux); ok && tm.sock != r.home+"/tmux.sock" {
				t.Fatalf("tmux seat socket %q, want it in home %q", tm.sock, r.home)
			}
			if rx, ok := h.(*rex); ok && (rx.server != r.server || rx.record.path != r.home+"/rex.yaml") {
				t.Fatalf("rex on %q with record %q, want %q and the record in home %q", rx.server, rx.record.path, r.server, r.home)
			}
			if errors.Is(err, ErrNotInstalled) != strings.HasPrefix(r.name, "missing") {
				t.Fatalf("New(%q) = %v; ErrNotInstalled only for a missing binary", r.host, err)
			}
		})
	}
}

func TestDetect(t *testing.T) {
	both, tm := fakeBins(t, "tmux", "herdr"), fakeBins(t, "tmux")
	for _, r := range []struct{ path, block, want string }{{both, "", "herdr"}, {tm, "", "tmux"}, {both, "block:b1", "rex"}} {
		t.Setenv("PATH", r.path)
		t.Setenv("REX_BLOCK", r.block)
		if got := Detect(); got != r.want {
			t.Errorf("Detect with PATH %s and REX_BLOCK %q = %q, want %q", r.path, r.block, got, r.want)
		}
	}
}

// TestParseProcessTable reads ps's output and a fake procfs. On Linux a start is the boot id and
// the starttime ticks, so a stepped wall clock, which moves btime, keeps an ident.
func TestParseProcessTable(t *testing.T) {
	id, err := parsePS(7, []byte("Mon Oct  5 09:01:02 2026     /usr/local/bin/node /x/bin/pi --flag\n"))
	want := Ident{PID: 7, Start: time.Date(2026, 10, 5, 9, 1, 2, 0, time.Local), Program: "/usr/local/bin/node /x/bin/pi --flag"}
	if err != nil || !id.SameStart(want) || id.Program != want.Program {
		t.Fatalf("parsePS = %+v, %v", id, err)
	}
	for _, bad := range []string{"garbage\n", "Mon Oct 45 09:01:02 2026 /bin/pi\n"} {
		if _, err := parsePS(7, []byte(bad)); err == nil || !strings.Contains(err.Error(), "read process table") {
			t.Errorf("parsePS(%q) = %v, want a process-table error", bad, err)
		}
	}
	root := t.TempDir()
	put := func(name, data string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	proc := func(btime, boot, state string, ticks int, cmdline string) {
		put("stat", "cpu 1 2\nbtime "+btime+"\n")
		put("sys/kernel/random/boot_id", boot+"\n")
		put("7/stat", fmt.Sprintf("7 (we(ird) x) %s 1 7 7 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", state, ticks))
		put("7/cmdline", cmdline)
	}
	proc("1000", "b1", "S", 250, "/usr/local/bin/node\x00/x/bin/pi\x00--flag\x00")
	rec, err := probeProc(root, 7)
	if want := (Ident{PID: 7, Start: time.Unix(1002, 0), Boot: "b1", Ticks: 250, Program: "/usr/local/bin/node /x/bin/pi --flag"}); err != nil || rec != want {
		t.Fatalf("probeProc = %+v, %v; want %+v", rec, err, want)
	}
	if ps, err := procsProc(root, readStat); err != nil || len(ps) != 1 || ps[7] != (Proc{Ident{PID: 7, Start: time.Unix(1002, 0), Boot: "b1", Ticks: 250, Program: "we(ird) x"}, 7}) {
		t.Fatalf("procsProc = %+v, %v", ps, err)
	}
	rec.Program = "pi"
	probe := func(pid int) (Ident, error) { return probeProc(root, pid) }
	for _, r := range []struct {
		name, btime, boot, state string
		ticks                    int
		cmdline, program, comm   string
		same                     bool
		want                     State
	}{
		{"the wall clock stepped 3s", "1003", "b1", "S", 250, "pi\x00", "pi", "we(ird) x", true, Alive},
		{"another start", "1000", "b1", "S", 251, "pi\x00", "pi", "we(ird) x", false, Dead},
		{"another boot", "1000", "b2", "S", 250, "pi\x00", "pi", "we(ird) x", false, Dead},
		{"a zombie, as ps names it", "1000", "b1", "Z", 250, "", "[we(ird) x] <defunct>", "we(ird) x <defunct>", true, Dead},
	} {
		proc(r.btime, r.boot, r.state, r.ticks, r.cmdline)
		got, err := probe(7)
		ps, perr := procsProc(root, readStat)
		if err != nil || perr != nil || got.Program != r.program || ps[7].Program != r.comm || got.SameStart(rec) != r.same || !ps[7].SameStart(got) || Running(rec, probe) != r.want {
			t.Errorf("%s: probeProc = %+v, %v; procsProc = %+v, %v; Running = %v, want %v", r.name, got, err, ps[7], perr, Running(rec, probe), r.want)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "8"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := probe(8); !errors.Is(err, ErrNoProcess) {
		t.Errorf("probeProc(gone) = %v, want ErrNoProcess", err)
	}
	if ps, err := procsProc(root, readStat); err != nil || len(ps) != 1 {
		t.Errorf("procsProc with pid 8 gone = %+v, %v; want pid 7 alone", ps, err)
	}
	// A chmod 000 stat reads as root, so pid 9's stat, readable, is refused as EACCES would be.
	put("9/stat", "9 (x) S 1 9 9 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 250 0 0\n")
	denied := func(root string, pid int) (procStat, error) {
		if pid == 9 {
			return procStat{}, procErr(&fs.PathError{Op: "open", Path: "9/stat", Err: syscall.EACCES})
		}
		return readStat(root, pid)
	}
	if ps, err := procsProc(root, denied); err != nil || len(ps) != 1 {
		t.Errorf("procsProc with pid 9's stat denied = %+v, %v; want pid 7 alone", ps, err)
	}
	if ps, err := procsProc(root, readStat); err != nil || len(ps) != 2 {
		t.Errorf("procsProc with pid 9 readable = %+v, %v; want pids 7 and 9", ps, err)
	}
	put("7/stat", "7 (x) S 1\n")
	if _, err := probe(7); err == nil || errors.Is(err, ErrNoProcess) || !strings.Contains(err.Error(), "read process table") {
		t.Errorf("probeProc(short stat) = %v, want a process-table error", err)
	}
	if _, err := procsProc(root, readStat); err == nil || !strings.Contains(err.Error(), "read process table") {
		t.Errorf("procsProc(short stat) = %v, want a process-table error", err)
	}
}

func TestProbe(t *testing.T) {
	id, err := Probe(os.Getpid())
	if err != nil || !SameProgram(id.Program, os.Args[0]) || time.Since(id.Start) > time.Hour {
		t.Fatalf("Probe(self) = %+v, %v", id, err)
	}
	if ps, err := Procs(); err != nil || !ps[os.Getpid()].SameStart(id) {
		t.Fatalf("Procs()[self] = %+v, %v; want the start of %+v", ps[os.Getpid()], err, id)
	}
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(c.Process.Pid); !errors.Is(err, ErrNoProcess) {
		t.Fatalf("Probe(exited) = %v, want ErrNoProcess", err)
	}
}

// Only a silent exit 1 from ps means no such process; any other failure, a ps that does not
// answer within its bound included, reads as unknown. A whole-table read fails on each.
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
		{"a ps that does not answer is a table error", "exec /bin/sleep 30", false},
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
			// A ps that answers gets a budget load cannot use up; the one that hangs is cut at 1s,
			// well before its sleep ends.
			hung, wait := strings.Contains(r.name, "does not answer"), time.Minute
			if hung {
				wait = time.Second
			}
			start := time.Now()
			_, err := probePS(4242, wait)
			if errors.Is(err, ErrNoProcess) != r.gone || err == nil {
				t.Fatalf("probePS = %v, want no-such-process %v", err, r.gone)
			}
			if !r.gone && !strings.Contains(err.Error(), "read process table") || r.script == "" && !errors.Is(err, exec.ErrNotFound) || hung != strings.Contains(err.Error(), "did not answer within 1s") || hung && time.Since(start) > 15*time.Second {
				t.Fatalf("probePS = %v, want a process-table error", err)
			}
			start = time.Now()
			_, perr := procsPS(wait)
			_, aerr := ancestryPS(wait)
			for _, err := range []error{perr, aerr} {
				if err == nil || !strings.Contains(err.Error(), "read process table") || hung != strings.Contains(err.Error(), "did not answer within 1s") || hung && time.Since(start) > 25*time.Second {
					t.Fatalf("procsPS, ancestryPS = %v, %v after %s, want process-table errors", perr, aerr, time.Since(start))
				}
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
	table := []byte("  1     0 /sbin/launchd\n 40     1 /Users/u/.local/bin/claude --resume x\n 41    40 /bin/zsh -c munsu start\n 50    50 loop\nbad line\n")
	for _, c := range []struct {
		pid  int
		want []string
	}{
		{41, []string{"/bin/zsh -c munsu start", "/Users/u/.local/bin/claude --resume x", "/sbin/launchd"}},
		{50, []string{"loop"}},
		{99, nil},
	} {
		if got := ancestry(c.pid, table); !slices.Equal(got, c.want) {
			t.Errorf("ancestry(%d) = %q, want %q", c.pid, got, c.want)
		}
	}
	if cmds, err := Ancestry(); err != nil || len(cmds) == 0 {
		t.Fatalf("Ancestry() = %q, %v", cmds, err)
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
		{"rex", &rex{}, false},
	} {
		if _, got := tc.host.(TerminalAttacher); got != tc.want {
			t.Errorf("%s: needs a terminal %v, want %v", tc.name, got, tc.want)
		}
	}
}
