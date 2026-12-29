package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

// munsuEnv runs the built munsu binary with extra environment variables overlaid on r.env
// (used to simulate running inside a seat with MUNSU_TASK/MUNSU_SEAT, or passing stdin).
func (r *rig) munsuEnv(extra []string, stdin string, args ...string) (string, string, error) {
	c := exec.Command(r.path("bin", "munsu"), args...)
	c.Env = append(slices.Clone(r.env), extra...)
	c.Dir = r.repo
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	return stdout.String(), stderr.String(), err
}

// munsuAsSeat runs munsu --json as a seat (setting MUNSU_TASK and MUNSU_SEAT).
func (r *rig) munsuAsSeat(id, seat string, args ...string) (string, string, error) {
	return r.munsuEnv([]string{"MUNSU_TASK=" + id, "MUNSU_SEAT=" + seat}, "", append(args, "--json")...)
}

// mcpExchange sends one or more JSON-RPC 2.0 lines to munsu mcp serve over stdio and returns
// the response lines along with stderr and exit error.
func (r *rig) mcpExchange(extraEnv []string, serveArgs []string, reqs ...string) ([]string, string, error) {
	args := append([]string{"mcp", "serve"}, serveArgs...)
	out, stderr, err := r.munsuEnv(extraEnv, strings.Join(reqs, "\n")+"\n", args...)
	var outLines []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(l) != "" {
			outLines = append(outLines, l)
		}
	}
	return outLines, stderr, err
}

// installR2Harness installs a fast deterministic fake harness (r2fake) that supports both
// headless and pane modes, per-seat commands (<seat>: ..., <seat-base>: ..., <role>: ...),
// and multi-line replies via FAKE_DIR/reply (for structured FINDING verdicts).
func installR2Harness(t testing.TB, r *rig) {
	t.Helper()
	script := `#!/bin/sh
set -u
if [ "${1:-}" = "--version" ]; then
	echo "r2fake 1.0"
	exit 0
fi
mode=pane
s=default
while [ $# -gt 0 ]; do
	case $1 in
	--session-id) mode=new; s=$2; shift ;;
	--resume) mode=resume; s=$2; shift ;;
	--headless) mode=headless ;;
	--) break ;;
	esac
	shift
done
mkdir -p "$FAKE_DIR"
seat="${MUNSU_SEAT:-}"
role="${seat%%-*}"
seat_base="${seat%%.*}"
gen="${MUNSU_GEN:-0}"

run_brief() {
	[ -n "${MUNSU_BRIEF:-}" ] && [ -f "$MUNSU_BRIEF" ] || return 0
	for prefix in "$seat" "$seat_base" "$role"; do
		[ -n "$prefix" ] || continue
		grep "^${prefix}: " "$MUNSU_BRIEF" | sed "s/^${prefix}: //" | while IFS= read -r cmd; do
			sh -c "$cmd" < /dev/null >> "$FAKE_DIR/out" 2>&1
		done
	done
}

if [ "$mode" = headless ]; then
	run_brief
	if [ -n "${MUNSU_ROLE:-}" ] && grep -q "touch munsu-verify" "$MUNSU_ROLE" 2>/dev/null; then
		{ touch munsu-verify && git add munsu-verify && git commit -qm verify && munsu done -m verify; } >> "$FAKE_DIR/out" 2>&1
	fi
	if [ -e "$FAKE_DIR/hang" ]; then
		sleep 30
	fi
	if [ -s "$FAKE_DIR/reply" ]; then
		reply=$(cat "$FAKE_DIR/reply")
	else
		reply="PASS"
	fi
	esc=$(printf '%s' "$reply" | sed 's/\\/\\\\/g; s/"/\\"/g' | awk '{printf "%s%s", (NR>1 ? "\\n" : ""), $0}')
	echo '{"type":"system"}'
	printf '{"type":"result","subtype":"success","is_error":false,"result":"%s","total_cost_usd":0.10,"usage":{"input_tokens":4,"output_tokens":2}}\n' "$esc"
	exit 0
fi

printf 'gen=%s state=busy\n' "$gen" > "$MUNSU_BUSY"
run_brief
printf 'gen=%s state=idle\n' "$gen" > "$MUNSU_BUSY"
echo "r2fake ready"
while IFS= read -r line; do
	case $line in
	*"munsu message waiting"*)
		printf 'gen=%s state=busy\n' "$gen" > "$MUNSU_BUSY"
		munsu inbox > "$FAKE_DIR/inbox" 2>&1
		if grep -q "touch munsu-verify" "$FAKE_DIR/inbox"; then
			touch munsu-verify && munsu send lead done
		fi
		printf 'gen=%s state=idle\n' "$gen" > "$MUNSU_BUSY"
		;;
	esac
done
`
	r.write(r.path("bin", "r2fake"), script)
	noErr(t, os.Chmod(r.path("bin", "r2fake"), 0o755))

	adapterYAML := `name: r2fake
version_cmd: [r2fake, --version]
command: [r2fake]
session_new: [--session-id, "{session}"]
session_resume: [--resume, "{session}"]
isolate: {argv: [--isolated]}
prompt_arg: [--, "{prompt}"]
ready: ["r2fake ready"]
env: {FAKE_DIR: "{cfg}"}
headless: {args: [--headless], format: claude-stream-json}
`
	r.write(munsuOf(r.home).Harnesses("r2fake.yaml"), adapterYAML)
}

// remoteRefSHA returns the 40-hex SHA of ref in bareRepo, or "" if the ref does not exist.
func (r *rig) remoteRefSHA(bareRepo, ref string) string {
	r.t.Helper()
	c := exec.Command("git", "for-each-ref", "--format=%(objectname)", ref)
	c.Env, c.Dir = r.env, bareRepo
	out, err := c.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// gitDeliveryRef returns the default target ref git-delivery pushes for task id.
func (r *rig) gitDeliveryRef(id string) string {
	r.t.Helper()
	data, err := os.ReadFile(r.taskDir(id).TaskYAML())
	noErr(r.t, err)
	var ty struct {
		UUID string `yaml:"uuid"`
	}
	noErr(r.t, yaml.Unmarshal(data, &ty))
	return "refs/heads/munsu/" + id + "-" + ty.UUID
}

type deliveryYAML struct {
	SHA       string `yaml:"sha"`
	Status    string `yaml:"status"`
	Complete  bool   `yaml:"complete"`
	Uncertain bool   `yaml:"uncertain"`
}

func (r *rig) readDelivery(id, pluginName string) (deliveryYAML, bool) {
	data, err := os.ReadFile(r.taskDir(id).Delivery(pluginName))
	if err != nil {
		return deliveryYAML{}, false
	}
	var st deliveryYAML
	if err := yaml.Unmarshal(data, &st); err != nil {
		return deliveryYAML{}, false
	}
	return st, true
}

func assertRefused(t testing.TB, what string, err error, stderr string, wantTokens ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: unexpectedly succeeded (want refusal)", what)
	}
	combined := strings.ToLower(stderr + "\n" + err.Error())
	for _, tok := range wantTokens {
		if !strings.Contains(combined, strings.ToLower(tok)) {
			t.Fatalf("%s: refusal %q does not contain %q", what, stderr+"\n"+err.Error(), tok)
		}
	}
}

func TestR2AuthoritySafety(t *testing.T) {
	t.Parallel()
	present(t, "tmux")

	// 1. Permission / Role Authority (Refusal + Nearest-Valid Control)
	t.Run("RoleAuthorityCLIAndMCP", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		installR2Harness(t, r)

		r.write(munsuOf(r.home).Layouts("r2auth.yaml"), `name: r2auth
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, prompt: reviewer.md}
limits: {max_seats: 2}
watch: {review_timeout: 5m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2auth")

		brief := strings.Join([]string{
			`soldier: printf 'auth-v1\n' > auth.txt && git add auth.txt && git commit -qm auth1`,
			`reviewer: true`,
		}, "\n")
		r.must("start", "auth1", "--layout", "r2auth", "-m", brief)
		r.waitFor("soldier-1 committed auth.txt", 30*time.Second, func() bool {
			return r.git(r.repo, "rev-parse", "munsu/auth1-soldier-1") != r.git(r.repo, "rev-parse", "main")
		})
		sha1 := r.git(r.repo, "rev-parse", "munsu/auth1-soldier-1")

		// Writer CLI refusals: self-approve, dismiss, gc, config edit.
		_, stderr, err := r.munsuAsSeat("auth1", "soldier-1", "done", "PASS", "-m", "self approve")
		assertRefused(t, "writer munsu done PASS", err, stderr, "verdict")

		_, stderr, err = r.munsuAsSeat("auth1", "soldier-1", "dismiss", "auth1/reviewer-1.r1", "--sha", sha1, "-m", "self dismiss")
		assertRefused(t, "writer munsu dismiss", err, stderr, "lead")

		_, stderr, err = r.munsuAsSeat("auth1", "soldier-1", "gc", "--dry-run")
		assertRefused(t, "writer munsu gc", err, stderr, "lead")

		_, stderr, err = r.munsuAsSeat("auth1", "soldier-1", "config", "edit")
		assertRefused(t, "writer munsu config edit", err, stderr, "lead")

		// Writer MCP refusals: impersonating another seat refused; munsu_dismiss/munsu_review refused.
		writerEnv := []string{"MUNSU_TASK=auth1", "MUNSU_SEAT=soldier-1"}
		_, stderr, err = r.mcpExchange(writerEnv, []string{"--task", "auth1", "--seat", "reviewer-1.r1"},
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		assertRefused(t, "writer MCP impersonate reader", err, stderr, "only its own tools")

		mcpLines, _, err := r.mcpExchange(writerEnv, nil,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"munsu_dismiss","arguments":{"id":"auth1","seat":"reviewer-1.r1","sha":%q,"reason":"nope"}}}`, sha1),
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"munsu_review","arguments":{"id":"auth1"}}}`,
			// Nearest-valid control for writer: MCP munsu_done hands in commit.
			`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"munsu_done","arguments":{"message":"ready for review"}}}`,
		)
		noErr(t, err)
		if len(mcpLines) != 4 {
			t.Fatalf("writer MCP responses = %d (%v), want 4", len(mcpLines), mcpLines)
		}
		if strings.Contains(mcpLines[0], "munsu_dismiss") || strings.Contains(mcpLines[0], "munsu_review") || !strings.Contains(mcpLines[0], "munsu_done") {
			t.Fatalf("writer tools/list = %s", mcpLines[0])
		}
		if !strings.Contains(mcpLines[1], "not in a writer's scope") || !strings.Contains(mcpLines[2], "not in a writer's scope") {
			t.Fatalf("writer forbidden MCP calls not refused: %v", mcpLines[1:3])
		}
		if strings.Contains(mcpLines[3], `"isError":true`) || !strings.Contains(mcpLines[3], `\"done\":true`) {
			t.Fatalf("writer MCP munsu_done failed: %s", mcpLines[3])
		}

		// Wait for round 1 to open and spawn reviewer-1.r1.
		r.waitFor("auth1 round 1 open", 30*time.Second, func() bool {
			tk, ok := r.task("auth1")
			return ok && len(tk.Rounds) == 1 && tk.Rounds[0].Outcome == "open"
		})
		r.waitFor("reviewer-1.r1 seat dir exists", 30*time.Second, func() bool {
			_, err := r.seatDir("auth1", "reviewer-1.r1").Seat()
			return err == nil
		})

		// Reader CLI refusals: hand-in without verdict, dismiss.
		_, stderr, err = r.munsuAsSeat("auth1", "reviewer-1.r1", "done", "-m", "trying to hand in")
		assertRefused(t, "reader munsu done without verdict", err, stderr, "PASS|FAIL|BLOCKED")

		_, stderr, err = r.munsuAsSeat("auth1", "reviewer-1.r1", "dismiss", "auth1/reviewer-1.r1", "--sha", sha1, "-m", "nope")
		assertRefused(t, "reader munsu dismiss", err, stderr, "lead")

		// Reader MCP refusals: impersonating writer, munsu_done without a verdict and munsu_dismiss.
		readerEnv := []string{"MUNSU_TASK=auth1", "MUNSU_SEAT=reviewer-1.r1"}
		_, stderr, err = r.mcpExchange(readerEnv, []string{"--task", "auth1", "--seat", "soldier-1"},
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		assertRefused(t, "reader MCP impersonate writer", err, stderr, "only its own tools")

		mcpLines, _, err = r.mcpExchange(readerEnv, nil,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"munsu_done","arguments":{"message":"cheat"}}}`,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"munsu_dismiss","arguments":{"id":"auth1","seat":"reviewer-1.r1","sha":%q,"reason":"cheat"}}}`, sha1),
		)
		noErr(t, err)
		if len(mcpLines) != 3 {
			t.Fatalf("reader MCP responses = %d (%v), want 3", len(mcpLines), mcpLines)
		}
		if !strings.Contains(mcpLines[0], "munsu_done") || strings.Contains(mcpLines[0], "munsu_dismiss") || !strings.Contains(mcpLines[0], "munsu_status") {
			t.Fatalf("reader tools/list = %s", mcpLines[0])
		}
		if !strings.Contains(mcpLines[1], `"isError":true`) || !strings.Contains(mcpLines[1], "PASS|FAIL|BLOCKED") || !strings.Contains(mcpLines[2], "not in a reader's scope") {
			t.Fatalf("reader MCP calls not refused: %v", mcpLines[1:3])
		}

		// Nearest-valid control for reader: submit FAIL verdict via MCP, then lead dismisses via MCP.
		mcpLines, stderr, err = r.mcpExchange(readerEnv, nil,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_done","arguments":{"verdict":"FAIL","message":"nit only"}}}`)
		noErr(t, err)
		if len(mcpLines) != 1 || strings.Contains(mcpLines[0], `"isError":true`) || !strings.Contains(mcpLines[0], `\"done\":true`) {
			t.Fatalf("reader MCP munsu_done FAIL = %v (stderr=%s)", mcpLines, stderr)
		}
		o, sha := r.outcome("auth1", 1)
		if o != "FAIL" || sha != sha1 {
			t.Fatalf("round 1 = (%s, %s), want (FAIL, %s)", o, sha, sha1)
		}

		// Nearest-valid control for lead: MCP munsu_dismiss lifts FAIL to PASS.
		mcpLines, stderr, err = r.mcpExchange(nil, nil,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_dismiss","arguments":{"id":"auth1","seat":"reviewer-1.r1","sha":%q,"reason":"accepted nit"}}}`, sha1),
		)
		noErr(t, err)
		if len(mcpLines) != 1 || strings.Contains(mcpLines[0], `"isError":true`) || !strings.Contains(mcpLines[0], `\"passed\":true`) {
			t.Fatalf("lead MCP munsu_dismiss = %v (stderr=%s), want passed=true", mcpLines, stderr)
		}
		r.git(r.repo, "merge", "-q", "--no-edit", "munsu/auth1-soldier-1")
		r.must("stop", "auth1")
	})

	// 2. Isolation & Capability Enforcement (Refusal + Nearest-Valid Control)
	t.Run("IsolationSymlinkAndTraversal", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		installR2Harness(t, r)

		// Non-isolating harness adapter (no isolate key).
		r.write(munsuOf(r.home).Harnesses("noiso.yaml"), `name: noiso
version_cmd: [r2fake, --version]
command: [r2fake]
session_new: [--session-id, "{session}"]
session_resume: [--resume, "{session}"]
prompt_arg: [--, "{prompt}"]
ready: ["r2fake ready"]
env: {FAKE_DIR: "{cfg}"}
`)
		r.write(munsuOf(r.home).Layouts("badiso.yaml"), `name: badiso
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: noiso, count: 1, access: read, prompt: reviewer.md}
limits: {max_seats: 2}
`)
		r.write(munsuOf(r.home).Layouts("goodiso.yaml"), `name: goodiso
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "goodiso", "--headless")

		// Refusal: reader role with non-isolating harness refused at start.
		_, err := r.munsu("start", "iso-bad", "--layout", "badiso", "-m", "soldier: true")
		assertRefused(t, "non-isolating reader harness", err, "", "isolate")

		// Refusal: path traversal in MUNSU_TASK / MUNSU_SEAT refused.
		for _, tc := range []struct {
			name, taskID, seat string
		}{
			{"traversal in MUNSU_TASK", "../escape", "soldier-1"},
			{"traversal in MUNSU_SEAT", "iso-ok", "../../escape"},
		} {
			_, stderr, err := r.munsuAsSeat(tc.taskID, tc.seat, "status", "-m", "hi")
			assertRefused(t, tc.name, err, stderr)
		}

		// Nearest-valid control: isolating harness succeeds.
		r.must("start", "iso-ok", "--layout", "goodiso", "-m", strings.Join([]string{
			`soldier: printf 'iso\n' > iso.txt && git add iso.txt && git commit -qm iso && munsu done -m iso`,
			`reviewer: echo 'PASS iso' > "$FAKE_DIR/reply"`,
		}, "\n"))
		o, sha := r.outcome("iso-ok", 1)
		if o != "PASS" || len(sha) != 40 {
			t.Fatalf("goodiso round 1 = (%s, %s), want PASS", o, sha)
		}

		// Refusal: symlink escape planted inside tasks/<id>/checks/<sha>.yaml -> outside secret.
		outsideSecret := r.path("outside-secret.yaml")
		secretContent := "uuid: leaked\nsha: " + sha + "\npassed: true\n"
		r.write(outsideSecret, secretContent)
		checksDir := filepath.Join(string(r.taskDir("iso-ok")), "checks")
		noErr(t, os.MkdirAll(checksDir, 0o700))
		noErr(t, os.Symlink(outsideSecret, r.taskDir("iso-ok").Checks(sha)))

		if _, err := r.taskDir("iso-ok").ReadChecks(sha); err == nil {
			t.Fatal("ReadChecks followed escaping symlink; want os.Root refusal")
		}
		// WriteChecks atomically writes via os.Root temp+rename, so it must never write through the symlink to outsideSecret.
		_ = r.taskDir("iso-ok").WriteChecks(taskdir.CheckRecord{UUID: "u", Sha: sha, Passed: true})
		if got := read(outsideSecret); got != secretContent {
			t.Fatalf("outside target was modified through symlink: %q", got)
		}
		// Symlinked checks/ directory pointing outside taskdir must be refused by os.Root on WriteChecks.
		outsideDir := r.path("outside-checks-dir")
		noErr(t, os.MkdirAll(outsideDir, 0o700))
		noErr(t, os.RemoveAll(checksDir))
		noErr(t, os.Symlink(outsideDir, checksDir))
		if err := r.taskDir("iso-ok").WriteChecks(taskdir.CheckRecord{UUID: "u", Sha: sha, Passed: true}); err == nil {
			t.Fatal("WriteChecks followed escaping checks/ dir symlink; want os.Root refusal")
		}
		if _, err := os.Stat(filepath.Join(outsideDir, sha+".yaml")); !os.IsNotExist(err) {
			t.Fatalf("WriteChecks leaked file into outside dir: %v", err)
		}

		// Refusal: symlink escape planted for tasks/<id>/round.
		outsideRound := r.path("outside-round")
		r.write(outsideRound, "1 "+sha+" PASS\n")
		noErr(t, os.Remove(r.taskDir("iso-ok").Round()))
		noErr(t, os.Symlink(outsideRound, r.taskDir("iso-ok").Round()))
		if _, err := r.taskDir("iso-ok").Rounds(); err == nil {
			t.Fatal("Rounds() followed escaping symlink; want os.Root refusal")
		}

		// Restore round file for clean stop.
		noErr(t, os.Remove(r.taskDir("iso-ok").Round()))
		r.write(r.taskDir("iso-ok").Round(), "1 "+sha+" open\n1 "+sha+" PASS\n")
		r.git(r.repo, "merge", "-q", "--no-edit", "munsu/iso-ok-soldier-1")
		r.must("stop", "iso-ok")
	})

	// 3. SHA-Bound Review, 2-PASS+1-FAIL vs Council, Timeout, Stale SHA, and Per-Finding Dismissal
	t.Run("ReviewTallyTimeoutStaleAndPerFindingDismissal", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		installR2Harness(t, r)

		r.write(munsuOf(r.home).Config(), fmt.Sprintf(`defaults: {host: tmux, worktree: git-worktree, layout: solo}
labels: {lead: general}
plugins: {enabled: [git-delivery]}
projects:
  app:
    path: %s
    plugin_keys:
      git-delivery:
        remote: %s
`, r.repo, r.path("remote.git")))

		// 3a. 3-reviewer code review (non-council): 2 PASS + 1 FAIL => FAIL, blocks delivery.
		r.write(munsuOf(r.home).Layouts("r2tri.yaml"), `name: r2tri
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 3, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 4}
watch: {review_timeout: 1m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2tri", "--headless")

		triBrief := strings.Join([]string{
			`soldier: printf 'tri-v1\n' > tri.txt && git add tri.txt && git commit -qm tri1 && munsu done -m tri1`,
			`reviewer-1: echo 'PASS looks good' > "$FAKE_DIR/reply"`,
			`reviewer-2: echo 'PASS clean diff' > "$FAKE_DIR/reply"`,
			`reviewer-3: printf 'FAIL\nFINDING F1: missing boundary check\nFINDING F2: error message unclear\n' > "$FAKE_DIR/reply"`,
		}, "\n")
		r.must("start", "tri1", "--layout", "r2tri", "-m", triBrief)

		o, sha1 := r.outcome("tri1", 1)
		if o != "FAIL" || len(sha1) != 40 {
			t.Fatalf("2 PASS + 1 FAIL non-council round 1 = (%s, %s), want FAIL", o, sha1)
		}
		targetRef := r.gitDeliveryRef("tri1")
		if got := r.remoteRefSHA(r.path("remote.git"), targetRef); got != "" {
			t.Fatalf("FAIL round delivered to remote %s -> %s", targetRef, got)
		}

		// Per-finding dismissal refusals:
		_, err := r.munsu("dismiss", "tri1/reviewer-3.r1", "--sha", sha1, "--finding", "F1", "-m", "   ")
		assertRefused(t, "dismiss empty reason", err, "", "reason")

		wrongSHA := strings.Repeat("0", 40)
		_, err = r.munsu("dismiss", "tri1/reviewer-3.r1", "--sha", wrongSHA, "--finding", "F1", "-m", "valid reason")
		assertRefused(t, "dismiss wrong SHA", err, "", "reviewed "+sha1)

		_, err = r.munsu("dismiss", "tri1/reviewer-3.r1", "--sha", sha1, "-m", "blanket override")
		assertRefused(t, "blanket dismissal with >1 findings", err, "", "blanket", "--finding")

		_, err = r.munsu("dismiss", "tri1/reviewer-3.r1", "--sha", sha1, "--finding", "F99", "-m", "does not exist")
		assertRefused(t, "dismiss nonexistent finding F99", err, "", "F99")

		// Nearest-valid control: dismiss F1 via CLI (still held by F2), then F2 via MCP munsu_dismiss -> lifts to PASS.
		out1 := r.must("dismiss", "tri1/reviewer-3.r1", "--sha", sha1, "--finding", "F1", "-m", "bounds enforced by caller")
		var d1 struct {
			Passed  bool     `json:"passed"`
			Finding string   `json:"finding"`
			Holding []string `json:"holding"`
		}
		noErr(t, json.Unmarshal([]byte(out1), &d1))
		if d1.Passed || d1.Finding != "F1" || len(d1.Holding) == 0 {
			t.Fatalf("after dismissing F1 only: %+v, want passed=false holding non-empty", d1)
		}
		m, err := r.seatDir("tri1", "reviewer-3.r1").ReadMark()
		noErr(t, err)
		if m.Verdict != taskdir.VerdictFail {
			t.Fatalf("original verdict mutated to %q, want FAIL", m.Verdict)
		}

		mcpLines, stderr, err := r.mcpExchange(nil, nil,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_dismiss","arguments":{"id":"tri1","seat":"reviewer-3.r1","sha":%q,"finding":"F2","reason":"message is clear enough"}}}`, sha1),
		)
		noErr(t, err)
		if len(mcpLines) != 1 || strings.Contains(mcpLines[0], `"isError":true`) || !strings.Contains(mcpLines[0], `\"passed\":true`) {
			t.Fatalf("MCP dismiss F2 = %v (stderr=%s), want passed=true", mcpLines, stderr)
		}
		mAfter, err := r.seatDir("tri1", "reviewer-3.r1").ReadMark()
		noErr(t, err)
		if mAfter.Verdict != taskdir.VerdictFail {
			t.Fatalf("verdict after lift = %q, want original FAIL preserved", mAfter.Verdict)
		}

		r.must("delivery", "retry", "tri1")
		if got := r.remoteRefSHA(r.path("remote.git"), targetRef); got != sha1 {
			t.Fatalf("tri1 remote %s = %q, want %s", targetRef, got, sha1)
		}

		// 3b. Council layout (council: true) preserves majority advice (2 PASS + 1 FAIL -> PASS).
		r.write(munsuOf(r.home).Layouts("r2council.yaml"), `name: r2council
roles:
  advisor: {harness: r2fake, count: 3, access: read, headless: true, prompt: advisor.md}
council: true
limits: {max_seats: 3}
watch: {review_timeout: 1m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2council", "--headless")
		councilBrief := strings.Join([]string{
			`advisor-1: echo 'PASS yes' > "$FAKE_DIR/reply"`,
			`advisor-2: echo 'PASS agree' > "$FAKE_DIR/reply"`,
			`advisor-3: echo 'FAIL dissent' > "$FAKE_DIR/reply"`,
		}, "\n")
		r.must("start", "c1", "--layout", "r2council", "--wait=false", "-m", councilBrief)
		co, _ := r.outcome("c1", 1)
		if co != "PASS" {
			t.Fatalf("council 2 PASS + 1 FAIL = %s, want PASS", co)
		}

		// 3c. Review timeout: reader hangs past review_timeout -> ABSENT, round STALLED, blocks delivery.
		r.write(munsuOf(r.home).Layouts("r2timeout.yaml"), `name: r2timeout
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
watch: {review_timeout: 3s}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2timeout", "--headless")
		r.must("start", "tmo1", "--layout", "r2timeout", "-m", strings.Join([]string{
			`soldier: printf 'tmo\n' > tmo.txt && git add tmo.txt && git commit -qm tmo && munsu done -m tmo`,
			`reviewer: : > "$FAKE_DIR/hang"`,
		}, "\n"))
		tmoOut, _ := r.outcome("tmo1", 1)
		if tmoOut != "STALLED" {
			t.Fatalf("timeout round 1 = %s, want STALLED", tmoOut)
		}
		tmoMark, err := r.seatDir("tmo1", "reviewer-1.r1").ReadMark()
		noErr(t, err)
		if tmoMark.Verdict != taskdir.VerdictAbsent {
			t.Fatalf("timed-out reader mark = %+v, want ABSENT", tmoMark)
		}
		if got := r.remoteRefSHA(r.path("remote.git"), r.gitDeliveryRef("tmo1")); got != "" {
			t.Fatalf("STALLED round delivered to remote: %s", got)
		}

		// 3d. Stale SHA & Re-Review: round 1 fails SHA1 -> re-review on SHA1 refused;
		// branch advances to SHA2 -> dismiss with SHA2 refused, re-review on SHA2 passes and delivers SHA2.
		r.write(munsuOf(r.home).Layouts("r2stale.yaml"), `name: r2stale
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
watch: {review_timeout: 1m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2stale")
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2stale", "--headless")
		r.must("start", "stale1", "--layout", "r2stale", "-m", strings.Join([]string{
			`soldier: printf 'v1\n' > s.txt && git add s.txt && git commit -qm v1 && munsu done -m v1`,
			`reviewer: [ "$(cat s.txt)" = v2 ] && echo 'PASS v2' > "$FAKE_DIR/reply" || echo 'FAIL need v2' > "$FAKE_DIR/reply"`,
		}, "\n"))
		so1, sSha1 := r.outcome("stale1", 1)
		if so1 != "FAIL" {
			t.Fatalf("stale1 round 1 = %s, want FAIL", so1)
		}
		_, err = r.munsu("review", "stale1")
		assertRefused(t, "re-review on failed SHA1", err, "", sSha1)

		sSeat, err := r.seatDir("stale1", "soldier-1").Seat()
		noErr(t, err)
		r.write(filepath.Join(sSeat.Tree.Path, "s.txt"), "v2\n")
		r.git(sSeat.Tree.Path, "add", "s.txt")
		r.git(sSeat.Tree.Path, "commit", "-qm", "v2")
		sSha2 := r.git(sSeat.Tree.Path, "rev-parse", "HEAD")

		_, err = r.munsu("dismiss", "stale1/reviewer-1.r1", "--sha", sSha2, "-m", "wrong sha")
		assertRefused(t, "dismiss round 1 with SHA2", err, "", sSha1)

		r.must("review", "stale1")
		so2, gotSha2 := r.outcome("stale1", 2)
		if so2 != "PASS" || gotSha2 != sSha2 {
			t.Fatalf("stale1 round 2 = (%s, %s), want (PASS, %s)", so2, gotSha2, sSha2)
		}
		staleRef := r.gitDeliveryRef("stale1")
		r.must("delivery", "retry", "stale1")
		if got := r.remoteRefSHA(r.path("remote.git"), staleRef); got != sSha2 {
			t.Fatalf("stale1 remote %s = %q, want %s", staleRef, got, sSha2)
		}
	})

	// 4. Mandatory Build/Test Required Checks (Refusal + Nearest-Valid Control)
	t.Run("MandatoryRequiredChecks", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		installR2Harness(t, r)

		r.write(munsuOf(r.home).Config(), fmt.Sprintf(`defaults: {host: tmux, worktree: git-worktree, layout: solo}
labels: {lead: general}
plugins: {enabled: [git-delivery]}
projects:
  app:
    path: %s
    required_checks:
      - name: build-check
        command: [sh, -c, "test -f build_ok.txt && grep -q '^PASS$' build_ok.txt"]
        timeout: 15s
    plugin_keys:
      git-delivery:
        remote: %s
`, r.repo, r.path("remote.git")))

		r.write(munsuOf(r.home).Layouts("r2chk.yaml"), `name: r2chk
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
watch: {review_timeout: 1m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2chk")
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2chk", "--headless")

		// Commit SHA1 where required check FAILS.
		r.must("start", "chk1", "--layout", "r2chk", "-m", strings.Join([]string{
			`soldier: printf 'FAIL\n' > build_ok.txt && git add build_ok.txt && git commit -qm broken && munsu done -m broken`,
			`reviewer: echo 'PASS ok' > "$FAKE_DIR/reply"`,
		}, "\n"))

		r.waitFor("soldier-1 committed broken SHA1", 30*time.Second, func() bool {
			return r.git(r.repo, "rev-parse", "munsu/chk1-soldier-1") != r.git(r.repo, "rev-parse", "main")
		})
		sha1 := r.git(r.repo, "rev-parse", "munsu/chk1-soldier-1")

		// Watcher runs required checks on hand-in and records failure without opening a round.
		r.waitFor("failed check record on sha1", 30*time.Second, func() bool {
			rec, err := r.taskDir("chk1").ReadChecks(sha1)
			return err == nil && !rec.Passed && rec.Sha == sha1
		})
		if tk, ok := r.task("chk1"); !ok || len(tk.Rounds) != 0 {
			t.Fatalf("failing required check opened a review round: %+v", tk.Rounds)
		}

		// Refusal: lead munsu review on failing SHA1 is blocked by required_checks.
		_, err := r.munsu("review", "chk1")
		assertRefused(t, "review with failing required check", err, "", "required checks")

		// Refusal: remote ref is NOT updated.
		chkRef := r.gitDeliveryRef("chk1")
		if got := r.remoteRefSHA(r.path("remote.git"), chkRef); got != "" {
			t.Fatalf("failing check commit delivered to remote: %s", got)
		}

		// Refusal: running munsu check --task chk1 from inside a seat is refused.
		_, stderr, err := r.munsuAsSeat("chk1", "soldier-1", "check", "--task", "chk1")
		assertRefused(t, "seat munsu check --task", err, stderr, "lead")

		// Nearest-valid control: writer fixes build_ok.txt -> commits SHA2 -> lead runs munsu check --task chk1
		// -> review opens and passes -> git-delivery pushes exact SHA2 to local bare remote.
		sSeat, err := r.seatDir("chk1", "soldier-1").Seat()
		noErr(t, err)
		r.write(filepath.Join(sSeat.Tree.Path, "build_ok.txt"), "PASS\n")
		r.git(sSeat.Tree.Path, "add", "build_ok.txt")
		r.git(sSeat.Tree.Path, "commit", "-qm", "fix build")
		sha2 := r.git(sSeat.Tree.Path, "rev-parse", "HEAD")

		checkOut := r.must("check", "--task", "chk1")
		var rec taskdir.CheckRecord
		noErr(t, json.Unmarshal([]byte(checkOut), &rec))
		if !rec.Passed || rec.Sha != sha2 {
			t.Fatalf("munsu check --task chk1 = %+v, want passed on %s", rec, sha2)
		}

		r.must("review", "chk1")
		o, gotSha := r.outcome("chk1", 1)
		if o != "PASS" || gotSha != sha2 {
			t.Fatalf("chk1 round 1 = (%s, %s), want (PASS, %s)", o, gotSha, sha2)
		}
		r.waitFor("chk1 SHA2 delivered to bare remote", 45*time.Second, func() bool {
			return r.remoteRefSHA(r.path("remote.git"), chkRef) == sha2
		})

		// Missing check evidence blocks delivery retry; re-running checks on exact SHA2 unblocks it.
		noErr(t, os.Remove(r.taskDir("chk1").Checks(sha2)))
		_, err = r.munsu("delivery", "retry", "chk1", "--plugin", "git-delivery")
		assertRefused(t, "delivery retry with missing check evidence", err, "", "required checks")

		r.must("check", "--task", "chk1", "--sha", sha2)
		r.must("delivery", "retry", "chk1", "--plugin", "git-delivery")
	})

	// 5. Delivery Retry on Local Git Remote (Refusal + Nearest-Valid Control)
	t.Run("DeliveryRetryLocalGitRemote", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		installR2Harness(t, r)

		bareRemote := r.path("delivery-remote.git")
		bareBackup := r.path("delivery-remote.git.offline")
		r.git(r.root, "init", "-q", "--bare", "delivery-remote.git")
		noErr(t, os.Rename(bareRemote, bareBackup))

		r.write(munsuOf(r.home).Config(), fmt.Sprintf(`defaults: {host: tmux, worktree: git-worktree, layout: solo}
labels: {lead: general}
plugins: {enabled: [git-delivery]}
projects:
  app:
    path: %s
    plugin_keys:
      git-delivery:
        remote: %s
`, r.repo, bareRemote))

		r.write(munsuOf(r.home).Layouts("r2deliv.yaml"), `name: r2deliv
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
watch: {review_timeout: 1m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2deliv", "--headless")

		// Refusal: delivery retry on a task whose review FAILED is refused.
		r.must("start", "deliv-fail", "--layout", "r2deliv", "-m", strings.Join([]string{
			`soldier: printf 'bad\n' > bad.txt && git add bad.txt && git commit -qm bad && munsu done -m bad`,
			`reviewer: echo 'FAIL reject' > "$FAKE_DIR/reply"`,
		}, "\n"))
		if o, _ := r.outcome("deliv-fail", 1); o != "FAIL" {
			t.Fatalf("deliv-fail round 1 = %s, want FAIL", o)
		}
		_, err := r.munsu("delivery", "retry", "deliv-fail", "--plugin", "git-delivery")
		assertRefused(t, "delivery retry on failed review", err, "", "FAIL")

		// Valid task while remote is offline -> delivery records retryable failure.
		r.must("start", "deliv1", "--layout", "r2deliv", "-m", strings.Join([]string{
			`soldier: printf 'deliver-me\n' > deliv.txt && git add deliv.txt && git commit -qm deliv && munsu done -m deliv`,
			`reviewer: echo 'PASS ship' > "$FAKE_DIR/reply"`,
		}, "\n"))
		o, sha := r.outcome("deliv1", 1)
		if o != "PASS" || len(sha) != 40 {
			t.Fatalf("deliv1 round 1 = (%s, %s), want PASS", o, sha)
		}

		r.waitFor("git-delivery failure recorded", 45*time.Second, func() bool {
			st, ok := r.readDelivery("deliv1", "git-delivery")
			return ok && st.SHA == sha && !st.Complete && strings.Contains(st.Status, "delivery failed")
		})

		// Refusal: seat cannot invoke delivery retry.
		_, stderr, err := r.munsuAsSeat("deliv1", "soldier-1", "delivery", "retry", "deliv1", "--plugin", "git-delivery")
		assertRefused(t, "seat delivery retry", err, stderr, "lead")

		// Simulate uncertain outcome on disk, restore remote, then retry via lead CLI (auto-selecting single plugin).
		noErr(t, store.WriteYAML(r.taskDir("deliv1").Delivery("git-delivery"), deliveryYAML{
			SHA:       sha,
			Status:    "previous delivery attempt was interrupted with uncertain outcome",
			Uncertain: true,
		}))
		noErr(t, os.Rename(bareBackup, bareRemote))

		retryOut := r.must("delivery", "retry", "deliv1")
		var retryRes struct {
			Task      string `json:"task"`
			Plugin    string `json:"plugin"`
			SHA       string `json:"sha"`
			Complete  bool   `json:"complete"`
			Uncertain bool   `json:"uncertain"`
		}
		noErr(t, json.Unmarshal([]byte(retryOut), &retryRes))
		if !retryRes.Complete || retryRes.Uncertain || retryRes.SHA != sha || retryRes.Plugin != "git-delivery" {
			t.Fatalf("delivery retry = %+v, want complete=true uncertain=false sha=%s plugin=git-delivery", retryRes, sha)
		}
		delivRef := r.gitDeliveryRef("deliv1")
		if got := r.remoteRefSHA(bareRemote, delivRef); got != sha {
			t.Fatalf("bare remote %s = %q, want %s", delivRef, got, sha)
		}

		// Subsequent retry is idempotent and does not re-run review.
		retryOut2 := r.must("delivery", "retry", "deliv1", "--plugin", "git-delivery")
		var retryRes2 struct {
			SHA      string `json:"sha"`
			Complete bool   `json:"complete"`
		}
		noErr(t, json.Unmarshal([]byte(retryOut2), &retryRes2))
		if !retryRes2.Complete || retryRes2.SHA != sha {
			t.Fatalf("second delivery retry = %+v, want idempotent complete=true sha=%s", retryRes2, sha)
		}
		if tk, ok := r.task("deliv1"); !ok || len(tk.Rounds) != 1 {
			t.Fatalf("delivery retry re-ran review: rounds=%+v", tk.Rounds)
		}
	})

	// 6. Lossless Stop (Refusal + Nearest-Valid Control)
	t.Run("LosslessStop", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		installR2Harness(t, r)

		r.write(munsuOf(r.home).Layouts("r2stop.yaml"), `name: r2stop
roles:
  soldier:  {harness: r2fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r2fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
watch: {review_timeout: 1m}
`)
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2stop")
		r.must("harness", "verify", "r2fake", "--project", "app", "--layout", "r2stop", "--headless")

		r.must("start", "stop1", "--layout", "r2stop", "-m", strings.Join([]string{
			`soldier: printf 'committed\n' > work.txt && git add work.txt && git commit -qm work && munsu done -m work`,
			`reviewer: echo 'PASS clean' > "$FAKE_DIR/reply"`,
		}, "\n"))
		o, sha := r.outcome("stop1", 1)
		if o != "PASS" || len(sha) != 40 {
			t.Fatalf("stop1 round 1 = (%s, %s), want PASS", o, sha)
		}

		sSeat, err := r.seatDir("stop1", "soldier-1").Seat()
		noErr(t, err)
		dirtyMod := filepath.Join(sSeat.Tree.Path, "work.txt")
		dirtyUntracked := filepath.Join(sSeat.Tree.Path, "untracked-note.txt")
		r.write(dirtyMod, "committed\nuncommitted edit\n")
		r.write(dirtyUntracked, "keep me safe\n")

		// Refusal 1: dirty worktree (modified + untracked) refuses stop and preserves all files intact.
		_, err = r.munsu("stop", "stop1")
		assertRefused(t, "stop with dirty worktree", err, "", "--discard")
		if got := read(dirtyMod); got != "committed\nuncommitted edit\n" {
			t.Fatalf("modified file lost after refused stop: %q", got)
		}
		if got := read(dirtyUntracked); got != "keep me safe\n" {
			t.Fatalf("untracked file lost after refused stop: %q", got)
		}

		// Clean dirty files, leaving the unmerged commit on munsu/stop1-soldier-1.
		noErr(t, os.Remove(dirtyUntracked))
		r.git(sSeat.Tree.Path, "checkout", "--", "work.txt")

		// Refusal 2: unmerged commit on writer branch refuses stop and preserves branch & commit intact.
		_, err = r.munsu("stop", "stop1")
		assertRefused(t, "stop with unmerged commit", err, "", "--discard")
		if got := r.git(r.repo, "rev-parse", "munsu/stop1-soldier-1"); got != sha {
			t.Fatalf("writer branch lost after refused stop: got %s want %s", got, sha)
		}

		// Nearest-valid control: merge exact reviewed SHA into base branch -> munsu stop succeeds cleanly.
		r.git(r.repo, "merge", "-q", "--no-edit", sha)
		r.must("stop", "stop1")
		if _, ok := r.task("stop1"); ok {
			t.Fatal("stop1 still listed after clean stop")
		}
		if got := r.git(r.repo, "show", "main:work.txt"); got != "committed" {
			t.Fatalf("main:work.txt = %q, want committed", got)
		}
	})
}
