# shellcheck shell=sh
# The lane library, sourced by linux.sh and darwin.sh from the dir they live in and by
# darwin-body.sh from the snapshot's copy. It is plain sh. lock calls the sourcing script's say (one
# log line) and quit <rc> (its EXIT line, then exit), and takes its mutex dir from MX.

# lst prints pid $1's start time in one form whatever the caller's TZ and locale, so a holder
# record one run writes another can read. rec prints this shell's record: pid, tab, lst.
lst() { LC_ALL=C TZ=UTC0 ps -o lstart= -p "$1" 2>/dev/null; }
rec() { printf '%s\t%s\n' $$ "$(lst $$)"; }

# GUARD is a perl program: `perl -e "$GUARD" <runner pid> <seconds> cmd...` runs cmd in its own
# process group and, on every exit of cmd, after seconds, when the runner is gone or on TERM, INT or
# HUP, ends what is left of that group (TERM, 3 s, KILL). It exits with cmd's status, 124 on the
# bound or a gone runner, 143 on a signal.
# shellcheck disable=SC2016,SC2034
GUARD='$r=shift; $t=time+shift; $p=fork; if(!$p){setpgrp(0,0); exec @ARGV or exit 127}
$SIG{$_}=sub{$x=143} for qw(TERM INT HUP);
while(1){ if(waitpid($p,1)>0){$c=($?&127)?128+($?&127):$?>>8; last} if($x||!kill(0,$r)||time>$t){$c=$x||124; last} select(undef,undef,undef,.2) }
sub live{ waitpid($p,1); kill(0,-$p) }
kill("TERM",-$p); for(1..30){last unless live(); select(undef,undef,undef,.1)}
if(live()){kill("KILL",-$p); for(1..30){last unless live(); select(undef,undef,undef,.1)}}
exit $c'

# SCV is the shellcheck version lane 1 runs: darwin.sh refuses any other on PATH and linux.sh
# installs it in the image, so a script is checked by the same rules on both.
# shellcheck disable=SC2034
SCV=0.12.0
# STV is the staticcheck release lane 1 runs and STM its honnef.co/go/tools module version; the two
# together are what `staticcheck -version` prints. darwin.sh refuses any other on PATH and linux.sh
# installs STM in the image.
# shellcheck disable=SC2034
STV=2026.2.2
# shellcheck disable=SC2034
STM=v0.8.2

# nap sleeps 30 s in 1 s steps: a trap waits for the foreground sleep, so this bounds its delay
# to 1 s.
nap() { j=0; while [ $j -lt 30 ]; do sleep 1; j=$((j+1)); done; }

# runner is whether this shell is the script's own, not a subshell it forked: a signal that lands
# in a subshell after its fork and before it resets the traps runs the script's trap there too (bash
# 3.2, macOS /bin/sh), which would free the mutex and write an EXIT line under the runner. Each
# signal trap starts `runner || exit 143;`.
runner() { [ "$(exec sh -c 'echo $PPID')" = $$ ]; }

# HX: set after mkdir, cleared before rmdir; a signal in either gap fails closed (mutex left held).
HX=
lock() { m=0; until mkdir "$MX" 2>/dev/null; do m=$((m+1)); [ $m -gt 900 ] && { say "ABORT: $MX held 15m"; quit 3; }; sleep 1; done; HX=1; }
# shellcheck disable=SC2034
unlock() { HX=; rmdir "$MX"; }

# HERDR_VARS is every HERDR_ name the herdr binary or munsu reads (found by grepping the repo and the
# binary's strings), which a lane run must not inherit from the host's terminal and harness.
HERDR_VARS='HERDR_ACTION HERDR_ACTIVE_PANE_CWD HERDR_ACTIVE_PANE_ID HERDR_ACTIVE_TAB_ID HERDR_ACTIVE_WORKSPACE_ID
HERDR_AGENT_DETECTION_MANIFEST_CATALOG_URL HERDR_BIN_PATH HERDR_CHANNEL HERDR_CLIENT_SOCKET_PATH
HERDR_CONFIG_PATH HERDR_DEBUG_OSC_EVIDENCE HERDR_DEVIN_LIST_JSON HERDR_DISABLE_SOUND HERDR_ENV
HERDR_EXPECTED_BUILD_ID HERDR_FAKE_PRODUCT_ANNOUNCEMENT_BODY HERDR_FAKE_PRODUCT_ANNOUNCEMENT_BODY_FILE
HERDR_FAKE_PRODUCT_ANNOUNCEMENT_ID HERDR_FAKE_PRODUCT_ANNOUNCEMENT_TITLE HERDR_FAKE_UPDATE_NOTES_VERSION
HERDR_FAKE_UPDATE_VERSION HERDR_HOME HERDR_HOOK_INPUT_FILE HERDR_INSTALL_DIR HERDR_INTEGRATION_ID
HERDR_INTEGRATION_VERSION HERDR_LOG HERDR_MACOS_SERVER_CONTEXT HERDR_MANIFEST_URL HERDR_OMP_IDLE_DEBOUNCE_MS
HERDR_OMP_RETRY_GRACE_MS HERDR_PANE_ID HERDR_PANE_RUNTIME_ID HERDR_PLUGIN_ACTION_ID HERDR_PLUGIN_CLICKED_URL
HERDR_PLUGIN_CONFIG_DIR HERDR_PLUGIN_CONTEXT_JSON HERDR_PLUGIN_ENTRYPOINT_ID HERDR_PLUGIN_EVENT
HERDR_PLUGIN_EVENT_JSON HERDR_PLUGIN_ID HERDR_PLUGIN_LINK_HANDLER_ID HERDR_PLUGIN_ROOT HERDR_PLUGIN_STATE_DIR
HERDR_REATTACH_COMMAND HERDR_REMOTE_BINARY HERDR_REMOTE_KEYBINDINGS HERDR_REMOTE_PREFERENCES_IDENTITY
HERDR_RENDER_PROF HERDR_SESSION HERDR_SOCKET_PATH HERDR_STARTUP_CWD HERDR_TAB_ID
HERDR_TEST_HANDOFF_IMPORT_FAIL HERDR_WORKSPACE_ID'
# E2E_UNSET clears what the host's terminal and harness set, which an e2e run must not inherit.
# shellcheck disable=SC2034
E2E_UNSET="unset $(printf '%s' "$HERDR_VARS" | tr '\n' ' ') TMUX TMUX_PANE NO_COLOR"
# e2e prints the go test command line of e2e selection $1 (tmux, herdr, gate or rex), the lists of
# e2e-select.sh (sourced first) in single quotes: a lane prints it into sha.txt and runs that text.
e2e() {
	case $1 in
	tmux) printf '%s\n' "E2E_HOSTS=tmux go test -race -count=1 -p 2 -timeout 20m -skip '$E2E_SKIP|/^herdr\$' -v ./e2e/" ;;
	herdr) printf '%s\n' "E2E_HOSTS=herdr go test -race -count=1 -p 2 -timeout 20m -run '$E2E_HERDR' -skip '/^tmux\$' -v ./e2e/" ;;
	gate) printf '%s\n' "go test -race -count=1 -p 2 -timeout 5m -run '$E2E_GATE' -v ./e2e/" ;;
	rex) printf '%s\n' "E2E_HOSTS=rex go test -race -count=1 -timeout 5m -run '$E2E_REX' -v ./e2e/" ;;
	*) echo "e2e: no selection $1" >&2; return 2 ;;
	esac
}
summaries() {
	for f in tmux herdr gate-tests rex; do
		[ -f "$1/$f.log" ] || continue
		echo "== $f"; grep -E '^e2e: real session|^ok|^FAIL|^--- FAIL' "$1/$f.log"
		echo "PASS $(grep -c '^--- PASS' "$1/$f.log") FAIL $(grep -c '^--- FAIL' "$1/$f.log") SKIP $(grep -c '^--- SKIP' "$1/$f.log")"
	done
}
