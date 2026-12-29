#!/bin/sh
# darwin.sh <sha> [mac|e2e|all] [tag]: the darwin lanes (mac lane 1+2 and latency, e2e
# tmux/herdr/gate/rex) for one SHA of the repo this script lives in, run on this host from a git
# archive of the SHA. Logs land in ~/.cache/munsu-lanes/reports/darwin/<sha7>-<tag>/ with
# LANE1/LATENCY/LANE2/TMUX/HERDR/GATE/REX EXIT lines; the last line of runner.log is DARWIN EXIT=<rc>.
# One run at a time: the lock ~/.cache/munsu-lanes/locks/munsu-darwin names its holder by pid and ps lstart,
# and a run reclaims it from a holder that is gone.
# The run dir ~/.cache/munsu-lanes/<sha7>-<pid> holds the source, HOME, TMUX_TMPDIR, GOCACHE (its own,
# removed with it: a shared cache kept a copy per run dir path and filled the disk, 2026-10-27) and
# .holder, the runner's pid and ps lstart; TMPDIR is
# <DARWIN_USER_TEMP_DIR>m.<pid>, short because a tmux socket path holds at most 103 bytes and
# outside the real home because scripts/pty-capture.sh refuses a temp dir inside it. The body runs
# in its own process group (lib.sh GUARD). On every exit but SIGKILL the run ends that group, each
# tmux, herdr or Rex server on a socket in the run dir or in an e2e root the run made (by the root's
# owner record), runs the e2e suite's own sweep of roots whose owner is gone, and removes both
# dirs. SIGKILL of the runner ends the body group within 1 s but leaves the dirs and servers; the
# next run, under the lock, tears down each run dir whose .holder names a gone runner.
# A run touches only its run dir, its TMPDIR, the e2e suite's /tmp/munsu-e2e.* roots, the tmux, herdr
# and Rex servers on sockets in those dirs, the go module cache, the munsu-darwin lock and its log
# dir. TestRexLive runs the rex on PATH under sandbox-exec, lists the top-level names of the Human's
# DARWIN_USER_CACHE_DIR and DARWIN_USER_TEMP_DIR, and reads the Human's own Rex dirs that
# e2e/testdata/rex.sb fences, trying a create and a modify in each that the sandbox must refuse.
# It signals only processes it recorded, never by pkill or killall, and never another project's
# files or processes or a server it did not start.
# Exit: 0 green, 1 a lane failed, 2 usage, a missing tool, a shellcheck other than lib.sh SCV or
# a staticcheck other than lib.sh STV, 3 lock, 124 bound, 143 interrupted.
set -u
H=$(cd "$(dirname "$0")" && pwd) && M=$(git -C "$H" rev-parse --show-toplevel) || exit 2
# shellcheck disable=SC1091
. "$H/lib.sh"
SHA=$(git -C "$M" rev-parse --verify -q "${1:-}^{commit}") || { echo "usage: darwin.sh <sha> [mac|e2e|all] [tag]"; exit 2; }
PART=${2:-all} TAG=${3:-local}
case $PART in (mac|e2e|all) ;; (*) echo "usage: darwin.sh <sha> [mac|e2e|all] [tag]"; exit 2;; esac
case $TAG in (''|*[!A-Za-z0-9._-]*) echo "tag: letters, digits, . _ - only"; exit 2;; esac
# Each tool the part runs is checked before the lock, so a missing one stops the run here rather
# than after the lanes before it. A rex not on PATH is taken from Rex.app when it is there.
RX="/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS"
[ "$PART" = mac ] || command -v rex >/dev/null || ! [ -x "$RX/rex" ] || { PATH=$RX:$PATH; echo "rex is not on PATH; using $RX/rex"; }
# mac runs ./scripts, whose TestPtyCapture needs tmux, and shellcheck and staticcheck in lane 1.
case $PART in (mac) need='go jq tmux shellcheck staticcheck';; (e2e) need='go tmux herdr rex';; (*) need='go jq tmux shellcheck staticcheck herdr rex';; esac
miss=''; for x in $need; do command -v "$x" >/dev/null || miss="$miss $x"; done
[ -z "$miss" ] || { echo "missing on PATH:$miss; install it, then run darwin.sh again"; exit 2; }
case " $need " in (*" shellcheck "*)
  v=$(shellcheck --version | sed -n 's/^version: //p')
  [ "$v" = "$SCV" ] || { echo "shellcheck $v on PATH, want $SCV (lib.sh SCV, as in the linux image); install it, then run darwin.sh again"; exit 2; }
  v=$(staticcheck -version | sed -n 's/^staticcheck //p')
  [ "$v" = "$STV (${STM#v})" ] || { echo "staticcheck $v on PATH, want $STV (${STM#v}) (lib.sh STV and STM, as in the linux image); install it, then run darwin.sh again"; exit 2; };;
esac
S7=$(printf %.7s "$SHA")
UT=$(getconf DARWIN_USER_TEMP_DIR)
case $UT in (/*/) ;; (*) echo "no DARWIN_USER_TEMP_DIR"; exit 2;; esac
T=${UT}m.$$ R=$HOME/.cache/munsu-lanes/$S7-$$
# The longest socket path the e2e makes under TMPDIR; over 100 bytes the run refuses to start.
[ $((${#T} + 33)) -le 100 ] || { echo "TMPDIR $T leaves no room for a tmux socket under 100 bytes"; exit 2; }
O=$HOME/.cache/munsu-lanes/reports/darwin/$S7-$TAG
mkdir -p "$O" || exit 2
# A run writes the log only once it holds the lock; until then say prints to stdout alone, so a
# rerun of the same sha and tag leaves a running lane's logs alone.
RL=/dev/null
say() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$RL"; }
quit() { say "load: $(uptime)"; say "DARWIN EXIT=$1"; exit "$1"; }
LK=$HOME/.cache/munsu-lanes/locks/munsu-darwin
# shellcheck disable=SC2034
MX=$LK.mutex
ME=$(rec)
UID_ME=$(id -u)
own() { [ "$(stat -f %u "$1" 2>/dev/null)" = "$UID_ME" ]; }
mkdir -p "$HOME/.cache/munsu-lanes/locks"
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
    if ! [ -d "$d" ] || [ -L "$d" ] || grep -qxF "$d" "$R/e2e-before"; then continue; fi
    p=$(sed -n "s/^program: *['\"]*\([^ '\"]*\).*/\1/p" "$d/owner" 2>/dev/null | head -1)
    case $p in ("$T"/*) echo "$d";; esac
  done
}
# servers prints "tmux <socket>", "herdr <socket>" and "rex <socket>" for each existing socket (no
# symlink) a run's servers listen on, by the paths the lane and the e2e give them: the lane's (run
# dir h and tmux), the rig dirs of the run's e2e roots and the TestEnd roots, end*, in TMPDIR (HOME
# and TMUX_TMPDIR of each rig are its own h and tmux, and TestRexLive's server listens on its s.sock).
servers() {
  u=$(id -u)
  { echo "tmux $R/tmux/tmux-$u/default"; echo "tmux $T/tmux-$u/default"; echo "herdr $R/h/.config/herdr/herdr.sock"
    for x in $(roots | sed 's|$|/*|') "$T"/end*; do
      [ -d "$x" ] && [ ! -L "$x" ] || continue
      echo "tmux $x/tmux/lead"; echo "rex $x/s.sock"; echo "tmux $x/h/.munsu/tmux.sock"; echo "tmux $x/tmux/tmux-$u/default"; echo "herdr $x/h/.config/herdr/herdr.sock"
    done; } | while read -r k s; do [ -S "$s" ] && [ ! -L "$s" ] && echo "$k $s"; done
}
# down tears the run down after its body group is gone, and removes the run's dirs.
down() {
  [ -n "$MADE" ] || return 0
  servers | while read -r k s; do
    case $k in
    tmux) perl -e 'alarm 10; exec @ARGV' tmux -S "$s" kill-server </dev/null >/dev/null 2>&1; say "tmux server on $s: kill-server rc=$?";;
    herdr) HERDR_SOCKET_PATH=$s perl -e 'alarm 10; exec @ARGV' herdr server stop </dev/null >/dev/null 2>&1; say "herdr server on $s: server stop rc=$?";;
    # The rig's own sandboxed rex wrapper, which TestRexLive writes before it starts the server; it
    # runs only when the e2e root, the rig, its bin and the wrapper are this user's and neither bin nor
    # the wrapper is a symlink, so no other user plants it and no rex outside the sandbox runs.
    rex) g=${s%/s.sock} w=${s%/s.sock}/bin/rex
      if own "${g%/*}" && own "$g" && [ ! -L "$g/bin" ] && own "$g/bin" && [ -f "$w" ] && [ ! -L "$w" ] && own "$w"; then (renv perl -e 'alarm 10; exec @ARGV' "$w" -S "unix://$s" --autostart=false server stop) </dev/null >/dev/null 2>&1; say "rex server on $s: server stop rc=$?"
      else say "rex server on $s: no wrapper of this user at $w; not stopped here"; fi;;
    esac
  done
  rt=$(roots)
  if [ -n "$rt" ] && [ -d "$R/src/e2e" ]; then
    (cd "$R/src" && renv perl -e 'alarm 600; exec @ARGV' go test -count=1 -run '^$' ./e2e/) >> "$O/teardown.log" 2>&1
    r=$?
    say "e2e sweep of $(printf '%s' "$rt" | tr '\n' ' '): rc=$r"
  fi
  rt=$(roots)
  if [ -z "$rt" ]; then say "no e2e root left"; else say "LEFT e2e roots: $(printf '%s' "$rt" | tr '\n' ' ')"; fi
  cd / && rm -rf "$R" "$T" && say "removed $R and $T"
}
# renv execs a command (call it in a subshell, or in the background, where $! is then that command)
# in the run's private env: what the host's terminal and harness set is unset, every HERDR_VARS name
# and every REX_ name among it, and HOME and TMUX_TMPDIR (so the default herdr socket too) are in the
# run dir.
renv() {
  # shellcheck disable=SC2086,SC2046
  unset $HERDR_VARS $(env | sed -n 's/^\(REX_[A-Za-z0-9_]*\)=.*/\1/p') TMUX TMUX_PANE NO_COLOR GOFLAGS GOENV GOTMPDIR
  exec env \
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

P='' MADE=''
# shellcheck disable=SC2329
stop() { trap '' TERM INT HUP; say "INTERRUPTED: ending the run"; [ -n "$P" ] && { kill "$P" 2>/dev/null; wait "$P"; P=''; }; down; rel; quit 143; }
trap 'runner || exit 143; stop' TERM INT HUP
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
(cd "$O" && rm -f runner.log body.log mac.txt mac.json mac.slow latency.json lane2.rc sha.txt e2e.txt tmux.log herdr.log gate-tests.log rex.log teardown.log)
RL=$O/runner.log
say "sha $SHA part $PART, run dir $R, TMPDIR $T"
say "load: $(uptime)"
GP=$(go env GOPATH)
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
[ -f "$O/mac.txt" ] && { say "mac $O/mac.txt"; grep -E '^(LANE[12]|LATENCY) EXIT' "$O/mac.txt" | tee -a "$O/runner.log"; }
[ -f "$O/e2e.txt" ] && tee -a "$O/runner.log" < "$O/e2e.txt"
summaries "$O" | tee -a "$O/runner.log"
down
rel
quit $rc
