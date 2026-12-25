package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

// reaches checks that live host's server answers Reach, that the server key names at dead does not,
// and that neither call makes a record.
func reaches(t *testing.T, live pane.Host, name, home, key, dead string) {
	t.Helper()
	if err := live.Can().Reach(); err != nil {
		t.Fatalf("Reach of the live %s server: %v", name, err)
	}
	old := os.Getenv(key)
	noErr(t, os.Setenv(key, dead))
	defer os.Setenv(key, old)
	gone, err := pane.New(name, munsuOf(home))
	noErr(t, err)
	if err := gone.Can().Reach(); err == nil {
		t.Fatalf("Reach of %s with no server answered", name)
	}
	for _, p := range []string{munsuOf(home).RexRecord(), munsuOf(home).HerdrRecord()} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("Reach made %s", p)
		}
	}
}

// TestHerdrLive is the herdr live check, on a private herdr server: a pane's label
// survives the pane's own OSC title writes, a token value keeps every '=', Alive and Kill
// accept only the recorded program, a closed pane's id is never reused, and a workspace
// merely labelled munsu is never used or touched. Each seat gets its own tab at the
// workspace's full width; Attach focuses that tab, and Kill closes it.
func TestHerdrLive(t *testing.T) {
	present(t, "herdr")
	r := hostRig(t, "herdr")
	t.Setenv("PATH", r.path("bin")+":"+os.Getenv("PATH"))
	t.Setenv("HERDR_SOCKET_PATH", r.path("h", ".config", "herdr", "herdr.sock"))
	host, err := pane.New("herdr", munsuOf(r.home))
	if err == nil {
		err = os.MkdirAll(munsuOf(r.home).Root, 0o700)
	}
	noErr(t, err)
	reaches(t, host, "herdr", r.home, "HERDR_SOCKET_PATH", r.path("none.sock"))
	var decoy struct {
		RootPane struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"root_pane"`
	}
	r.herdr(&decoy, "workspace", "create", "--label", "munsu", "--cwd", r.root, "--no-focus")
	const a, b = "live/a", "live/b"
	spawn := func(tag, script string) proc.Ident {
		t.Helper()
		pid, err := host.Spawn(pane.SeatAddr(tag), r.root, "", []string{"sh", "-c", script + "; exec sleep 60"})
		noErr(t, err)
		var id proc.Ident
		r.waitFor("pane "+tag+" running sleep", 15*time.Second, func() bool {
			p, err := host.PanePID(pane.SeatAddr(tag), proc.Ident{PID: pid})
			if err == nil {
				id, err = proc.Probe(p)
			}
			return err == nil && strings.HasPrefix(id.Program, "sleep ")
		})
		id.Program = "sleep"
		return id
	}

	id := spawn(a, `printf '\033]0;`+b+`\007\033]2;`+b+`\007'`)
	pa := r.paneOf(a)
	if pid, err := host.PanePID(pane.SeatAddr(a), id); err != nil || pid != id.PID {
		t.Fatalf("label %s after OSC title writes: pid %d, %v", a, pid, err)
	}
	if _, err := host.PanePID(pane.SeatAddr(b), id); err == nil {
		t.Fatalf("an OSC title set to %s resolves as that label", b)
	}
	if pid, err := host.PanePID(pane.LeadAddr(pa), proc.Ident{}); err != nil || pid != id.PID {
		t.Fatalf("lead:%s resolves to pid %d, %v", pa, pid, err)
	}
	if st := host.Alive(pane.SeatAddr(a), id); st != proc.Alive {
		t.Fatalf("recorded program sleep reads %v", st)
	}
	other := id
	other.Program = "claude"
	if st := host.Alive(pane.SeatAddr(a), other); st != proc.Dead {
		t.Fatalf("another program reads %v", st)
	}
	noErr(t, host.Can().Report(pane.SeatAddr(a), id, "k=v=w", ""))
	var tokens struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			Tokens map[string]string
		}
	}
	r.herdr(&tokens, "pane", "list")
	summary := ""
	for _, p := range tokens.Panes {
		if p.PaneID == pa {
			summary = p.Tokens["summary"]
		}
	}
	if summary != "k=v=w" {
		t.Fatalf("summary k=v=w on pane %s reads %q", pa, summary)
	}
	if err := host.Kill(pane.SeatAddr(a), other); !errors.Is(err, pane.ErrMismatch) {
		t.Fatalf("Kill with another program: %v", err)
	}
	noErr(t, host.Kill(pane.SeatAddr(a), id))
	if _, err := host.PanePID(pane.LeadAddr(pa), proc.Ident{}); err == nil {
		t.Fatalf("closed pane %s still resolves", pa)
	}

	idb := spawn(b, "true")
	if pb := r.paneOf(b); pb == "" || pb == pa {
		t.Fatalf("pane %q after %s closed", pb, pa)
	}
	const c = "live/c"
	idc := spawn(c, "true")
	type tabbed struct {
		PaneID      string `json:"pane_id"`
		WorkspaceID string `json:"workspace_id"`
		TabID       string `json:"tab_id"`
		Label       string
	}
	tabOf := func(tag string) (p tabbed) {
		var ps struct{ Panes []tabbed }
		r.herdr(&ps, "pane", "list")
		for _, q := range ps.Panes {
			if q.Label == tag {
				p = q
			}
		}
		return p
	}
	tb, tc := tabOf(b), tabOf(c)
	for _, p := range []tabbed{tb, tc} {
		var l struct {
			Layout struct {
				Area  struct{ Width int }
				Panes []struct{ Rect struct{ Width int } }
			}
		}
		r.herdr(&l, "pane", "layout", "--pane", p.PaneID)
		if p.TabID == "" || tb.TabID == tc.TabID || len(l.Layout.Panes) != 1 || l.Layout.Panes[0].Rect.Width != l.Layout.Area.Width {
			t.Fatalf("seat pane %+v is not alone at full width in its own tab: %+v", p, l.Layout)
		}
	}
	tabs := func() (active string, ids []string) {
		var ws struct {
			Workspaces []struct {
				WorkspaceID string `json:"workspace_id"`
				Active      string `json:"active_tab_id"`
				Focused     bool
			}
		}
		r.herdr(&ws, "workspace", "list")
		for _, w := range ws.Workspaces {
			if w.WorkspaceID == tc.WorkspaceID && w.Focused {
				active = w.Active
			}
		}
		var ts struct {
			Tabs []struct {
				TabID string `json:"tab_id"`
			}
		}
		r.herdr(&ts, "tab", "list", "--workspace", tc.WorkspaceID)
		for _, x := range ts.Tabs {
			ids = append(ids, x.TabID)
		}
		return active, ids
	}
	noErr(t, host.Attach(pane.SeatAddr(c), idc))
	if active, _ := tabs(); active != tc.TabID {
		t.Fatalf("Attach %s: the focused tab is %q, want %s", c, active, tc.TabID)
	}
	noErr(t, host.Kill(pane.SeatAddr(c), idc))
	if _, ids := tabs(); slices.Contains(ids, tc.TabID) || !slices.Contains(ids, tb.TabID) {
		t.Fatalf("after Kill %s the tabs are %v, want %s gone and %s kept", c, ids, tc.TabID, tb.TabID)
	}
	if st := host.Alive(pane.SeatAddr(b), idb); st != proc.Alive {
		t.Fatalf("seat %s reads %v after %s was killed", b, st, c)
	}
	var ps struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			Label  *string
		}
	}
	r.herdr(&ps, "pane", "list", "--workspace", decoy.RootPane.WorkspaceID)
	if len(ps.Panes) != 1 || ps.Panes[0].Label != nil || strings.HasPrefix(pa, decoy.RootPane.WorkspaceID+":") {
		t.Fatalf("the unrecorded munsu workspace %s was used: %+v, seat pane %s", decoy.RootPane.WorkspaceID, ps.Panes, pa)
	}
}

// TestHerdrRestart: a herdr server restart ends a live seat and restores its pane id and label
// with a new shell, a husk. munsu restart then starts the seat in a new pane under the same
// label: ls reads it alive, its doorbell reaches it and not the husk, and the husk stays open,
// unsignalled, under its pane id and label, and restart names it.
func TestHerdrRestart(t *testing.T) {
	present(t, "herdr")
	r := newRig(t, "herdr")
	const tag = "rs1/soldier-1"
	r.must("start", "rs1", "-m", "no steps")
	shown := func(p string) string {
		c := exec.Command(r.path("bin", "herdr"), "pane", "read", p, "--source", "visible")
		c.Env = r.env
		out, _ := c.Output()
		return string(out)
	}
	r.waitFor("the seat ready", time.Minute, func() bool { return strings.Contains(shown(r.paneOf(tag)), "fake ready") })
	husk := r.paneOf(tag)
	old, err := readIdent(r.path("server"))
	noErr(t, err)
	stop := exec.Command(r.path("bin", "herdr"), "server", "stop")
	stop.Env = r.env
	if out, err := stop.CombinedOutput(); err != nil {
		t.Fatalf("herdr server stop: %v: %s", err, out)
	}
	r.waitFor("the old server gone", 15*time.Second, func() bool { return state(old) == proc.Dead })
	r.serve()
	shell := func(p string) int {
		var pi struct {
			ProcessInfo struct {
				ShellPID int `json:"shell_pid"`
			} `json:"process_info"`
		}
		if r.call(&pi, "pane", "process-info", "--pane", p) != nil {
			return 0
		}
		return pi.ProcessInfo.ShellPID
	}
	// The restored husk's shell is no seat's, so it is recorded, each time its pid reads anew, for
	// the root's end to signal; one gone before its record is waited past.
	srv, err := readIdent(r.path("server"))
	noErr(t, err)
	huskPID := 0
	r.waitFor("the husk restored under "+husk, 15*time.Second, func() bool {
		p, prev := shell(husk), []byte(nil)
		if huskPID != 0 {
			prev, _ = os.ReadFile(r.path("husk"))
		}
		// A proven husk's record that cannot be read is not overwritten, as it could not be restored.
		if p != 0 && p != huskPID && (huskPID == 0 || len(prev) > 0) && descends(p, srv.PID) && record(r.path("husk"), p) == nil {
			// Only a descendant of the server overwrites the record; one that is not still its
			// descendant or not read again after its record may be a reused pid, so the record
			// goes back to the last proven husk's, unprobed, or is dropped.
			if state(srv) != proc.Alive || !descends(p, srv.PID) || shell(husk) != p {
				if len(prev) == 0 || store.WriteFile(r.path("husk"), prev, 0o600) != nil {
					noErr(t, os.Remove(r.path("husk")))
					huskPID = 0
				}
			} else {
				huskPID = p
			}
		}
		return r.paneOf(tag) == husk && p != 0 && p == huskPID
	})
	r.waitFor("the seat read dead", time.Minute, func() bool { tk, _ := r.task("rs1"); return len(tk.Seats) == 1 && tk.Seats[0].State == "dead" })
	rc := exec.Command(r.path("bin", "munsu"), "restart", tag)
	rc.Env, rc.Dir = r.env, r.repo
	out, err := rc.CombinedOutput()
	restarted := string(out)
	if err != nil {
		t.Fatalf("munsu restart %s: %v: %s", tag, err, restarted)
	}
	r.waitFor("the seat read alive", time.Minute, func() bool { tk, _ := r.task("rs1"); return len(tk.Seats) == 1 && tk.Seats[0].State == "alive" })
	r.must("send", tag, "hello after restart")
	// The fake logs the bell before its munsu inbox writes the inbox file, so only the file holding
	// the message proves the bell answered.
	r.waitFor("the doorbell answered", 2*time.Minute, func() bool {
		return strings.Contains(read(r.fake("rs1", "soldier-1", "inbox")), "hello after restart")
	})
	var ps struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			TabID  string `json:"tab_id"`
			Label  string
		}
	}
	r.herdr(&ps, "pane", "list")
	labelled, named := 0, false
	for _, p := range ps.Panes {
		if p.Label == tag {
			labelled++
		}
		named = named || p.PaneID == husk && strings.Contains(restarted, tag) && strings.Contains(restarted, "left open") && strings.Contains(restarted, "herdr tab focus "+p.TabID)
	}
	if labelled != 2 || !named || shell(husk) != huskPID || strings.Contains(shown(husk), pane.Doorbell) || read(r.fake("rs1", "soldier-1", "bells")) == "" {
		t.Fatalf("husk %s (pid %d, now %d), %d panes labelled %s, restart named it %v: %s, husk screen:\n%s\n%s", husk, huskPID, shell(husk), labelled, tag, named, restarted, shown(husk), r.evidence())
	}
}

// TestSeatHerdrIsolated: a seat's own herdr call goes to <seat tmp>/herdr.sock, where no server
// runs, so it fails with server_not_running naming that path: it neither falls back to
// another socket nor starts a server. The private server's workspaces stay as they were. A
// process the call left holding that socket is reported and never signalled.
func TestSeatHerdrIsolated(t *testing.T) {
	present(t, "herdr")
	r := newRig(t, "herdr")
	r.must("start", "sock1", "-m", `soldier: herdr workspace list > "$FAKE_DIR/herdr.out" 2>&1; echo rc=$? > "$FAKE_DIR/herdr.rc"`)
	type workspace struct {
		ID string `json:"workspace_id"`
	}
	type workspaces struct{ Workspaces []workspace }
	var before, after workspaces
	r.herdr(&before, "workspace", "list")
	rc := r.fake("sock1", "soldier-1", "herdr.rc")
	r.waitFor("the seat's herdr call", 2*time.Minute, func() bool { return read(rc) != "" })
	r.herdr(&after, "workspace", "list")
	if len(before.Workspaces) == 0 || !slices.Equal(before.Workspaces, after.Workspaces) {
		t.Fatalf("the private server's workspaces were %+v and are now %+v", before.Workspaces, after.Workspaces)
	}
	seat, err := r.seatDir("sock1", "soldier-1").Seat()
	if err != nil || seat.Tmp == "" {
		t.Fatalf("seat.yaml %+v: %v", seat, err)
	}
	sock := pane.Fence(seat.Tmp)["HERDR_SOCKET_PATH"]
	out := read(r.fake("sock1", "soldier-1", "herdr.out"))
	var res struct {
		Result json.RawMessage
		Error  struct{ Code, Message string }
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Result) != 0 || res.Error.Code != "server_not_running" || !strings.Contains(res.Error.Message, sock) ||
		strings.TrimSpace(read(rc)) == "rc=0" {
		t.Errorf("the seat's herdr call (%s) should fail with server_not_running at %s, got: %s", strings.TrimSpace(read(rc)), sock, out)
	}
	seatLeftovers(t, sock)
}

// seatLeftovers reports each process that holds sock, by pid and program, and signals none:
// the run recorded no such process, and end ends only what it recorded.
func seatLeftovers(t *testing.T, sock string) {
	t.Helper()
	held, _ := exec.Command("lsof", "-t", "--", sock).Output()
	for _, pid := range strings.Fields(string(held)) {
		prog, _ := exec.Command("ps", "-o", "comm=", "-p", pid).Output()
		t.Errorf("the seat's herdr call left pid %s (%s) holding %s; not signalled, end it by hand", pid, strings.TrimSpace(string(prog)), sock)
	}
}

func descends(pid, ancestor int) bool {
	for seen := map[int]bool{}; pid > 1 && !seen[pid]; {
		if pid == ancestor {
			return true
		}
		seen[pid] = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, "ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
		cancel()
		if err != nil {
			return false
		}
		if pid, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil {
			return false
		}
	}
	return false
}
