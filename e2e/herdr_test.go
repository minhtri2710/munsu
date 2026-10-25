package e2e

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"go.yaml.in/yaml/v3"
)

// TestHerdrLive is the §8 herdr live check, on a private herdr server: a pane's label
// survives the pane's own OSC title writes, a token value keeps every '=', Alive and Kill
// accept only the recorded program, a closed pane's id is never reused, and a workspace
// merely labelled munsu is never used or touched.
func TestHerdrLive(t *testing.T) {
	present(t, "herdr")
	r := hostRig(t, "herdr")
	t.Setenv("PATH", r.path("bin")+":"+os.Getenv("PATH"))
	t.Setenv("HERDR_SOCKET_PATH", r.path("h", ".config", "herdr", "herdr.sock"))
	host, err := pane.New("herdr", r.path("h", ".munsu"))
	if err == nil {
		err = os.MkdirAll(r.path("h", ".munsu"), 0o700)
	}
	if err != nil {
		t.Fatal(err)
	}
	var decoy struct {
		RootPane struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"root_pane"`
	}
	r.herdr(&decoy, "workspace", "create", "--label", "munsu", "--cwd", r.root, "--no-focus")
	const a, b = "live/a", "live/b"
	spawn := func(tag, script string) pane.Ident {
		t.Helper()
		if err := host.Spawn(tag, r.root, "", []string{"sh", "-c", script + "; exec sleep 60"}); err != nil {
			t.Fatal(err)
		}
		var id pane.Ident
		r.waitFor("pane "+tag+" running sleep", 15*time.Second, func() bool {
			pid, err := host.PanePID(tag)
			if err == nil {
				id, err = pane.Probe(pid)
			}
			return err == nil && strings.HasPrefix(id.Program, "sleep ")
		})
		id.Program = "sleep"
		return id
	}

	id := spawn(a, `printf '\033]0;`+b+`\007\033]2;`+b+`\007'`)
	pa := r.paneOf(a)
	if pid, err := host.PanePID(a); err != nil || pid != id.PID {
		t.Fatalf("label %s after OSC title writes: pid %d, %v", a, pid, err)
	}
	if _, err := host.PanePID(b); err == nil {
		t.Fatalf("an OSC title set to %s resolves as that label", b)
	}
	if pid, err := host.PanePID("lead:" + pa); err != nil || pid != id.PID {
		t.Fatalf("lead:%s resolves to pid %d, %v", pa, pid, err)
	}
	if st := host.Alive(a, id); st != pane.Alive {
		t.Fatalf("recorded program sleep reads %v", st)
	}
	other := id
	other.Program = "claude"
	if st := host.Alive(a, other); st != pane.Dead {
		t.Fatalf("another program reads %v", st)
	}
	if err := host.Report(a, "k=v=w", ""); err != nil {
		t.Fatal(err)
	}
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
	if err := host.Kill(a, other); !errors.Is(err, pane.ErrMismatch) {
		t.Fatalf("Kill with another program: %v", err)
	}
	if err := host.Kill(a, id); err != nil {
		t.Fatal(err)
	}
	if _, err := host.PanePID("lead:" + pa); err == nil {
		t.Fatalf("closed pane %s still resolves", pa)
	}

	spawn(b, "true")
	if pb := r.paneOf(b); pb == "" || pb == pa {
		t.Fatalf("pane %q after %s closed", pb, pa)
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

// TestSeatHerdrIsolated: a seat's own herdr call goes to <seat tmp>/herdr.sock, where no server
// runs, so it fails with server_not_running naming that path: it neither falls back to
// another socket nor starts a server. The private server's workspaces stay as they were. A
// process the call left naming the seat's tmp is reported, and killed only when its command
// is herdr.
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
	var seat struct {
		Tmp string `yaml:"tmp"`
	}
	if err := yaml.Unmarshal([]byte(read(r.path("h", ".munsu", "tasks", "sock1", "seats", "soldier-1", "seat.yaml"))), &seat); err != nil || seat.Tmp == "" {
		t.Fatalf("seat.yaml tmp %q: %v", seat.Tmp, err)
	}
	sock := filepath.Join(seat.Tmp, "herdr.sock")
	out := read(r.fake("sock1", "soldier-1", "herdr.out"))
	var res struct {
		Result json.RawMessage
		Error  struct{ Code, Message string }
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Result) != 0 || res.Error.Code != "server_not_running" || !strings.Contains(res.Error.Message, sock) ||
		strings.TrimSpace(read(rc)) == "rc=0" {
		t.Errorf("the seat's herdr call (%s) should fail with server_not_running at %s, got: %s", strings.TrimSpace(read(rc)), sock, out)
	}
	seatLeftovers(t, seat.Tmp, sock)
}

// seatLeftovers reports each process that holds sock or names tmp in its command line, as pid and
// command, and kills those whose command is herdr.
func seatLeftovers(t *testing.T, tmp, sock string) {
	t.Helper()
	command := func(pid string) string {
		out, _ := exec.Command("ps", "-o", "command=", "-p", pid).Output()
		return strings.TrimSpace(string(out))
	}
	pids := map[string]bool{}
	held, _ := exec.Command("lsof", "-t", "--", sock).Output()
	for _, f := range strings.Fields(string(held)) {
		pids[f] = true
	}
	listing, _ := exec.Command("ps", "-axo", "pid=,command=").Output()
	for l := range strings.Lines(string(listing)) {
		if pid, cmd, _ := strings.Cut(strings.TrimSpace(l), " "); strings.Contains(cmd, tmp) {
			pids[pid] = true
		}
	}
	for _, pid := range slices.Sorted(maps.Keys(pids)) {
		cmd := command(pid)
		if cmd == "" {
			continue
		}
		n, err := strconv.Atoi(pid)
		herdr := err == nil && filepath.Base(strings.Fields(cmd)[0]) == "herdr"
		if herdr {
			syscall.Kill(n, syscall.SIGKILL)
		}
		t.Errorf("the seat's herdr call left pid %s: %s (killed: %v)", pid, cmd, herdr)
	}
}
