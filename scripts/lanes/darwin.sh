#!/bin/sh
# darwin.sh <sha> [mac|e2e|all] [tag]: the darwin lanes (mac lane 1+2, e2e tmux/herdr/gate) for one
# SHA of the repo this script lives in, run on this host from a git archive of the SHA. The rex
# selection never runs: agents may not run rex, and the log says "rex: NOT RUN". Logs land in
# ~/.paseo/reports/munsu/darwin-lanes/<sha7>-<tag>/ with LANE1/LANE2/TMUX/HERDR/GATE EXIT lines;
# the last line of runner.log is DARWIN EXIT=<rc>.
# One run at a time: the lock ~/.paseo/locks/munsu-darwin names its holder by pid and ps lstart,
# and a run reclaims it from a holder that is gone.
# The run dir ~/.cache/munsu-lanes/<sha7>-<pid> holds the source, HOME, TMUX_TMPDIR, GOCACHE (its own,
# removed with it: a shared cache kept a copy per run dir path and filled the disk, 2026-10-27) and
# .holder, the runner's pid and ps lstart; TMPDIR is
# <DARWIN_USER_TEMP_DIR>m.<pid>, short because a tmux socket path holds at most 103 bytes and
# outside the real home because scripts/pty-capture.sh refuses a temp dir inside it. The body runs
# in its own process group (lib.sh GUARD). On every exit but SIGKILL the run ends that group, each
# tmux or herdr server on a socket in the run dir or in an e2e root the run made (by the root's
# owner record), runs the e2e suite's own sweep of roots whose owner is gone, and removes both
# dirs. SIGKILL of the runner ends the body group within 1 s but leaves the dirs and servers; the
# next run, under the lock, tears down each run dir whose .holder names a gone runner.
# Exit: 0 green, 1 a lane failed, 2 usage, 3 lock, 124 bound, 143 interrupted.
set -u
H=$(cd "$(dirname "$0")" && pwd) && M=$(git -C "$H" rev-parse --show-toplevel) || exit 2
. "$H/lib.sh"
SHA=$(git -C "$M" rev-parse --verify -q "${1:-}^{commit}") || { echo "usage: darwin.sh <sha> [mac|e2e|all] [tag]"; exit 2; }
PART=${2:-all} TAG=${3:-local}
case $PART in (mac|e2e|all) ;; (*) echo "usage: darwin.sh <sha> [mac|e2e|all] [tag]"; exit 2;; esac
case $TAG in (''|*[!A-Za-z0-9._-]*) echo "tag: letters, digits, . _ - only"; exit 2;; esac
S7=$(printf %.7s "$SHA")
UT=$(getconf DARWIN_USER_TEMP_DIR)
case $UT in (/*/) ;; (*) echo "no DARWIN_USER_TEMP_DIR"; exit 2;; esac
T=${UT}m.$$ R=$HOME/.cache/munsu-lanes/$S7-$$
# The longest socket path the e2e makes under TMPDIR; over 100 bytes the run refuses to start.
[ $((${#T} + 33)) -le 100 ] || { echo "TMPDIR $T leaves no room for a tmux socket under 100 bytes"; exit 2; }
O=$HOME/.paseo/reports/munsu/darwin-lanes/$S7-$TAG
mkdir -p "$O" || exit 2
# A run writes the log only once it holds the lock; until then say prints to stdout alone, so a
# rerun of the same sha and tag leaves a running lane's logs alone.
RL=/dev/null
say() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$RL"; }
quit() { say "DARWIN EXIT=$1"; exit "$1"; }
LK=$HOME/.paseo/locks/munsu-darwin
MX=$LK.mutex
ME=$(rec)
mkdir -p "$HOME/.paseo/locks"
live() { [ -f "$LK/holder" ] && IFS='	' read -r p s < "$LK/holder" && [ -n "$p" ] && [ "$(lst "$p")" = "$s" ]; }
# rel removes the lock if its holder is this run. Under HX it skips lock(), so stop, run by a signal
# inside rel, does not wait on its own mutex; a signal in lock's or unlock's gap leaves the mutex
# held, so stop's rel then waits 15 min on it and prints DARWIN EXIT=3.
rel() { [ -n "$HX" ] || lock; [ "$(cat "$LK/holder" 2>/dev/null)" = "$ME" ] && rm -rf "$LK"; unlock; }

# roots: the e2e roots this run made. A root is the run's when the e2e suite's owner record in it
# names, as program, a test binary go built under the run's TMPDIR: a root another process made
# during the run is not.
roots() {
  for d in /tmp/munsu-e2e.*; do
    [ -d "$d" ] && [ ! -L "$d" ] && ! grep -qxF "$d" "$R/e2e-before" || continue
    p=$(sed -n "s/^program: *['\"]*\([^ '\"]*\).*/\1/p" "$d/owner" 2>/dev/null | head -1)
    case $p in ("$T"/*) echo "$d";; esac
  done
}
# servers prints "tmux <socket>" and "herdr <socket>" for each existing socket (no symlink) a run's
# servers listen on, by the paths the lane and the e2e give them: the lane's (run dir h and tmux),
# the rig dirs of the run's e2e roots and the TestEnd roots, end*, in TMPDIR (HOME and TMUX_TMPDIR
# of each rig are its own h and tmux).
servers() {
  u=$(id -u)
  { echo "tmux $R/tmux/tmux-$u/default"; echo "tmux $T/tmux-$u/default"; echo "herdr $R/h/.config/herdr/herdr.sock"
    for x in $(roots | sed 's|$|/*|') "$T"/end*; do
      [ -d "$x" ] && [ ! -L "$x" ] || continue
      echo "tmux $x/tmux/lead"; echo "tmux $x/h/.munsu/tmux.sock"; echo "tmux $x/tmux/tmux-$u/default"; echo "herdr $x/h/.config/herdr/herdr.sock"
    done; } | while read -r k s; do [ -S "$s" ] && [ ! -L "$s" ] && echo "$k $s"; done
}
# down tears the run down after its body group is gone, and removes the run's dirs.
down() {
  [ -n "$MADE" ] || return 0
  servers | while read -r k s; do
    case $k in
    tmux) perl -e 'alarm 10; exec @ARGV' tmux -S "$s" kill-server >/dev/null 2>&1; say "tmux server on $s: kill-server rc=$?";;
    herdr) HERDR_SOCKET_PATH=$s perl -e 'alarm 10; exec @ARGV' herdr server stop >/dev/null 2>&1; say "herdr server on $s: server stop rc=$?";;
    esac
  done
  rt=$(roots)
  if [ -n "$rt" ] && [ -d "$R/src/e2e" ]; then
    (cd "$R/src" && renv perl -e 'alarm 600; exec @ARGV' go test -count=1 -run '^$' ./e2e/) >> "$O/teardown.log" 2>&1
    say "e2e sweep of $(echo $rt): rc=$?"
  fi
  rt=$(roots)
  [ -z "$rt" ] && say "no e2e root left" || say "LEFT e2e roots: $(echo $rt)"
  cd / && rm -rf "$R" "$T" && say "removed $R and $T"
}
# renv execs a command (call it in a subshell, or in the background, where $! is then that command)
# in the run's private env: what the host's terminal and harness set is unset, every HERDR_ name the
# herdr binary or munsu reads among it (found by grepping the repo and the binary's strings),
# HOME and TMUX_TMPDIR (so the default herdr socket too) are in the run dir.
renv() {
  exec env \
    -u HERDR_ACTION -u HERDR_ACTIVE_PANE_CWD -u HERDR_ACTIVE_PANE_ID -u HERDR_ACTIVE_TAB_ID -u HERDR_ACTIVE_WORKSPACE_ID \
    -u HERDR_AGENT_DETECTION_MANIFEST_CATALOG_URL -u HERDR_BIN_PATH -u HERDR_CHANNEL -u HERDR_CLIENT_SOCKET_PATH -u HERDR_CONFIG_PATH \
    -u HERDR_DEBUG_OSC_EVIDENCE -u HERDR_DEVIN_LIST_JSON -u HERDR_DISABLE_SOUND -u HERDR_ENV -u HERDR_EXPECTED_BUILD_ID \
    -u HERDR_FAKE_PRODUCT_ANNOUNCEMENT_BODY -u HERDR_FAKE_PRODUCT_ANNOUNCEMENT_BODY_FILE -u HERDR_FAKE_PRODUCT_ANNOUNCEMENT_ID \
    -u HERDR_FAKE_PRODUCT_ANNOUNCEMENT_TITLE -u HERDR_FAKE_UPDATE_NOTES_VERSION -u HERDR_FAKE_UPDATE_VERSION -u HERDR_HOME \
    -u HERDR_HOOK_INPUT_FILE -u HERDR_INSTALL_DIR -u HERDR_INTEGRATION_ID -u HERDR_INTEGRATION_VERSION -u HERDR_LOG \
    -u HERDR_MACOS_SERVER_CONTEXT -u HERDR_MANIFEST_URL -u HERDR_OMP_IDLE_DEBOUNCE_MS -u HERDR_OMP_RETRY_GRACE_MS -u HERDR_PANE_ID \
    -u HERDR_PANE_RUNTIME_ID -u HERDR_PLUGIN_ACTION_ID -u HERDR_PLUGIN_CLICKED_URL -u HERDR_PLUGIN_CONFIG_DIR \
    -u HERDR_PLUGIN_CONTEXT_JSON -u HERDR_PLUGIN_ENTRYPOINT_ID -u HERDR_PLUGIN_EVENT -u HERDR_PLUGIN_EVENT_JSON -u HERDR_PLUGIN_ID \
    -u HERDR_PLUGIN_LINK_HANDLER_ID -u HERDR_PLUGIN_ROOT -u HERDR_PLUGIN_STATE_DIR -u HERDR_REATTACH_COMMAND -u HERDR_REMOTE_BINARY \
    -u HERDR_REMOTE_KEYBINDINGS -u HERDR_REMOTE_PREFERENCES_IDENTITY -u HERDR_RENDER_PROF -u HERDR_SESSION -u HERDR_SOCKET_PATH \
    -u HERDR_STARTUP_CWD -u HERDR_TAB_ID -u HERDR_TEST_HANDOFF_IMPORT_FAIL -u HERDR_WORKSPACE_ID \
    -u TMUX -u TMUX_PANE -u NO_COLOR -u GOFLAGS -u GOENV -u GOTMPDIR \
    HOME="$R/h" TMPDIR="$T" TMUX_TMPDIR="$R/tmux" GOCACHE="$R/gocache" GOPATH="$GP" GOTOOLCHAIN=local "$@"
}

# sweepold tears down each run dir of an earlier run whose runner is gone (by .holder: pid and ps
# lstart, so a reused pid does not save it); a dir with no readable record or a live runner stays.
sweepold() {
  for d in "$HOME"/.cache/munsu-lanes/*-*; do
    n=${d##*/} pid=${n#*-}
    case $n in ([0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9]*) ;; (*) continue;; esac
    case $pid in (*[!0-9]*) continue;; esac
    [ -d "$d" ] && [ ! -L "$d" ] && IFS='	' read -r p s < "$d/.holder" && [ "$p" = "$pid" ] && [ -n "$s" ] || continue
    [ "$(lst "$p")" = "$s" ] && continue
    say "sweeping $d: its runner $p is gone"
    R=$d T=${UT}m.$pid MADE=1; down; MADE=
  done
}

P= MADE=
stop() { trap '' TERM INT HUP; say "INTERRUPTED: ending the run"; [ -n "$P" ] && { kill $P 2>/dev/null; wait $P; P=; }; down; rel; quit 143; }
trap stop TERM INT HUP
n=0
while :; do
  lock
  if mkdir "$LK" 2>/dev/null; then printf '%s\n' "$ME" > "$LK/holder"; unlock; break; fi
  if ! live; then
    say "reclaiming $LK: holder '$(tr '\t' ' ' < "$LK/holder" 2>/dev/null)' is gone"
    rm -rf "$LK" && mkdir "$LK" && printf '%s\n' "$ME" > "$LK/holder"; unlock; break
  fi
  unlock
  [ $n -eq 0 ] && say "lock held by '$(tr '\t' ' ' < "$LK/holder")'; waiting"
  n=$((n+1)); [ $n -gt 120 ] && { say "ABORT: lock still held after 60m"; quit 3; }; nap
done
(cd "$O" && rm -f runner.log body.log mac.txt mac.json mac.slow lane2.rc sha.txt e2e.txt tmux.log herdr.log gate-tests.log teardown.log)
RL=$O/runner.log
say "sha $SHA part $PART, run dir $R, TMPDIR $T"
GP=$(go env GOPATH)
mkdir -p "$HOME/.cache/munsu-lanes"
R0=$R T0=$T
sweepold
R=$R0 T=$T0
mkdir "$R" || { say "ABORT: cannot make $R"; rel; quit 3; }
MADE=1
rec > "$R/.holder"
mkdir "$R/src" "$R/h" "$R/tmux" "$T" || { say "ABORT: cannot make the dirs of $R and $T"; down; rel; quit 3; }
for d in /tmp/munsu-e2e.*; do [ -e "$d" ] && echo "$d"; done > "$R/e2e-before"
git -C "$M" archive "$SHA" | tar -x -C "$R/src" || { say "ABORT: git archive of $SHA failed"; down; rel; quit 3; }
cd "$R/src" || { down; rel; quit 3; }
say "run (bound 3600s)"
renv perl -e "$GUARD" $$ 3600 sh "$H/darwin-body.sh" "$PART" "$SHA" "$O" > "$O/body.log" 2>&1 &
P=$!
# A trapped signal interrupts wait, so the trap runs while the body is still going.
wait $P; rc=$?; P=
cd /
[ $rc -eq 124 ] && say "the 3600s bound ended the body"
if [ -f "$O/lane2.rc" ]; then
  "$H/json-text.sh" "$O/mac.json" >> "$O/mac.txt"; echo "LANE2 EXIT=$(cat "$O/lane2.rc")" >> "$O/mac.txt"; rm -f "$O/lane2.rc"
  "$H/json-slow.sh" "$O/mac.json" > "$O/mac.slow"
fi
[ -f "$O/mac.txt" ] && { say "mac $O/mac.txt"; grep -E '^LANE[12] EXIT' "$O/mac.txt" | tee -a "$O/runner.log"; }
[ -f "$O/e2e.txt" ] && tee -a "$O/runner.log" < "$O/e2e.txt"
summaries "$O" | tee -a "$O/runner.log"
down
rel
quit $rc
