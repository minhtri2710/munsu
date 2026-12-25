package pane

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/desktop"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/testwait"
	"go.yaml.in/yaml/v3"
)

type fake struct {
	calls [][]string
	tty   []int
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

var seatAt = SeatAddr(seatTag)

// hungLead is a lead pane id holding herdr's error-code text, whose agent get does not answer.
const hungLead = `w9:"code":"agent_not_found"`

// seatSock is the seat server's socket in a munsu home whose path holds a space and a comma.
const seatSock = "/h/my home,1/.munsu/tmux.sock"

var start = time.Date(2026, 10, 19, 9, 0, 0, 0, time.Local)

const rexSrv = "unix:///h/rex.sock"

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

func rexCall(block, method string, args ...string) []string {
	return rexArgs(append([]string{"block", "call", "-s", "s9", "-b", block, method}, args...)...)
}

// tmuxBin is a tmux path that is not the bare name, so a call that hardcodes "tmux" is seen.
const tmuxBin = "/opt/tmux bin/tmux"

// fakeHost answers the read-only calls of each host: the seat pane has pid panePID, or on tmux
// and rex is a dead kept pane when panePID is negative, and listErr fails the pane listing as a
// host error would. Each host also lists an untagged pane.
func fakeHost(t *testing.T, kind string, panePID int, listErr error, env map[string]string, probe func(int) (proc.Ident, error)) (Host, *fake) {
	f := &fake{}
	d := deps{f.run, probe, func(k string) string { return env[k] }, func() time.Time { return start }, probe, nil, nil}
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
				return "6 " + seatTag + "\nscrolled\na\nb\nc\nd\n\n\n", nil
			case "capture-pane":
				return "scrolled\na\nb  \nc \nd\n\n\n", nil
			}
			return "", nil
		}
		return &tmux{deps: d, bin: tmuxBin, sock: seatSock}, f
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
			// A lead's read with SGR shows its composer: empty, but in p10 holding a draft.
			if slices.Contains(a, "ansi") {
				return map[bool]string{true: "ok\n> keep me\n", false: "ok\n> \n"}[a[3] == "w9:p10"], nil
			}
			return "a\nb\nc\nd\n", nil
		case "pane get":
			off := map[bool]string{true: "3", false: "0"}[a[3] == "w9:p5"]
			return `{"result":{"type":"pane_info","pane":{"pane_id":"` + a[3] + `","scroll":{"offset_from_bottom":` + off + `,"max_offset_from_bottom":252,"viewport_rows":49}}}}`, nil
		case "agent get":
			// Each lead pane's agent: p0 none, p6 one herdr no longer has, p9 a pane gone, p7 one
			// with no adapter, p8 codex, whose adapter has no herdr_empty; p5 is scrolled up.
			agent, status := `"fake"`, map[string]string{"w9:p1": "working", "w9:p3": "done", "w9:p4": "blocked"}[a[3]]
			switch a[3] {
			case "w9:p0":
				agent = "null"
			case "w9:p7":
				agent = `"nosuch"`
			case "w9:p8":
				agent = `"codex"`
			case "w9:p6":
				return "", failed("herdr agent", 1, `{"error":{"code":"agent_not_found","message":"no agent"}}`)
			case "w9:p9":
				return "", failed("herdr agent", 1, `{"error":{"code":"pane_not_found","message":"no pane"}}`)
			case hungLead:
				return "", errors.New("herdr agent get " + a[3] + " did not answer within 10s")
			}
			return `{"result":{"type":"agent_info","agent":{"agent":` + agent + `,"agent_status":"` + cmp.Or(status, "idle") + `","pane_id":"` + a[3] + `"}}}`, nil
		case "agent prompt":
			if a[3] == "w9:p3" {
				return "", failed("herdr agent", 1, `{"error":{"code":"agent_blocked","message":"blocked"}}`)
			}
		}
		return `{"id":"1","result":{}}`, nil
	}
	return &herdr{d, owns(t, "herdr", "w9"), adapters(t)}, f
}

// adapters is a user adapter dir holding fake, whose empty composer is a lone ">".
func adapters(t *testing.T) string {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fake.yaml"), []byte(fakeHarness), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

const fakeHarness = `name: fake
version_cmd: [echo, "1.0"]
command: [fakeagent]
session_new: [--session, "{session}"]
session_resume: [--resume, "{session}"]
prompt_arg: ["{prompt}"]
composer: {herdr_empty: [">"]}
attention:
  needs_input: ["DIALOG?"]
`

func failed(cmd string, status int, stderr string) error {
	return &callError{strings.Fields(cmd), fmt.Errorf("exit status %d", status), stderr}
}

func TestAliveAndKill(t *testing.T) {
	rec := proc.Ident{PID: 4242, Start: start, Program: "/usr/local/bin/claude"}
	is := func(id proc.Ident, err error) func(int) (proc.Ident, error) {
		return func(int) (proc.Ident, error) { return id, err }
	}
	rows := []struct {
		name    string
		tag     Addr
		panePID int
		listErr error
		probe   func(int) (proc.Ident, error)
		state   proc.State
		killErr string // "" means Kill closes the pane, "-" means Kill returns nil without closing
		// replaced is what Replaced says of rec; execd: the ident Now proves for it is Alive in the
		// pane, which Kill then closes.
		replaced string
		execd    bool
	}{
		{"matching ident kills", seatAt, 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "claude --resume x"}, nil), proc.Alive, "", "", false},
		{"interpreter-run program matches", seatAt, 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "node /usr/local/bin/claude"}, nil), proc.Alive, "", "", false},
		{"an editor on a file named for the program never signals", seatAt, 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "vim /tmp/claude"}, nil), proc.Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", true},
		{"start time mismatch never signals", seatAt, 4242, nil, is(proc.Ident{PID: 4242, Start: start.Add(time.Second), Program: "claude"}, nil), proc.Dead, "process identity does not match the recorded seat; not signalled", "", false},
		{"program mismatch never signals", seatAt, 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "vim notes.txt"}, nil), proc.Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", true},
		{"a script an interpreter runs is the program", seatAt, 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "/bin/sh /opt/bin/fake --x"}, nil), proc.Dead, ErrMismatch.Error(), "pid 4242 now runs fake, not claude", true},
		{"another program in another pane never signals", seatAt, 999, nil, is(proc.Ident{PID: 4242, Start: start, Program: "vim notes.txt"}, nil), proc.Dead, ErrMismatch.Error(), "pid 4242 now runs vim, not claude", false},
		{"pane pid differs never signals", seatAt, 999, nil, is(proc.Ident{PID: 4242, Start: start, Program: "claude"}, nil), proc.Dead, ErrMismatch.Error(), "", false},
		{"process gone never signals", seatAt, 4242, nil, is(proc.Ident{}, proc.ErrNoProcess), proc.Dead, ErrMismatch.Error(), "", false},
		{"dead kept pane reads dead and closes without a probe", seatAt, -1, nil, is(proc.Ident{}, errors.New("ps failed")), proc.Dead, "", "", false},
		{"process table error reads unknown", seatAt, 4242, nil, is(proc.Ident{}, errors.New("ps failed")), proc.Unknown, "cannot read the seat process", "", false},
		{"host error reads unknown", seatAt, 4242, errors.New("error connecting to " + seatSock + " (Permission denied)"), is(proc.Ident{PID: 4242, Start: start, Program: "claude"}, nil), proc.Unknown, "Permission denied", "", false},
		{"pane gone reads dead", SeatAddr("t1/gone"), 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "claude"}, nil), proc.Dead, "-", "", false},
		{"empty tag matches no untagged pane", SeatAddr(""), 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "claude"}, nil), proc.Unknown, errBadTag.Error(), "", false},
		{"empty lead tag matches no untagged pane", LeadAddr(""), 4242, nil, is(proc.Ident{PID: 4242, Start: start, Program: "claude"}, nil), proc.Unknown, errBadTag.Error(), "", false},
	}
	for _, kind := range []string{"tmux", "herdr", "rex"} {
		closeCmd := map[string][]string{"tmux": {tmuxBin, "-S", seatSock, "kill-pane", "-t", "%7"}, "herdr": {"herdr", "pane", "close", "w9:p2"},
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
				if got := proc.Replaced(rec, r.probe); got != r.replaced {
					t.Fatalf("Replaced = %q, want %q", got, r.replaced)
				}
				if now, s := proc.Now(rec, r.probe); r.replaced != "" {
					h, f := fakeHost(t, kind, r.panePID, r.listErr, nil, r.probe)
					alive := h.Alive(r.tag, now) == proc.Alive
					err := h.Kill(r.tag, now)
					if closed := reflect.DeepEqual(f.last(), closeCmd); s != proc.Alive || alive != r.execd || closed != r.execd || (err == nil) != (r.execd || gone) {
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
	tmuxErr := func(err error) func([]string) (string, error) {
		return func([]string) (string, error) { return "", err }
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
			return "", failed("herdr pane", 1, `{"error":{"code":"`+code+`","message":"workspace w9 not found"},"id":"cli:pane:list"}`)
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
			return "", failed("herdr pane", 1, `{"error":{"code":"`+code+`","message":"pane not found"},"id":"cli:pane:process_info"}`)
		}
	}
	rexAnswer := func(list, process error) func([]string) (string, error) {
		return func(a []string) (string, error) {
			if a[5] == "ls" {
				return `{"blocks":[{"block_id":"b2","label":"` + seatTag + `"}]}`, list
			}
			return `{"child":{"pid":1}}`, process
		}
	}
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
		return failed("rex -S", 3, `Error: `+kind+` target "`+id+`" not found`)
	}
	live := proc.Ident{PID: 1, Start: start, Program: "claude"}
	rows := []struct {
		name, kind string
		tag        Addr
		reply      func([]string) (string, error)
		want       proc.State
	}{
		{"tmux no server reads dead", "tmux", seatAt, tmuxErr(failed("tmux -S", 1, "no server running on "+seatSock)), proc.Dead},
		{"tmux missing socket reads dead", "tmux", seatAt, tmuxErr(failed("tmux -S", 1, "error connecting to "+seatSock+" (No such file or directory)")), proc.Dead},
		{"tmux socket permission denied reads unknown", "tmux", seatAt, tmuxErr(failed("tmux -S", 1, "error connecting to "+seatSock+" (Permission denied)")), proc.Unknown},
		{"tmux list-panes timeout under a home path holding No such file or directory reads unknown", "tmux", seatAt, tmuxErr(errors.New("tmux -S /h/No such file or directory/.munsu/tmux.sock list-panes did not answer within 10s")), proc.Unknown},
		{"tmux lead tag without value reads unknown", "tmux", LeadAddr(":/tmp/tmux-501/default"), tmuxList("%0 0 1 \n"), proc.Unknown},
		{"tmux lead tag without socket reads unknown", "tmux", LeadAddr("ab12:"), tmuxList("%0 0 1 ab12\n"), proc.Unknown},
		{"herdr without the recorded workspace reads dead", "herdr", seatAt, herdrNoWS, proc.Dead},
		{"herdr pane without a process reads unknown", "herdr", seatAt, herdrNullPID, proc.Unknown},
		{"herdr seat in an unrecorded munsu-labelled workspace reads dead", "herdr", seatAt, herdrNullPID, proc.Dead},
		{"herdr workspace gone since workspace list reads dead", "herdr", seatAt, herdrListErr("workspace_not_found"), proc.Dead},
		{"herdr pane list failing with another code reads unknown", "herdr", seatAt, herdrListErr("pane_not_found"), proc.Unknown},
		{"herdr pane closed since pane list reads dead", "herdr", seatAt, herdrInfoErr("pane_not_found"), proc.Dead},
		{"herdr process-info failing with another code reads unknown", "herdr", seatAt, herdrInfoErr("workspace_not_found"), proc.Unknown},
		{"rex seat in an unrecorded munsu-labelled session reads dead", "rex", seatAt, rexAnswer(nil, nil), proc.Dead},
		{"rex session gone reads dead", "rex", seatAt, rexAnswer(rexGone("session", "s9"), nil), proc.Dead},
		{"rex block list failing otherwise reads unknown", "rex", seatAt, rexAnswer(failed("rex -S", 1, "Error: dial unix /h/rex.sock: connect: connection refused"), nil), proc.Unknown},
		{"rex block closed since the block list reads dead", "rex", seatAt, rexAnswer(nil, rexGone("block", "b2")), proc.Dead},
		{"rex process read failing otherwise reads unknown", "rex", seatAt, rexAnswer(nil, failed("rex -S", 1, "Error: internal: busy")), proc.Unknown},
		{"rex dead block beside one whose process read fails reads unknown", "rex", seatAt, rexBeside(failed("rex -S", 1, "Error: internal: busy")), proc.Unknown},
	}
	for _, r := range rows {
		f := &fake{reply: r.reply}
		d := deps{f.run, func(int) (proc.Ident, error) { return live, nil }, func(string) string { return "" }, func() time.Time { return start }, nil, nil, nil}
		herdrRec, rexRec := owns(t, "herdr", "w9"), owns(t, "rex", "s9")
		if strings.Contains(r.name, "unrecorded") {
			herdrRec.path, rexRec.path = filepath.Join(t.TempDir(), "herdr.yaml"), filepath.Join(t.TempDir(), "rex.yaml")
		}
		h := map[string]Host{"tmux": &tmux{deps: d, bin: "tmux", sock: seatSock}, "herdr": &herdr{d, herdrRec, ""}, "rex": &rex{d, rexRec, rexSrv}}[r.kind]
		if got := h.Alive(r.tag, live); got != r.want {
			t.Errorf("%s: Alive = %v, want %v", r.name, got, r.want)
		}
		if got := Once(h).Alive(r.tag, live); got != r.want {
			t.Errorf("%s: Alive once = %v, want %v", r.name, got, r.want)
		}
		gone := r.want == proc.Dead
		for _, h := range []Host{h, Once(h)} {
			if _, err := h.PanePID(r.tag, live); err == nil || errors.Is(err, ErrGone) != gone {
				t.Errorf("%s: %T PanePID err = %v, want gone %v", r.name, h, err, gone)
			}
		}
		if err := h.Kill(r.tag, live); (err == nil) != gone || slices.ContainsFunc(f.calls, func(c []string) bool {
			return slices.Contains(c, "close") || slices.Contains(c, "kill-pane")
		}) {
			t.Errorf("%s: Kill err = %v after calls %q, want nil %v and no close", r.name, err, f.calls, gone)
		}
	}
}

// TestOnce: the live seats of one snapshot take one listing; a seat the listing lacks, holds dead
// or holds under another pid is read again, and a call that acts on a pane never uses it.
func TestOnce(t *testing.T) {
	list := "%1 0 11 a/s\n%2 0 12 b/s\n%3 1  c/s\n%4 0 14 d/s\n%5 0 99 d/s\n%6 0 10 \n"
	f := &fake{reply: func(a []string) (string, error) { return list, nil }}
	h := Once(&tmux{deps: deps{run: f.run, probe: func(pid int) (proc.Ident, error) { return proc.Ident{PID: pid, Start: start, Program: "claude"}, nil }}, bin: tmuxBin, sock: seatSock})
	alive := func(tag string, pid int, want proc.State, calls int) {
		t.Helper()
		if got := h.Alive(SeatAddr(tag), proc.Ident{PID: pid, Start: start, Program: "claude"}); got != want || len(f.calls) != calls {
			t.Errorf("%s pid %d: %v after %d calls, want %v after %d", tag, pid, got, len(f.calls), want, calls)
		}
	}
	alive("a/s", 11, proc.Alive, 1)
	alive("b/s", 12, proc.Alive, 1)
	if pid, err := h.PanePID(SeatAddr("stopped/s"), proc.Ident{}); !errors.Is(err, ErrGone) || len(f.calls) != 1 {
		t.Errorf("a stopped seat's pane: pid %d, %v after %d calls, want gone after 1", pid, err, len(f.calls))
	}
	alive("c/s", 13, proc.Dead, 2)
	alive("d/s", 99, proc.Dead, 3)
	list = "%1 0 21 a/s\n%7 0 17 new/s\n"
	alive("new/s", 17, proc.Alive, 4)
	alive("a/s", 21, proc.Alive, 5)
	if err := h.Kill(SeatAddr("b/s"), proc.Ident{PID: 12, Start: start, Program: "claude"}); err != nil || len(f.calls) != 6 {
		t.Errorf("kill of a pane gone since the listing: %v after %d calls, want nil after its own listing", err, len(f.calls))
	}
}

func TestCommands(t *testing.T) {
	sock := "/tmp/tmux-501/default"
	resolveT := []string{tmuxBin, "-S", seatSock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_seat}"}
	foreignT := []string{tmuxBin, "-S", sock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{pane_id}"}
	// humanList reads each free-form value with its tabs and newlines as "?", so a cwd cannot forge
	// a record.
	humanList := "#{pane_id}\t#{pane_dead}\t#{pane_pid}\t#{s/[\t\n]/?/:socket_path}\t#{s/[\t\n]/?/:session_name}:#{window_index}.#{pane_index}\t#{s/[\t\n]/?/:@munsu_lead}\t#{s/[\t\n]/?/:@munsu_seat}\t#{s/[\t\n]/?/:pane_current_path}"
	// closeIf kills pane %1 only while it is live, still has pid 11 and holds no lead or seat tag.
	closeIf := []string{tmuxBin, "-S", sock, "if-shell", "-F", "-t", "%1", "#{&&:#{==:#{pane_dead},0},#{&&:#{==:#{pane_pid},11},#{&&:#{==:#{@munsu_lead},},#{==:#{@munsu_seat},}}}}", "kill-pane -t %1", "display-message -p munsu-close-mismatch"}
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
	seat := proc.Ident{PID: 4242}
	tm := func(a ...string) []string { return append([]string{tmuxBin, "-S", seatSock}, a...) }
	readT := tm("display-message", "-p", "-t", "%7", "#{pane_height} #{@munsu_seat}", ";", "capture-pane", "-p", "-t", "%7", "-S", "-3")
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
	// readLong reads output with the cut 1 byte into at, and wants the screen, or else a failure
	// naming refusal.
	readLong := func(at string, short bool, refusal string) func(Host) error {
		return func(h Host) error {
			serve(h, long(at, "\r\n", rexScreen), short)
			s, err := h.Read(seatAt, seat, 3)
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
			if got, err := h.AttachCmd(seatAt, seat); err != nil || got != want {
				return fmt.Errorf("AttachCmd = %q, %v; want %q", got, err, want)
			}
			return nil
		}
	}
	rows := []struct {
		kind string
		op   func(Host) error
		want [][]string // nil: the op's own result is the row's check
	}{
		// A key a writable client on the seat's pane pressed under 3s ago holds the ring; one 3s
		// old or stamped ahead of the clock, a read-only client's, and one on another pane ring.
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
			if err := h.Ring(seatAt, seat); err != nil {
				return err
			}
			keys = fmt.Sprintf("0 %d %%7\n", now-2)
			if err := h.Ring(seatAt, seat); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("Ring after a key 2s ago = %v, want ErrHeld", err)
			}
			return nil
		}, [][]string{resolveT, tm(clients...), tm(ring(": munsu message waiting, run munsu inbox")...), tm(ring("\n")...),
			resolveT, tm(clients...)}},
		// A pane dead at the listing gets no tmux call; one that tmux finds dead in the ring's own
		// call gets no paste and no Enter.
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
				if err := h.Ring(seatAt, seat); !errors.Is(err, proc.ErrNoProcess) {
					return fmt.Errorf("Ring into a dead pane = %v, want ErrNoProcess", err)
				}
			}
			return nil
		}, [][]string{resolveT, resolveT, tm(clients...), tm(ring(Doorbell)...)}},
		{"herdr", func(h Host) error { return h.Ring(seatAt, seat) }, append(resolveH,
			[]string{"herdr", "pane", "run", "w9:p2", ": munsu message waiting, run munsu inbox"})},
		{"rex", func(h Host) error { return h.Ring(seatAt, seat) }, append(resolveR,
			rexCall("b2", "write", `{"data":": munsu message waiting, run munsu inbox"}`), rexArgs("send-key", "-s", "s9", "-b", "b2", "enter"))},
		// A husk whose process herdr cannot read hides no seat pane after it.
		{"herdr", func(h Host) error {
			hd := h.(*herdr)
			run := hd.run
			hd.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if len(a) > 4 && a[2] == "process-info" && a[4] == "w9:p5" {
					return nil, failed("herdr pane", 1, `{"error":{"code":"internal","message":"busy"}}`)
				}
				return out, err
			}
			return h.Ring(seatAt, seat)
		}, append(resolveH, []string{"herdr", "pane", "run", "w9:p2", Doorbell})},
		{"tmux", func(h Host) error { _, err := h.Read(seatAt, seat, 3); return err }, [][]string{resolveT, readT}},
		// The Human's panes: a dead one, one on munsu's seat socket, and one whose foreground
		// process is gone are left out; a lead's and a seat's tag are named. A foreign pane is
		// focused and read by its id on its socket, and every call that would type into, ring or
		// close it is refused before any host call; herdr and rex list no foreign pane.
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			run := tx.run
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if a[1] == "list-panes" {
					return []byte("%1\t0\t11\t" + sock + "\tmain:1.0\t\t\t/src/app\n%2\t1\t12\t" + sock + "\tmain:1.1\t\t\t/\n%3\t0\t13\t" + seatSock + "\tmunsu:0.0\t\tt1/x\t/\n" +
						"%4\t0\t14\t" + sock + "\tmain:2.0\tab12\t\t/src\n%5\t0\t15\t" + sock + "\tmain:3.0\t\t\t/\n"), nil
				}
				return out, err
			}
			tx.fg = func(pid int) (proc.Ident, error) {
				if pid == 15 {
					return proc.Ident{}, proc.ErrNoProcess
				}
				return proc.Ident{PID: pid + 100, Start: start, Program: "claude"}, nil
			}
			ps, err := h.Can().Panes()
			want := []Pane{{Addr: ForeignAddr("%1:" + sock), ID: "%1", Where: "main:1.0", Cwd: "/src/app", Fg: proc.Ident{PID: 111, Start: start, Program: "claude"}},
				{Addr: ForeignAddr("%4:" + sock), ID: "%4", Where: "main:2.0", Cwd: "/src", Lead: LeadAddr("ab12:" + sock), Fg: proc.Ident{PID: 114, Start: start, Program: "claude"}}}
			if err != nil || !reflect.DeepEqual(ps, want) {
				return fmt.Errorf("Panes = %+v, %v; want %+v", ps, err, want)
			}
			return nil
		}, [][]string{{tmuxBin, "list-panes", "-a", "-F", humanList}}},
		// $TMUX's socket path may hold a comma: the Human's server is all of it before the pid and
		// session.
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			tx.env = func(k string) string { return map[string]string{"TMUX": "/tmp/a,b/sock,123,0"}[k] }
			run := tx.run
			tx.run = func(tty bool, a ...string) ([]byte, error) { run(tty, a...); return nil, nil }
			_, err := h.Can().Panes()
			return err
		}, [][]string{{tmuxBin, "-S", "/tmp/a,b/sock", "list-panes", "-a", "-F", humanList}}},
		{"tmux", func(h Host) error {
			at := ForeignAddr("%1:" + sock)
			var round Addr
			if err := round.UnmarshalText([]byte(at.String())); err != nil || round != at || !round.Foreign() || at.String() != "pane:%1:"+sock {
				return fmt.Errorf("foreign address %q reads back as %+v, %v", at, round, err)
			}
			for name, err := range map[string]error{"Ring": h.Ring(at, seat), "Kill": h.Kill(at, seat), "Notify": h.Notify(at, "x"), "Type": h.Can().Type(at, seat, []byte("y"))} {
				if !errors.Is(err, ErrForeign) {
					return fmt.Errorf("%s of a foreign pane = %v, want ErrForeign", name, err)
				}
			}
			if _, err := h.Spawn(at, "/", "/t", []string{"x"}); !errors.Is(err, ErrForeign) {
				return fmt.Errorf("Spawn under a foreign address = %v, want ErrForeign", err)
			}
			tx := h.(*tmux)
			run := tx.run
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if a[3] == "list-panes" {
					return []byte("%0 0 10 %0\n%1 0 11 %1\n"), nil
				}
				return out, err
			}
			tx.fg = func(pid int) (proc.Ident, error) { return proc.Ident{PID: pid + 88, Program: "claude"}, nil }
			if id, err := h.Can().Foreground(at); err != nil || id.PID != 99 {
				return fmt.Errorf("Foreground = %+v, %v", id, err)
			}
			if _, err := h.Can().Foreground(ForeignAddr("%9:" + sock)); !errors.Is(err, ErrGone) {
				return fmt.Errorf("Foreground of a closed pane = %v, want ErrGone", err)
			}
			if err := h.Can().Close(at, proc.Ident{PID: 98, Program: "claude"}); !errors.Is(err, ErrMismatch) {
				return fmt.Errorf("Close of a pane another process holds = %v, want ErrMismatch", err)
			}
			if err := h.Can().Close(at, proc.Ident{PID: 99, Program: "claude"}); err != nil {
				return fmt.Errorf("Close = %v", err)
			}
			// A pane tagged or respawned between the read and the kill: tmux leaves it open.
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				switch a[3] {
				case "list-panes":
					return []byte("%0 0 10 %0\n%1 0 11 %1\n"), nil
				case "if-shell":
					return []byte("munsu-close-mismatch\n"), nil
				}
				return out, err
			}
			if err := h.Can().Close(at, proc.Ident{PID: 99, Program: "claude"}); !errors.Is(err, ErrMismatch) {
				return fmt.Errorf("Close of a pane tmux no longer matches = %v, want ErrMismatch", err)
			}
			got, err := h.AttachCmd(at, seat)
			if want := shellJoin([]string{tmuxBin, "-S", sock, "select-window", "-t", "%1"}) + " && " + shellJoin([]string{tmuxBin, "-S", sock, "attach-session", "-t", "%1"}); err != nil || got != want {
				return fmt.Errorf("AttachCmd = %q, %v; want %q", got, err, want)
			}
			return nil
		}, [][]string{foreignT, foreignT, foreignT, foreignT, closeIf, foreignT, closeIf, foreignT}},
		{"herdr", func(h Host) error {
			if _, err := h.Read(ForeignAddr("w1:p1"), seat, 3); !errors.Is(err, ErrForeign) || h.Can().Panes != nil {
				return fmt.Errorf("herdr Read of a foreign pane = %v, Panes %v; want ErrForeign and no listing", err, h.Can().Panes != nil)
			}
			return nil
		}, nil},
		{"rex", func(h Host) error {
			if err := h.Kill(ForeignAddr("b1"), seat); !errors.Is(err, ErrForeign) || h.Can().Foreground != nil {
				return fmt.Errorf("rex Kill of a foreign pane = %v; want ErrForeign and no Foreground", err)
			}
			return nil
		}, nil},
		// A Read after Alive reads the pane Alive found, with no second listing; a pane that no
		// longer holds the seat's tag is listed again, and one tmux cannot find reads gone.
		{"tmux", func(h Host) error {
			tx, live := h.(*tmux), proc.Ident{PID: seat.PID, Program: "claude"}
			tx.probe = func(int) (proc.Ident, error) { return live, nil }
			if h.Alive(seatAt, live) != proc.Alive {
				return errors.New("not alive")
			}
			if s, err := h.Read(seatAt, seat, 3); err != nil || s.Visible != 4 {
				return fmt.Errorf("Read = %+v, %v", s, err)
			}
			run, moved := tx.run, true
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				if a[3] == "display-message" && moved {
					moved = false
					return []byte("6 other\n"), nil
				}
				return run(tty, a...)
			}
			if _, err := h.Read(seatAt, seat, 3); err != nil {
				return err
			}
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				if a[3] == "display-message" {
					return nil, failed("tmux -S", 1, "can't find pane: %7")
				}
				return run(tty, a...)
			}
			if _, err := h.Read(seatAt, seat, 3); !errors.Is(err, ErrGone) {
				return fmt.Errorf("Read of a pane tmux cannot find = %v, want ErrGone", err)
			}
			return nil
		}, [][]string{resolveT, readT, resolveT, readT, resolveT}},
		{"tmux", func(h Host) error { _, err := h.Can().ReadJoined(seatAt, seat, 3); return err }, [][]string{resolveT,
			tm("capture-pane", "-p", "-t", "%7", "-S", "-3", "-J")}},
		{"herdr", func(h Host) error { _, err := h.Read(seatAt, seat, 3); return err }, append(resolveH,
			[]string{"herdr", "pane", "read", "w9:p2", "--source", "visible"})},
		// Type sends each byte as hex, so tmux parses no key name, in one call that checks the pane
		// is alive; View takes the geometry, cursor and colored capture in one call.
		{"tmux", func(h Host) error { return h.Can().Type(seatAt, seat, []byte("a\x03\x1b[A")) }, [][]string{resolveT,
			tm("if-shell", "-F", "-t", "%7", "#{pane_dead}", "display-message -p munsu-type-dead", "send-keys -H -t %7 61 03 1b 5b 41")}},
		// Input over a chunk goes in order, a call a chunk, each checking the pane is alive, so no
		// call outgrows what tmux takes.
		{"tmux", func(h Host) error {
			return h.Can().Type(seatAt, seat, append(bytes.Repeat([]byte("a"), typeChunk), 'b'))
		}, [][]string{resolveT,
			tm("if-shell", "-F", "-t", "%7", "#{pane_dead}", "display-message -p munsu-type-dead", "send-keys -H -t %7"+strings.Repeat(" 61", typeChunk)),
			tm("if-shell", "-F", "-t", "%7", "#{pane_dead}", "display-message -p munsu-type-dead", "send-keys -H -t %7 62")}},
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			run := tx.run
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if a[3] == "display-message" {
					return []byte("6 80 2 5 1 0 " + seatTag + "\n\x1b[31mred\x1b[0m\x1b]0;title\x07\x1b[2J ok\n\n"), nil
				}
				return out, err
			}
			v, err := h.Can().View(seatAt, seat, 3)
			if want := (View{Lines: []string{"\x1b[31mred\x1b[0m ok", ""}, Rows: 6, Cols: 80, CursorX: 2, CursorY: 5}); err != nil || !reflect.DeepEqual(v, want) {
				return fmt.Errorf("View = %#v, %v; want %#v", v, err, want)
			}
			return nil
		}, [][]string{resolveT, tm("display-message", "-p", "-t", "%7", "#{pane_height} #{pane_width} #{cursor_x} #{cursor_y} #{cursor_flag} #{pane_dead} #{@munsu_seat}", ";",
			"capture-pane", "-p", "-t", "%7", "-e", "-S", "-3")}},
		// A read-only client makes tmux refuse send-keys: the bytes are pasted unsanitized, a
		// trailing ";" escaped; a NUL cannot be pasted. A pane dead at the listing, or in the
		// call itself, types nothing.
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			run := tx.run
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				if a[3] == "if-shell" {
					return nil, &callError{a, errors.New("exit status 1"), "client is read-only"}
				}
				return out, err
			}
			if err := h.Can().Type(seatAt, seat, []byte("ls;")); err != nil {
				return err
			}
			if err := h.Can().Type(seatAt, seat, []byte{'a', 0}); err == nil || !strings.Contains(err.Error(), "NUL") {
				return fmt.Errorf("Type of a NUL past a read-only client = %v, want a refusal of it", err)
			}
			return nil
		}, [][]string{resolveT, tm("if-shell", "-F", "-t", "%7", "#{pane_dead}", "display-message -p munsu-type-dead", "send-keys -H -t %7 6c 73 3b"),
			tm("set-buffer", "-b", "munsu-type-%7", "--", "ls\\;", ";", "if-shell", "-F", "-t", "%7", "#{pane_dead}",
				"delete-buffer -b munsu-type-%7 ; display-message -p munsu-type-dead", "paste-buffer -S -r -d -b munsu-type-%7 -t %7"),
			resolveT, tm("if-shell", "-F", "-t", "%7", "#{pane_dead}", "display-message -p munsu-type-dead", "send-keys -H -t %7 61 00")}},
		{"tmux", func(h Host) error {
			tx := h.(*tmux)
			run, listed := tx.run, false
			tx.run = func(tty bool, a ...string) ([]byte, error) {
				out, err := run(tty, a...)
				switch {
				case a[3] == "list-panes" && !listed:
					listed = true
					return []byte("%7 1  " + seatTag + "\n"), nil
				case a[3] == "if-shell":
					return []byte("munsu-type-dead\n"), nil
				}
				return out, err
			}
			for range 2 {
				if err := h.Can().Type(seatAt, seat, []byte("x")); !errors.Is(err, proc.ErrNoProcess) {
					return fmt.Errorf("Type into a dead pane = %v, want ErrNoProcess", err)
				}
			}
			return nil
		}, [][]string{resolveT, resolveT, tm("if-shell", "-F", "-t", "%7", "#{pane_dead}", "display-message -p munsu-type-dead", "send-keys -H -t %7 78")}},
		// herdr sends text as one argument's bytes and a NUL, which no argument holds, as ctrl+@.
		{"herdr", func(h Host) error { return h.Can().Type(seatAt, seat, []byte("a\x1b[A\x00b")) }, append(slices.Clone(resolveH),
			[]string{"herdr", "pane", "send-text", "w9:p2", "a\x1b[A"}, []string{"herdr", "pane", "send-keys", "w9:p2", "ctrl+@"},
			[]string{"herdr", "pane", "send-text", "w9:p2", "b"})},
		{"herdr", func(h Host) error {
			v, err := h.Can().View(seatAt, seat, 3)
			if want := (View{Lines: []string{"ok", "> "}, Rows: 2, CursorY: -1}); err != nil || !reflect.DeepEqual(v, want) {
				return fmt.Errorf("View = %#v, %v; want %#v", v, err, want)
			}
			return nil
		}, append(slices.Clone(resolveH), []string{"herdr", "pane", "read", "w9:p2", "--source", "visible", "--format", "ansi"})},
		{"rex", func(h Host) error { _, err := h.Read(seatAt, seat, 3); return err }, append(resolveR,
			rexCall("b2", "size"), rexCall("b2", "format", `{"format":"vt","max_bytes":1}`), blob(1, 0), rexCall("b2", "size"))},
		{"rex", func(h Host) error { _, err := h.Can().ReadJoined(seatAt, seat, 3); return err }, append(resolveR,
			rexCall("b2", "size"), rexCall("b2", "format", `{"format":"text","max_bytes":1,"trim":true,"unwrap":true}`), blob(2, 0))},
		// Output over one reply is read from its last reply's worth, without the line the cut
		// split. The cut moves on to a character boundary, else the read's length misses the
		// total: past the 2 stray bytes of a 3-byte character, a real U+FFFD, or the 3 stray bytes
		// of a 4-byte one and a real U+FFFD.
		{"rex", readLong("─", false, ""), nil},
		{"rex", readLong("😀�", false, ""), nil},
		{"rex", func(h Host) error {
			serve(h, long("y�", "\n", rexOutput[2]), false)
			if l, err := h.Can().ReadJoined(seatAt, seat, 3); err != nil || !slices.Equal(l, []string{"scrolled", "a", "b", "c", "d"}) {
				return fmt.Errorf("ReadJoined = %q, %v; want the tail without its cut line", l, err)
			}
			return nil
		}, nil},
		// No boundary within rexSteps bytes of the cut, or a tail that ends short of the output's
		// total, fails the read.
		{"rex", readLong("y���", false, "no character starts within 8 bytes"), nil},
		{"rex", readLong("─", true, "not its 1000000"), nil},
		{"tmux", func(h Host) error { return h.Notify(seatAt, "50# done") }, [][]string{resolveT,
			tm("display-message", "-t", "%7", "--", "50## done")}},
		{"herdr", func(h Host) error { return h.Notify(LeadAddr("w9:p2"), "50# done") }, [][]string{{"herdr", "pane", "list"},
			{"herdr", "notification", "show", "munsu", "--body", "50# done"}}},
		// A rex lead's Notify is a desktop notification: nothing is written or keyed to its block.
		{"rex", func(h Host) error { return h.Notify(LeadAddr("b7"), "50# done") }, [][]string{rexArgs("block", "inspect", "b7", "--json"), notice}},
		{"tmux", func(h Host) error { return h.Attach(seatAt, seat) }, [][]string{resolveT,
			tm("select-window", "-t", "%7"), tm("attach-session", "-t", "%7")}},
		{"herdr", func(h Host) error { return h.Attach(seatAt, seat) }, append(resolveH,
			[]string{"herdr", "tab", "focus", "w9:t3"})},
		{"rex", func(h Host) error { return h.Attach(seatAt, seat) }, append(resolveR,
			rexArgs("focus", "-s", "s9", "b2"), rexArgs("do", "session.select", "session_id=s9", "window_id=w2"))},
		{"rex", attachCmd("rex -S unix:///h/rex.sock --autostart=false focus -s s9 b2 && rex -S unix:///h/rex.sock --autostart=false do session.select session_id=s9 window_id=w2"), resolveR},
		{"tmux", attachCmd("'" + tmuxBin + "' -S '/h/my home,1/.munsu/tmux.sock' select-window -t %7 && '" + tmuxBin + "' -S '/h/my home,1/.munsu/tmux.sock' attach-session -t %7"), [][]string{resolveT}},
		{"herdr", attachCmd("herdr tab focus w9:t3"), resolveH},
		{"herdr", func(h Host) error {
			if got, err := h.Can().Husks(seatAt, seat); err != nil || !slices.Equal(got, []string{"herdr tab focus w9:t5"}) {
				return fmt.Errorf("Husks = %q, %v; want only the husk w9:p5's tab", got, err)
			}
			return nil
		}, resolveH},
		{"tmux", func(h Host) error { _, err := h.PanePID(seatAt, seat); return err }, [][]string{resolveT}},
		{"herdr", func(h Host) error { _, err := h.PanePID(seatAt, seat); return err }, resolveH},
		{"rex", func(h Host) error { _, err := h.PanePID(seatAt, seat); return err }, resolveR},
		{"tmux", func(h Host) error { return h.Ring(LeadAddr("ab12:"+sock), proc.Ident{}) }, [][]string{
			{tmuxBin, "-S", sock, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{@munsu_lead}"},
			append([]string{tmuxBin, "-S", sock}, clients...), append([]string{tmuxBin, "-S", sock}, ring(Doorbell)...), append([]string{tmuxBin, "-S", sock}, ring("\n")...)}},
		{"herdr", func(h Host) error { return h.Ring(LeadAddr("w9:p2"), proc.Ident{}) }, [][]string{
			{"herdr", "pane", "list"}, {"herdr", "pane", "run", "w9:p2", Doorbell}}},
		// herdr reads the screen of a lead whose agent it reads idle or done, unscrolled, and rings
		// it once that agent's adapter proves its composer empty; any other agent state holds
		// before the screen read, and herdr's agent_blocked on the send types nothing. A timeout
		// whose own text holds herdr's code is no answer of herdr's.
		{"herdr", func(h Host) error {
			lr := h.Can()
			for _, r := range [][2]string{{"w9:p1", "herdr reads its agent working"}, {"w9:p4", "herdr reads its agent blocked"},
				{"w9:p0", "herdr recognizes no agent in it"}, {"w9:p6", "herdr recognizes no agent in it"}} {
				if l, err := lr.LeadRead(LeadAddr(r[0])); err != nil || l.Held != r[1] {
					return fmt.Errorf("LeadRead %s = %+v, %v; want held %q", r[0], l, err, r[1])
				}
			}
			if l, err := lr.LeadRead(LeadAddr("w9:p9")); err == nil || !answered(err, "pane_not_found") {
				return fmt.Errorf("LeadRead of a gone pane = %+v, %v; want herdr's error", l, err)
			}
			if l, err := lr.LeadRead(LeadAddr(hungLead)); err == nil || !strings.Contains(err.Error(), "did not answer") {
				return fmt.Errorf("LeadRead of a lead whose agent get timed out = %+v, %v; want the timeout", l, err)
			}
			idle, err := lr.LeadRead(LeadAddr("w9:p2"))
			done, derr := lr.LeadRead(LeadAddr("w9:p3"))
			for _, l := range []LeadScreen{idle, done} {
				if err != nil || derr != nil || l.Held != "" || !slices.Equal(l.Lines, []string{"ok", ">"}) {
					return fmt.Errorf("LeadRead idle = %+v, %v; done = %+v, %v; want both unheld with the visible lines", idle, err, done, derr)
				}
			}
			// A draft, an agent with no adapter, and an adapter without herdr_empty prove nothing.
			for _, r := range [][2]string{{"w9:p10", "its composer is not proven empty"}, {"w9:p7", "no adapter of its agent nosuch"},
				{"w9:p8", "its composer is not proven empty"}} {
				if l, err := lr.LeadRead(LeadAddr(r[0])); err != nil || l.Held != r[1] {
					return fmt.Errorf("LeadRead %s = %+v, %v; want held %q", r[0], l, err, r[1])
				}
			}
			if l, err := lr.LeadRead(LeadAddr("w9:p5")); err != nil || l.Held != "a viewer has scrolled it" {
				return fmt.Errorf("LeadRead of a pane scrolled up = %+v, %v; want it held", l, err)
			}
			if err := lr.LeadRing(LeadAddr("w9:p2"), idle); err != nil {
				return err
			}
			if err := lr.LeadRing(LeadAddr("w9:p3"), done); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("LeadRing on agent_blocked = %v, want ErrHeld", err)
			}
			if err := lr.LeadRing(LeadAddr("w9:p3"), idle); !errors.Is(err, ErrHeld) {
				return fmt.Errorf("LeadRing of another pane's read = %v, want ErrHeld", err)
			}
			return nil
		}, slices.Concat(agentGet("w9:p1", "w9:p4", "w9:p0", "w9:p6", "w9:p9", hungLead), leadReadH("w9:p2"), leadReadH("w9:p3"),
			leadReadH("w9:p10"), leadReadH("w9:p7"), leadReadH("w9:p8"), leadReadH("w9:p5"),
			[][]string{{"herdr", "agent", "prompt", "w9:p2", Doorbell}, {"herdr", "agent", "prompt", "w9:p3", Doorbell}})},
		// A viewer scrolls during the read, so only the second offset moves; then one scrolled
		// before it returns to the bottom, so only the first does; then herdr answers with no
		// offset.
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
				if l, err := h.Can().LeadRead(LeadAddr("w9:p2")); err != nil || l.Held != "a viewer has scrolled it" {
					return fmt.Errorf("LeadRead of a pane scrolled %s the read = %+v, %v; want it held", when, l, err)
				}
			}
			if l, err := h.Can().LeadRead(LeadAddr("w9:p2")); err == nil || !strings.Contains(err.Error(), "no scroll offset") {
				return fmt.Errorf("LeadRead with no scroll offset = %+v, %v; want an error", l, err)
			}
			return nil
		}, slices.Concat(leadReadH("w9:p2"), leadReadH("w9:p2"), leadReadH("w9:p2")[:2])},
		{"herdr", func(h Host) error { return h.Can().Report(seatAt, seat, "needs you: trust_gate", "40%") }, append(resolveH,
			[]string{"herdr", "pane", "report-metadata", "w9:p2", "--source", "munsu", "--token", "summary=needs you: trust_gate", "--token", "progress=40%"})},
		{"herdr", func(h Host) error { return h.Can().Report(seatAt, seat, "", "") }, append(resolveH,
			[]string{"herdr", "pane", "report-metadata", "w9:p2", "--source", "munsu", "--clear-token", "summary", "--clear-token", "progress"})},
		{"herdr", func(h Host) error { return h.Can().ReportNeeds("2 need you") }, [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "report-metadata", "w9", "--source", "munsu", "--token", "summary=2 need you"}}},
		{"herdr", func(h Host) error { return h.Can().ReportNeeds("") }, [][]string{{"herdr", "workspace", "list"},
			{"herdr", "workspace", "report-metadata", "w9", "--source", "munsu", "--clear-token", "summary"}}},
	}
	// Only herdr rings a lead; RingsLead, which needs no open host, says what each host's Can does.
	// Every host types into a seat and views it.
	for _, kind := range Hosts {
		h, _ := fakeHost(t, kind, 4242, nil, nil, nil)
		if c := h.Can(); (c.LeadRead != nil) != (kind == Herdr) || (c.LeadRing != nil) != (kind == Herdr) || RingsLead(kind) != (kind == Herdr) {
			t.Errorf("%s: LeadRead %v, RingsLead %v; a lead is rung only on herdr, and gets Notify alone elsewhere", kind, c.LeadRead != nil, RingsLead(kind))
		}
		if c := h.Can(); c.Type == nil || c.View == nil {
			t.Errorf("%s: Type %v, View %v; want both", kind, c.Type != nil, c.View != nil)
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
		if r.want != nil && !reflect.DeepEqual(f.calls, r.want) {
			t.Errorf("row %d %s calls:\n got %q\nwant %q", i, r.kind, f.calls, r.want)
		}
		var tty []int
		if r.want != nil && r.want[len(r.want)-1][3] == "attach-session" {
			tty = []int{len(r.want) - 1}
		}
		if !reflect.DeepEqual(f.tty, tty) {
			t.Errorf("row %d %s: terminal handed over on calls %v, want %v", i, r.kind, f.tty, tty)
		}
	}
}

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
		c := h.Can()
		if (c.Report != nil || c.ReportNeeds != nil) != (r.kind == "herdr") {
			t.Fatalf("%s: a sidebar %v", r.name, c.Report != nil)
		}
		var err error
		if r.kind == "herdr" {
			err = c.ReportNeeds("1 need you")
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
		got, err := h.Read(seatAt, proc.Ident{PID: 1}, 3)
		if err != nil || !reflect.DeepEqual(got.Lines, want) || !reflect.DeepEqual(got.Shown(), []string{"a", "b", "c", "d"}) {
			t.Errorf("%s Read = %q shown %q, %v; want %q without the blank tail, shown without scrollback", kind, got.Lines, got.Shown(), err, want)
		}
	}
	// -J keeps trailing spaces, which ReadJoined trims.
	for _, kind := range []string{"tmux", "rex"} {
		h, _ := fakeHost(t, kind, 1, nil, nil, nil)
		if got, err := h.Can().ReadJoined(seatAt, proc.Ident{PID: 1}, 3); err != nil || !reflect.DeepEqual(got, []string{"scrolled", "a", "b", "c", "d"}) {
			t.Errorf("%s ReadJoined = %q, %v; want the lines without trailing spaces", kind, got, err)
		}
	}
	// A rex vt row keeps its blank cells as spaces; any escape but SGR, an erase, a move right and
	// OSC 8 fails the read rather than misplace what follows or reach a viewer's terminal.
	for in, want := range map[string]string{"\x1b[3Cx\x1b[C y  ": "   x  y", "a\x1b[48;5;2m\x1b[78X\x1b[78Cb": "a" + strings.Repeat(" ", 78) + "b", "\x1b[38;2;1;2;3mz\x1b[0m": "z", "": ""} {
		if got, err := vtRow(in, false); err != nil || got != want {
			t.Errorf("vtRow(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"\x1b[2Jx", "a\tb", "\x1b]0;title\x07", "a\rb"} {
		if got, err := vtRow(bad, true); err == nil {
			t.Errorf("vtRow(%q) = %q; want an error", bad, got)
		}
	}
}

// TestSpawn: the seat server reads the Human's own tmux config (no -f).
func TestSpawn(t *testing.T) {
	const bin = "/opt/tmux bin/tmux"
	argv := []string{"/opt/my bin/munsu", "exec-seat", "t1", "soldier-1"}
	kept := append([]string{"/bin/sh", "-c", `"$0" -S "$1" set-option -p -t "$TMUX_PANE" remain-on-exit on && "$0" -S "$1" set-option -p -t "$TMUX_PANE" remain-on-exit-format "" && "$0" -S "$1" pipe-pane -t "$TMUX_PANE" "$2" && shift 2 && exec "$@"`,
		bin, seatSock, `exec /usr/bin/head -c 67108864 >> '/h/it'\''s ##1/transcript'`}, argv...)
	tm := func(a ...string) []string { return append([]string{bin, "-S", seatSock}, a...) }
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
		{"a live pane under the tag is left alone and refused", "%3 0 77 " + seatTag + "\n", nil, [][]string{resolveT}, "tmux pane %3, pid 77, still runs under seat"},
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
		pid, err := (&tmux{deps: deps{run: f.run}, bin: bin, sock: seatSock}).Spawn(seatAt, "/w", "/h/it's #1/transcript", argv)
		if r.err == "" && (err != nil || pid != 88) || r.err != "" && (err == nil || !strings.Contains(err.Error(), r.err)) {
			t.Fatalf("tmux %s: pid %d, %v", r.name, pid, err)
		}
		if !reflect.DeepEqual(f.calls, r.want) {
			t.Errorf("tmux %s calls:\n got %q\nwant %q", r.name, f.calls, r.want)
		}
	}
}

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
		{"herdr", "an unreadable record refuses", "\x00{", "; once no munsu seat runs, remove it", nil, "", "", ""},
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
						return "", failed("herdr tab", 1, `{"error":{"code":"`+r.code+`","message":"workspace w9 not found"},"id":"cli:tab:create"}`)
					}
					return `{"result":{"root_pane":{"pane_id":"w9:p4","workspace_id":"w9","tab_id":"w9:t4"}}}`, nil
				}
				return `{}`, nil
			}
			gone := failed("rex -S", 3, `Error: session target "s7" not found`)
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
						return "", failed("rex -S", 1, "Error: rename refused")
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
				h = &herdr{deps{run: f.run, env: func(k string) string { return map[string]string{"PATH": "/lead bin:/usr/bin"}[k] }}, rec, ""}
			}
			pid, err := h.Spawn(seatAt, "/w", "/h/transcript", argv)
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
				[]string{"herdr", "pane", "process-info", "--pane", r.pane}, []string{"herdr", "pane", "run", r.pane, "exec env 'PATH=/lead bin:/usr/bin' '/opt/my bin/munsu' exec-seat t1 soldier-1"})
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
	t.Run("concurrent record.own preserves every server entry", func(t *testing.T) {
		rec := herdrRecord(filepath.Join(t.TempDir(), "herdr.yaml"))
		const workers = 12
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs <- rec.own(fmt.Sprintf("/srv-%d.sock", i), fmt.Sprintf("w%d", i))
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("record.own: %v", err)
			}
		}
		o, err := rec.read()
		if err != nil || len(o.Owned) != workers {
			t.Fatalf("record = %d entries, %v; want %d", len(o.Owned), err, workers)
		}
		for i := range workers {
			srv, want := fmt.Sprintf("/srv-%d.sock", i), fmt.Sprintf("w%d", i)
			if got, err := rec.lookup(srv); err != nil || got != want {
				t.Fatalf("lookup(%q) = %q, %v; want %q", srv, got, err, want)
			}
		}
	})
}

func TestAdopt(t *testing.T) {
	sock := "/tmp/tmux-501/default"
	inTmux := map[string]string{"TMUX": sock + ",123,0", "TMUX_PANE": "%3"}
	// The caller runs below pid 77 alone.
	within := func(pid int) (bool, error) { return pid == 77, nil }
	for _, existing := range []string{"", "ab12"} {
		f := &fake{reply: func(a []string) (string, error) {
			if a[3] == "display-message" {
				return "77 " + existing + "\n", nil
			}
			return "", nil
		}}
		tag, err := (&tmux{deps: deps{run: f.run, within: within, env: func(k string) string { return inTmux[k] }}, bin: tmuxBin}).Adopt()
		if err != nil {
			t.Fatal(err)
		}
		v, gotSock, _ := strings.Cut(tag.id, ":")
		if !tag.lead || gotSock != sock || (existing != "" && v != existing) || (existing == "" && len(v) != 8) {
			t.Errorf("existing %q: tag %q", existing, tag)
		}
		if f.calls[0][0] != tmuxBin {
			t.Errorf("existing %q: first call %q", existing, f.calls[0])
		}
		if set := f.last(); (existing == "") != (set[3] == "set-option") || (existing == "" && !reflect.DeepEqual(set,
			[]string{tmuxBin, "-S", sock, "set-option", "-p", "-t", "%3", "@munsu_lead", v})) {
			t.Errorf("existing %q: last call %q", existing, set)
		}
	}
	// The env names a live pane on each host, as a daemon started in one hands it on: only the pane
	// above the caller is its own, and an unproven one is left untagged. A pid or a process table
	// that cannot be read proves nothing.
	named := map[string]string{"TMUX": sock + ",123,0", "TMUX_PANE": "%3", "HERDR_PANE_ID": "w1:p4", "REX_BLOCK": "block:b4"}
	for _, c := range []struct {
		name, pid string
		table     error
		own       bool
	}{{"the caller's pane", "77", nil, true}, {"another live pane", "78", nil, false}, {"a pane with no pid", "", nil, false}, {"no process table", "77", errors.New("ps"), false}} {
		f := &fake{reply: func(a []string) (string, error) {
			pid := cmp.Or(c.pid, "null")
			switch {
			case slices.Contains(a, "display-message"):
				return c.pid + " \n", nil
			case slices.Contains(a, "process-info"):
				return `{"result":{"process_info":{"shell_pid":` + pid + `}}}`, nil
			case slices.Contains(a, "inspect"):
				return `{"session_id":"s9","block":{"block_id":"block:b4"}}`, nil
			case slices.Contains(a, "process") && c.pid == "":
				return "{}", nil
			case slices.Contains(a, "process"):
				return `{"child":{"pid":` + pid + `}}`, nil
			}
			return "", nil
		}}
		d := deps{run: f.run, env: func(k string) string { return named[k] }, within: func(pid int) (bool, error) { return pid == 77 && c.table == nil, c.table }}
		for _, h := range []Host{&tmux{deps: d, bin: tmuxBin}, &herdr{deps: d}, &rex{deps: d, server: rexSrv}} {
			f.calls = nil
			at, err := h.Adopt()
			if c.own != (err == nil && at.lead) || !c.own && (!errors.Is(err, ErrNoPane) || !at.IsZero()) {
				t.Errorf("%s: %T Adopt = %q, %v", c.name, h, at, err)
			}
			if set := slices.ContainsFunc(f.calls, func(a []string) bool { return slices.Contains(a, "set-option") }); set && !c.own {
				t.Errorf("%s: %T tagged it: %q", c.name, h, f.calls)
			}
		}
	}
	tag := LeadAddr("w1:p4")
	// task.yaml records an address as its text, a lead's as "lead:<id>", and reads it back; an
	// empty one is left out.
	type rec struct {
		Lead Addr `yaml:"lead,omitempty"`
	}
	for _, r := range []struct {
		at   Addr
		yaml string
	}{{tag, "lead: lead:w1:p4\n"}, {LeadAddr("ab12:/tmp/tmux-501/default"), "lead: lead:ab12:/tmp/tmux-501/default\n"}, {seatAt, "lead: t1/soldier-1\n"}, {Addr{}, "{}\n"}} {
		var back rec
		data, err := yaml.Marshal(rec{r.at})
		if err == nil {
			err = yaml.Unmarshal(data, &back)
		}
		if err != nil || string(data) != r.yaml || back.Lead != r.at {
			t.Errorf("%v: yaml %q, read back %v, %v; want %q", r.at, data, back.Lead, err, r.yaml)
		}
	}
	// rex adopts the block REX_BLOCK names only once its server answers with that block's id: an
	// id it does not know, or a short name it resolves to another id, leaves the lead inbox-only.
	for blk, want := range map[string]Addr{"block:b4": LeadAddr("block:b4"), "block:gone": {}, "b4": {}} {
		calls := [][]string{rexArgs("block", "inspect", blk, "--json")}
		if blk != "block:gone" {
			calls = append(calls, rexCall("block:b4", "process"))
		}
		f := &fake{reply: func(a []string) (string, error) {
			if a[5] == "call" {
				return `{"child":{"pid":77}}`, nil
			}
			if a[6] == "block:gone" {
				return "", failed("rex -S", 3, `Error: block target "block:gone" not found`)
			}
			return `{"session_id":"s9","block":{"block_id":"block:` + strings.TrimPrefix(a[6], "block:") + `"}}`, nil
		}}
		tag, err := (&rex{deps: deps{run: f.run, within: within, env: func(string) string { return blk }}, server: rexSrv}).Adopt()
		if tag != want || want.IsZero() != errors.Is(err, ErrNoPane) || !reflect.DeepEqual(f.calls, calls) {
			t.Errorf("rex Adopt with REX_BLOCK %q = %q, %v after %q; want %q", blk, tag, err, f.calls, want)
		}
	}
	for _, env := range []map[string]string{{}, {"TMUX_PANE": "%3"}, {"TMUX": sock + ",123,0"}} {
		d := deps{env: func(k string) string { return env[k] }}
		for _, h := range []Host{&tmux{deps: d, bin: "tmux"}, &herdr{deps: d}, &rex{deps: d}} {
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
		{"rex without REX_SERVER blocks", "rex", both, "/h", "", "rex needs REX_SERVER, the Rex server its seats run on; run munsu from a Rex terminal", nil},
		{"rex with REX_SERVER allows", "rex", both, "/h", rexSrv, "", &rex{}},
		{"unknown host blocks", "zellij", both, "/h", "", `unknown pane host "zellij"`, nil},
		{"binary found only through a relative PATH entry blocks with its reason", "tmux", ".", "/h", "", "cannot run executable found relative to current directory", nil},
		{"home whose tmux socket is one byte over the limit blocks", "tmux", both, home(limit + 1), "", "home path too long for a tmux socket; use a shorter home", nil},
		{"home whose tmux socket is at the limit allows", "tmux", both, home(limit), "", "", &tmux{}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			t.Chdir(both)
			t.Setenv("PATH", r.path)
			t.Setenv("REX_SERVER", r.server)
			home := store.Home{Root: r.home}
			h, err := New(r.host, home)
			if r.refusal == "" && (err != nil || reflect.TypeOf(h) != reflect.TypeOf(r.want)) ||
				r.refusal != "" && (err == nil || !strings.Contains(err.Error(), r.refusal)) {
				t.Fatalf("New(%q) = %T, %v; want %T, %q", r.host, h, err, r.want, r.refusal)
			}
			if tm, ok := h.(*tmux); ok && tm.sock != home.TmuxSock() {
				t.Fatalf("tmux seat socket %q, want it in home %q", tm.sock, r.home)
			}
			if rx, ok := h.(*rex); ok && (rx.server != r.server || rx.record.path != home.RexRecord()) {
				t.Fatalf("rex on %q with record %q, want %q and the record in home %q", rx.server, rx.record.path, r.server, r.home)
			}
			if errors.Is(err, ErrNotInstalled) != strings.HasPrefix(r.name, "missing") {
				t.Fatalf("New(%q) = %v; ErrNotInstalled only for a missing binary", r.host, err)
			}
		})
	}
}

func TestReach(t *testing.T) {
	for _, r := range []struct {
		host, stderr, step string
		want               []string
	}{
		{"rex", "", "", rexArgs("ls", "--json")},
		{"rex", "Error: dial " + rexSrv + ": connection refused", "start Rex", rexArgs("ls", "--json")},
		{"herdr", "", "", []string{"herdr", "workspace", "list"}},
		{"herdr", "no server at /h/herdr.sock", "start herdr", []string{"herdr", "workspace", "list"}},
	} {
		f := &fake{reply: func([]string) (string, error) {
			if r.stderr != "" {
				return "", failed(r.host, 1, r.stderr)
			}
			return "{}", nil
		}}
		h := map[string]Host{"rex": &rex{deps: deps{run: f.run}, server: rexSrv}, "herdr": &herdr{deps: deps{run: f.run}}}[r.host]
		err := h.Can().Reach()
		rf, _ := errors.AsType[*refusal.Refusal](err)
		if (err == nil) != (r.step == "") || err != nil && (rf == nil || !strings.Contains(rf.Step, r.step) || strings.Contains(err.Error(), "/h/")) ||
			!reflect.DeepEqual(f.calls, [][]string{r.want}) {
			t.Errorf("%s answering %q: Reach = %v after %q", r.host, r.stderr, err, f.calls)
		}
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

func TestCallWait(t *testing.T) {
	// Only the hung host waits out a short deadline; the others run under callWait, as every
	// host call does, since the deadline also covers starting the host, which a loaded machine
	// can take most of 2s to do.
	for _, r := range []struct {
		name, script, out, err, stderr string
		wait                           time.Duration
	}{
		{"hung host", "BLOCK echo boom >&2", "", "herdr pane read p1 did not answer within 2s", "", 2 * time.Second},
		{"host that answers", "echo screen", "screen\n", "", "", callWait},
		{"host whose child holds its stdout", "HOLD echo screen", "screen\n", "", "", callWait},
		{"host that fails", "echo out; echo ' boom ' >&2; exit 3", "out\n", "herdr pane: exit status 3: boom", "boom", callWait},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir, script := t.TempDir(), r.script
			if rest, ok := strings.CutPrefix(script, "HOLD "); ok {
				script = testwait.NewHold(t, "").Sh + rest
			} else if rest, ok := strings.CutPrefix(script, "BLOCK "); ok {
				script = rest + "; " + testwait.NewHold(t, "").Block
			}
			if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			start := time.Now()
			out, err := execRun(r.wait)(false, "herdr", "pane", "read", "p1")
			if string(out) != r.out || fmt.Sprint(err) != map[bool]string{true: "<nil>", false: r.err}[r.err == ""] || stderr(err) != r.stderr || time.Since(start) > 5*time.Second {
				t.Fatalf("execRun = %q, %v after %s", out, err, time.Since(start))
			}
		})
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
		if got := tc.host.Can().Terminal; got != tc.want {
			t.Errorf("%s: needs a terminal %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestLeadScreens: a composer proves empty only between its own lines, with no busy or attention
// marker anywhere on the screen. Each built-in's composer and markers prove empty only the idle
// screens of testdata/lead: captures of each harness's lead on tmux, with no SGR, as herdr reads
// a screen drawn in the default style, and claude's on herdr, as herdr's visible read gave them.
// Its markers read needs_input only on its dialogs there.
var testSGR = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)

func TestLeadScreens(t *testing.T) {
	load := func(name string) *harness.Adapter {
		a, err := harness.Load(name, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	screen := func(marker string, above int, blanks int) []string {
		var s []string
		for range 20 {
			s = append(s, "...")
		}
		s = append(s, marker)
		for range above {
			s = append(s, "...")
		}
		for range blanks {
			s = append(s, "   ")
		}
		return s
	}
	box := func(mid ...string) []string {
		return append(append([]string{"● ok", "", "──────────"}, mid...), "──────────", "  ⏵⏵ auto mode on")
	}
	tall := func(top string) []string {
		return append(append([]string{top}, screen("...", 20, 0)...), box("❯")...)
	}
	a := load("claude")
	for _, r := range []struct {
		row    string
		empty  []string
		screen []string
		want   bool
	}{
		{"an empty composer between borders", []string{"─", "❯", "─"}, box("❯"), true},
		{"SGR kept, a reverse-video cursor cell", []string{"─", "❯", "─"}, box("\x1b[2m❯ \x1b[7m \x1b[0m"), true},
		{"a blank composer line", []string{"─", "", "─"}, box(""), true},
		{"a one-line draft", []string{"─", "❯", "─"}, box("❯ keep me"), false},
		{"a wrapped draft", []string{"─", "❯", "─"}, box("❯ keep me and more", "  of it"), false},
		{"ghost text, read with SGR", []string{"─", "❯", "─"}, box("❯ \x1b[2mTry \"fix lint\"\x1b[0m"), false},
		{"a busy line high above", []string{"─", "❯", "─"}, tall("✻ Working… (esc to interrupt)"), false},
		{"an attention marker high above", []string{"─", "❯", "─"}, tall("Yes, I trust this folder"), false},
		{"a quiet line high above", []string{"─", "❯", "─"}, tall("● ok"), true},
		{"a border line with text in it", []string{"─", "❯", "─"}, []string{"── title ──", "❯", "──────────"}, false},
		{"the composer above the bottom 12", []string{"─", "❯", "─"}, append(box("❯"), screen("...", 12, 0)...), false},
		{"no empty markers", nil, box("❯"), false},
	} {
		a.Composer = harness.Composer{Border: "─", HerdrEmpty: r.empty, Busy: []string{"esc to interrupt"}}
		if got := a.EmptyComposer(r.screen); got != r.want {
			t.Errorf("%s: empty %v, want %v", r.row, got, r.want)
		}
	}
	read := func(name string) []string {
		b, err := os.ReadFile(filepath.Join("testdata", "lead", name+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
	adapters := map[string]*harness.Adapter{}
	for _, h := range []string{"claude", "pi", "omp", "codex"} {
		adapters[h] = load(h)
	}
	ghost, running := read("claude-idle"), read("claude-busy-late")
	running[13] = ghost[13]
	boxed, emptied, picker := read("pi-fresh"), read("omp-multi"), append(read("omp-idle"), "  /model   Select model", "  /new     Start a new session")
	asked := read("omp-idle")
	asked[10], asked[11] = "  Always for this session", "  Allow once"
	emptied[13] = "\x1b[38;2;244;76;43m╰─ \x1b[39m"
	boxed[11] = "\x1b[39mzqx draft 7731\x1b[7m \x1b[0m"
	ghost[13] += "\x1b[2mrun the tests\x1b[0m"
	for _, r := range []struct {
		row    string
		screen []string
		herdr  bool
	}{
		{"claude idle after a turn", read("claude-idle"), true},
		{"claude idle, read again", read("claude-idle-2"), true},
		{"claude fresh", read("claude-fresh"), true},
		{"claude 20s after a turn with prompt suggestions on, none shown", read("claude-suggest"), true},
		{"claude ghost text after the prompt", ghost, false},
		{"claude draft", read("claude-draft"), false},
		{"claude wrapped draft", read("claude-wrap"), false},
		{"claude multi-line draft", read("claude-multi"), false},
		{"claude turn running, early", read("claude-busy-early"), false},
		{"claude turn running, late", read("claude-busy-late"), false},
		{"claude turn running, its prompt drawn as when idle", running, false},
		{"claude permission dialog", read("claude-perm"), false},
		{"claude elicitation form", read("claude-elicit-form"), false},
		{"claude elicitation url", read("claude-elicit-url"), false},
		{"claude gone, its shell", read("claude-shell"), false},
		{"pi idle after a turn", read("pi-idle"), true},
		{"pi idle, read again", read("pi-idle-2"), true},
		{"pi fresh under an update box", read("pi-fresh"), true},
		{"pi has no dialog: the gated command ran and pi is idle", read("pi-perm"), true},
		{"pi draft", read("pi-draft"), false},
		{"pi draft under an update box", boxed, false},
		{"pi wrapped draft", read("pi-wrap"), false},
		{"pi multi-line draft", read("pi-multi"), false},
		{"pi turn running, early", read("pi-busy-early"), false},
		{"pi turn running, late", read("pi-busy-late"), false},
		{"pi gone, its last frame above the shell", read("pi-shell"), true},
		{"omp idle after a turn", read("omp-idle"), true},
		{"omp idle, read again", read("omp-idle-2"), true},
		{"omp fresh under an update box", read("omp-fresh"), true},
		{"omp draft", read("omp-draft"), false},
		{"omp wrapped draft", read("omp-wrap"), false},
		{"omp multi-line draft", read("omp-multi"), false},
		{"omp multi-line draft, its first line emptied", emptied, false},
		{"omp picker below an empty composer", picker, false},
		{"omp turn running, early", read("omp-busy-early"), false},
		{"omp turn running, late", read("omp-busy-late"), false},
		{"omp approval dialog", read("omp-perm"), false},
		{"omp approval dialog for a cfg:// change, always for this session", read("omp-cfg"), false},
		{"omp approval dialog's last lines above an empty composer", asked, false},
		{"omp gone, its last frame above the shell", read("omp-shell"), false},
	} {
		plain := make([]string, len(r.screen))
		for i, l := range r.screen {
			plain[i] = testSGR.ReplaceAllString(l, "")
		}
		for h, a := range adapters {
			own := strings.HasPrefix(r.row, h+" ")
			if got := a.EmptyComposer(plain); got != (own && r.herdr) {
				t.Errorf("%s: %s reads it empty on herdr %v, want %v", r.row, h, got, own && r.herdr)
			}
			if code, _ := a.Attention(plain, harness.Window{}); (code == "needs_input") != (own && (r.row == "claude permission dialog" || strings.HasPrefix(r.row, "omp approval dialog") || strings.HasPrefix(r.row, "claude elicitation"))) {
				t.Errorf("%s: %s reads attention %q", r.row, h, code)
			}
		}
	}
	idle := read("claude-herdr-idle")
	at := func(l string) []string { s := slices.Clone(idle); s[41] = l; return s }
	above := func(l1, l2 string) []string { s := slices.Clone(idle); s[38], s[39] = l1, l2; return s }
	for _, r := range []struct {
		row    string
		screen []string
		want   bool
	}{
		{"claude idle after a turn", idle, true},
		{"claude fresh, a placeholder dim after the prompt", read("claude-herdr-fresh"), false},
		{"claude draft", at("❯\u00a0zqx draft 7731\r"), false},
		{"claude ghost text after the prompt", at("❯\u00a0\x1b[0m\x1b[2mrun the tests\x1b[0m\r"), false},
		{"claude turn running, its prompt grey", at("\x1b[0m\x1b[38;2;153;153;153m❯\u00a0\x1b[0m\r"), false},
		{"claude resume dialog above an empty composer", above("    Start a new conversation\r", "  Enter to confirm · Esc to dismiss\r"), false},
		{"claude resume dialog's lines out of order", above("  Enter to confirm · Esc to dismiss\r", "    Start a new conversation\r"), true},
	} {
		for h, a := range adapters {
			if got := a.EmptyComposer(r.screen); got != (h == "claude" && r.want) {
				t.Errorf("herdr's read, %s: %s reads it empty %v, want %v", r.row, h, got, h == "claude" && r.want)
			}
		}
	}
	// quiet_ignore leaves out of the silent hash only the lines that tick while a turn runs. The
	// claude-sleep and claude-list fixtures are frames 006, 052 and 061 of a live tmux capture of
	// a 100s tool call and the list after it; tmux gives a fixture as a seat's tmux read gives it.
	tmux := func(name string) []string {
		s := read(name)
		for i, l := range s {
			s[i] = strings.TrimRight(testSGR.ReplaceAllString(l, ""), " ")
		}
		return s
	}
	with := func(s []string, i int, l string) []string { s = slices.Clone(s); s[i] = l; return s }
	// spaced is s as herdr's read gives it, each line's trailing spaces kept.
	spaced := func(s []string) []string {
		s = slices.Clone(s)
		for i := range s {
			s[i] += " "
		}
		return s
	}
	early, late, list := read("claude-sleep-early"), read("claude-sleep-late"), read("claude-list")
	ended := with(with(with(late, 12, "⏺ Running the sleep script and waiting for it to finish"), 13, "  ⎿  $ sh /tmp/work.XXXXX/ga-sleep.sh"), 14, "")
	omp, ompLate := tmux("omp-busy-early"), tmux("omp-busy-late")
	for _, r := range []struct {
		harness, row string
		a, b         []string
		same         bool
	}{
		{"claude", "a tool call 92s apart, only timers changed", early, late, true},
		{"claude", "a tool call, its spinner drawn as * (claude's other frame table)", early, with(late, 45, strings.Replace(late[45], "✽", "*", 1)), true},
		{"claude", "a tool call off macOS in reduced motion, its ⎿ with a no-break space",
			with(with(with(early, 12, strings.Replace(early[12], "⏺", "●", 1)), 13, strings.Replace(early[13], "⎿  ", "⎿  ", 1)), 45, strings.Replace(early[45], "✻", "●", 1)),
			with(late, 45, strings.Replace(late[45], "✽", "●", 1)), true},
		{"claude", "a tool call, a line outside its timers changed", late, with(late, 10, "⏺ I'll run it now."), false},
		{"claude", "a list streaming, a line in its middle changed", list, with(list, 24, "  40. Dams hold back lakes."), false},
		{"claude", "a timer line with a new line above it", late, slices.Insert(slices.Clone(late), 12, "⏺ Read the script first"), false},
		{"claude", "a tool's header blinking with no timer, after the tool ends", ended, with(ended, 12, "  Running the sleep script and waiting for it to finish"), false},
		{"pi", "a turn running, early and late: its spinner and tool timer changed", tmux("pi-busy-early"), tmux("pi-busy-late"), true},
		{"pi", "a turn running, its lines as herdr gives them, trailing spaces kept", spaced(tmux("pi-busy-early")), spaced(tmux("pi-busy-late")), true},
		{"omp", "a turn running, early with late's status line and tool footer", omp, with(with(omp, 11, ompLate[11]), 14, ompLate[14]), true},
		{"omp", "a turn running, early and late: a task label showed", omp, ompLate, false},
		{"codex", "claude's tool call, no quiet_ignore", early, late, false},
	} {
		a := adapters[r.harness]
		if got := slices.Equal(a.Loud(r.a), a.Loud(r.b)); got != r.same {
			t.Errorf("%s %s: the same to the silent hash %v, want %v", r.harness, r.row, got, r.same)
		}
	}
	if got := adapters["codex"].Loud(early); !slices.Equal(got, early) {
		t.Error("an adapter with no quiet_ignore left out lines")
	}
}

// liveHost is host name on a server of its own under a short temp dir, as the e2e rigs run one:
// tmux on the home's socket, herdr on a private server whose HOME and XDG_CONFIG_HOME, where it
// keeps its session, are the dir's own. It skips without the host on PATH, or in -short.
func liveHost(t *testing.T, name string) (Host, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping live pane host test in -short mode")
	}
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("UNVERIFIED: %s is not on PATH, so nothing here ran on %s", name, name)
	}
	dir, err := os.MkdirTemp("/tmp", "munsu-pane.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	home := store.Home{Root: filepath.Join(dir, "m")}
	if err := os.MkdirAll(home.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	if name == Herdr {
		for k, v := range map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "cfg"), "XDG_STATE_HOME": filepath.Join(dir, "state"),
			"XDG_CACHE_HOME": filepath.Join(dir, "cache"), "HERDR_SOCKET_PATH": filepath.Join(dir, "h.sock"), "HERDR_CONFIG_PATH": filepath.Join(dir, "cfg", "config.toml"), "SHELL": "/bin/sh"} {
			t.Setenv(k, v)
		}
		for _, k := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "HERDR_TAB_ID"} {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
		srv := exec.Command("herdr", "server")
		srv.Dir = dir
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Process.Kill(); srv.Wait() })
		testwait.Until(t, 10*time.Second, 100*time.Millisecond, func() bool {
			return exec.Command("herdr", "workspace", "list").Run() == nil
		}, "an answer from the private herdr server")
	}
	h, err := New(name, home)
	if err != nil {
		t.Fatal(err)
	}
	if name == Tmux {
		t.Cleanup(func() { exec.Command(name, "-S", home.TmuxSock(), "kill-server").Run() })
	}
	return h, dir
}

// TestTypeAndViewLive types every kind of byte a terminal's keys send into a seat pane of a
// real tmux and herdr, and reads it back: the seat's program gets the bytes as typed, and View
// shows the pane's colors. On tmux, an input of 16 KiB, the most one workbench post types,
// arrives whole and in order. A pane whose process exited types nothing.
func TestTypeAndViewLive(t *testing.T) {
	for _, name := range []string{Tmux, Herdr} {
		t.Run(name, func(t *testing.T) {
			h, dir := liveHost(t, name)
			out, big := filepath.Join(dir, "typed"), filepath.Join(dir, "big")
			// The seat prints a red word, then reads 13 raw bytes and records them in hex, then
			// 16 KiB, which it records as they came.
			const want = "61 03 1b 5b 41 7f 09 0d c3 a9 00 3b 7a"
			script := "printf '\\033[31mready\\033[0m\\n'; stty raw -echo; head -c 13 | od -An -tx1 | tr -s ' \\n' ' ' > " + quote(out) +
				"; head -c 16384 > " + quote(big) + ".part && mv " + quote(big) + ".part " + quote(big) + "; exec sleep 60"
			pid, err := h.Spawn(seatAt, dir, filepath.Join(dir, "transcript"), []string{"/bin/sh", "-c", script})
			if err != nil {
				t.Fatal(err)
			}
			var v View
			testwait.Until(t, 15*time.Second, 100*time.Millisecond, func() bool {
				v, err = h.Can().View(seatAt, proc.Ident{PID: pid}, 50)
				s := strings.Join(v.Lines, "\n")
				// tmux keeps the pane's SGR as written; herdr writes red as a 256-color index.
				return err == nil && (strings.Contains(s, "\x1b[31mready") || strings.Contains(s, "\x1b[38;5;1mready"))
			}, "the seat's red word in View; last %q, %v", &v.Lines, &err)
			// The shell's stty runs after its printf; give it the moment before the first byte.
			time.Sleep(300 * time.Millisecond)
			for _, in := range [][]byte{[]byte("a\x03\x1b[A\x7f\t\r"), []byte("é\x00;"), []byte("z")} {
				if err := h.Can().Type(seatAt, proc.Ident{PID: pid}, in); err != nil {
					t.Fatalf("Type %q: %v", in, err)
				}
			}
			var got []byte
			testwait.Until(t, 10*time.Second, 100*time.Millisecond, func() bool {
				got, _ = os.ReadFile(out)
				return strings.TrimSpace(string(got)) == want
			}, "the typed bytes %s; got %q", want, &got)
			if name == Tmux {
				var in []byte
				for i := range 16 << 10 {
					in = append(in, byte(i*7+i/256))
				}
				if err := h.Can().Type(seatAt, proc.Ident{PID: pid}, in); err != nil {
					t.Fatalf("Type of 16 KiB: %v", err)
				}
				testwait.Until(t, 20*time.Second, 100*time.Millisecond, func() bool {
					got, _ = os.ReadFile(big)
					return got != nil
				}, "the 16 KiB typed")
				if !bytes.Equal(got, in) {
					i := 0
					for i < min(len(got), len(in)) && got[i] == in[i] {
						i++
					}
					t.Fatalf("the seat got %d bytes of the 16 KiB typed, the first differing at %d", len(got), i)
				}
				exec.Command("tmux", "-S", filepath.Join(dir, "m", "tmux.sock"), "respawn-pane", "-k", "-t", "munsu:", "true").Run()
				testwait.Until(t, 10*time.Second, 100*time.Millisecond, func() bool {
					return errors.Is(h.Can().Type(seatAt, proc.Ident{PID: pid}, []byte("x")), proc.ErrNoProcess)
				}, "Type into the dead pane to refuse")
				if v, err := h.Can().View(seatAt, proc.Ident{PID: pid}, 50); err != nil || !v.Dead || v.CursorY != -1 {
					t.Errorf("View of the dead pane = %+v, %v; want it dead, with no cursor", v, err)
				}
			}
		})
	}
}

// TestRexViewAndType: a view draws the screen with the cursor only where rex says it is and
// shows it; typing sends the bytes on stdin, and only into the seat's live block.
func TestRexViewAndType(t *testing.T) {
	seat := proc.Ident{PID: 4242}
	// rexSeat is a fake rex whose 2-row seat block has the pid, output and cursor mode given.
	rexSeat := func(pid int, vt string, shown bool) (*rex, *fake, *[]string) {
		h, f := fakeHost(t, "rex", pid, nil, nil, nil)
		r, fed := h.(*rex), []string{}
		r.feed = func(in []byte, a ...string) error {
			fed = append(fed, string(in), strings.Join(a, " "))
			return nil
		}
		reply := f.reply
		f.reply = func(a []string) (string, error) {
			if len(a) > 10 {
				switch a[10] {
				case "size":
					return `{"columns":8,"rows":2}`, nil
				case "format":
					b, err := json.Marshal(map[string]string{"content": vt})
					return string(b), err
				case "modes":
					return fmt.Sprintf(`{"modes":[{"number":25,"ansi":true,"set":true},{"number":25,"set":%v}]}`, shown), nil
				}
			}
			return reply(a)
		}
		return r, f, &fed
	}
	const rows = "old\r\n\x1b]8;;http://x\x1b\\a\x1b]8;;\x07\x1b[41m\x1b[2X\x1b[2Cb\u009b2J\r\nc"
	drawn := []string{"old", "a\x1b[41m\x1b[2X\x1b[2Cb2J", "c"}
	for _, c := range []struct {
		name, vt string
		pid      int
		shown    bool
		x, y     int
		dead     bool
	}{
		{"a shown cursor", rows + "\x1b[2;2H", 4242, true, 1, 1, false},
		{"a cursor with a wrap pending, its cell written again", rows + "\x1b[1;8H\x1b[0mz\x1b[0m", 4242, true, 7, 0, false},
		{"a hidden cursor", rows + "\x1b[2;2H", 4242, false, 0, -1, false},
		{"a cursor off the screen", rows + "\x1b[3;1H", 4242, true, 0, -1, false},
		{"no cursor", rows, 4242, true, 0, -1, false},
		{"a dead block", rows + "\x1b[2;2H", -1, true, 0, -1, true},
	} {
		r, _, _ := rexSeat(c.pid, c.vt, c.shown)
		v, err := r.Can().View(seatAt, seat, 5)
		want := View{Lines: drawn, Rows: 2, Cols: 8, CursorX: c.x, CursorY: c.y, Dead: c.dead}
		if err != nil || !reflect.DeepEqual(v, want) {
			t.Errorf("%s: View = %+v, %v; want %+v", c.name, v, err, want)
		}
	}
	r, _, _ := rexSeat(4242, "a\r\n\x1b[2Jb", true)
	if v, err := r.Can().View(seatAt, seat, 5); err == nil {
		t.Errorf("View of an unexpected sequence = %+v; want an error", v)
	}

	const typed = "--help\x00\x03\x1b[A\ré"
	for _, c := range []struct {
		name  string
		pid   int
		input string
		want  error // nil: the bytes are sent
		why   string
	}{
		{"the seat's live block", 4242, typed, nil, ""},
		{"a dead block", -1, typed, proc.ErrNoProcess, ""},
		{"a block relabelled onto another process", 999, typed, ErrGone, ""},
		{"bytes that are not UTF-8", 4242, "\x1b\xff", nil, "only UTF-8"},
	} {
		r, f, fed := rexSeat(c.pid, "", true)
		err := r.Can().Type(seatAt, seat, []byte(c.input))
		var want []string
		if c.want == nil && c.why == "" {
			want = []string{c.input, strings.Join(rexArgs("send", "-s", "s9", "-b", "b2"), " ")}
		}
		ok := errors.Is(err, c.want)
		if c.why != "" {
			ok = err != nil && strings.Contains(err.Error(), c.why)
		}
		if !ok || !slices.Equal(*fed, want) {
			t.Errorf("%s: Type = %v, sent %q; want %v %q, %q", c.name, err, *fed, c.want, c.why, want)
		}
		if slices.ContainsFunc(f.calls, func(a []string) bool { return strings.Contains(strings.Join(a, " "), "--help") }) {
			t.Errorf("%s: the input is in an argv: %q", c.name, f.calls)
		}
	}
}
