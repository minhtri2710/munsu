#!/bin/sh
# darwin.sh <sha> [mac|e2e|all] [tag]: the darwin lanes (mac lane 1+2, e2e
# tmux/herdr/gate/rex) for one SHA of the repo this script lives in, run natively on beos-max under
# ~/munsu-lanes (darwin-wrap.pl, darwin-body.sh beside this script). Under its lock it first sweeps
# what earlier runs left on beos-max, then waits on the load gate, then runs. Logs land in
# ~/.paseo/reports/munsu/remote-lanes/<sha7>-<tag>/ with
# LANE1/LANE2/TMUX/HERDR/GATE/REX EXIT lines (or "rex: NOT RUN"); the last line is DARWIN EXIT=<rc>.
# beos-max unreachable = the lane FAILS (exit 4); there is no local fallback. One run at a time:
# the lock ~/.paseo/locks/munsu-darwin names its holder by pid and ps lstart, and a run reclaims
# it from a holder that is gone. The source goes over ssh stdin as a git archive of the SHA; the
# remote run dir is removed on every exit. A SIGKILLed runner skips its trap, so a local guard ends
# ssh within 2 s of its death, and darwin-wrap.pl's heartbeat turns the dead ssh into SIGPIPE and a
# teardown. A silent network drop ends ssh after 60 s (ServerAlive 15 s x 4); the remote run then
# dies by SIGPIPE once the connection closes, or the next run ends its orphaned wrapper.
# Exit: 0 green, 1 a lane failed, 2 usage, 3 lock or sweep, 4 unreachable,
# 5 no result came back, 124 bound, 143 interrupted.
set -u
H=$(cd "$(dirname "$0")" && pwd) && M=$(git -C "$H" rev-parse --show-toplevel) || exit 2
SHA=$(git -C "$M" rev-parse --verify -q "${1:-}^{commit}") || { echo "usage: darwin.sh <sha> [mac|e2e|all] [tag]"; exit 2; }
PART=${2:-all} TAG=${3:-remote}
case $PART in (mac|e2e|all) ;; (*) echo "usage: darwin.sh <sha> [mac|e2e|all] [tag]"; exit 2;; esac
case $TAG in (''|*[!A-Za-z0-9._-]*) echo "tag: letters, digits, . _ - only"; exit 2;; esac
S7=$(printf %.7s "$SHA")
O=$HOME/.paseo/reports/munsu/remote-lanes/$S7-$TAG
mkdir -p "$O" || exit 2
# A run writes the run dir only once it holds the lock; until then say prints to stdout alone, so a
# rerun of the same sha and tag leaves a running lane's logs alone.
RL=/dev/null
say() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$RL"; }
SSH='ssh -q -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 beos-max'
# load prints beos-max's 1, 5 and 15 minute load average.
load() { $SSH sysctl -n vm.loadavg 2>/dev/null | tr -d '{}' | awk '{print $1, $2, $3}'; }
LK=$HOME/.paseo/locks/munsu-darwin
MX=$LK.mutex
# lst prints pid $1's start time in one form whatever the caller's TZ and locale: another run reads
# the holder record.
lst() { LC_ALL=C TZ=UTC0 ps -o lstart= -p "$1" 2>/dev/null; }
ME="$$	$(lst $$)"
mkdir -p "$HOME/.paseo/locks"
# HX: set after mkdir, cleared before rmdir; a signal in either gap fails closed (mutex left held):
# stop's rel then waits 15 min on that mutex and prints DARWIN EXIT=3.
HX=
lock() { m=0; until mkdir "$MX" 2>/dev/null; do m=$((m+1)); [ $m -gt 900 ] && { say "ABORT: $MX held 15m"; say "DARWIN EXIT=3"; exit 3; }; sleep 1; done; HX=1; }
unlock() { HX=; rmdir "$MX"; }
live() { [ -f "$LK/holder" ] && IFS='	' read -r p s < "$LK/holder" && [ -n "$p" ] && [ "$(lst "$p")" = "$s" ]; }
# rel removes the lock if its holder is this run. Under HX it skips lock(), so stop, run by a signal
# inside rel, does not wait on its own mutex.
rel() { [ -n "$HX" ] || lock; [ "$(cat "$LK/holder" 2>/dev/null)" = "$ME" ] && rm -rf "$LK"; unlock; }
# nap sleeps 30 s in 1 s steps: a trap waits for the foreground sleep, so this bounds its delay to 1 s.
nap() { j=0; while [ $j -lt 30 ]; do sleep 1; j=$((j+1)); done; }
P=
# stop marks .stop only while its own remote run is up: during the lock wait the run dir may be
# another run's.
stop() { trap '' TERM INT HUP; say "INTERRUPTED: ending the remote run"; [ -n "$P" ] && { : > "$O/.stop"; wait $P; }; say "load at end (1 5 15 min): $(load)"; rel; say "DARWIN EXIT=143"; exit 143; }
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
  n=$((n+1)); [ $n -gt 120 ] && { say "ABORT: lock still held after 60m"; say "DARWIN EXIT=3"; exit 3; }; nap
done
(cd "$O" && rm -f runner.log remote.log rc body.log load.txt mac.txt mac.json mac.slow lane2.rc sha.txt e2e.txt tmux.log herdr.log gate-tests.log rex.log .stop)
RL=$O/runner.log
say "sha $SHA part $PART, host beos-max ~/munsu-lanes"
$SSH true 2>/dev/null || { say "ABORT: beos-max unreachable; the darwin lane fails closed"; rel; say "DARWIN EXIT=4"; exit 4; }
WRAP=$(base64 < "$H/darwin-wrap.pl" | tr -d '\n')
BODY=$(base64 < "$H/darwin-body.sh" | tr -d '\n')
# G runs a command for runner r and ends it with TERM (exit 124) once r is gone, file s exists or
# t seconds pass: a SIGKILLed runner skips its trap, so this ends its ssh within 1 s of its death.
G='$r=shift; $s=shift; $t=time+shift; $p=fork; if(!$p){exec @ARGV or exit 127} while(1){ if(waitpid($p,1)>0){exit(($?&127)?128+($?&127):$?>>8)} if(!kill(0,$r) || -e $s || time>$t){kill("TERM",$p); waitpid($p,0); exit 124} sleep 1 }'
# The sweep comes before the load gate, so an orphaned body from an earlier run adds no load
# while this run waits. It is guarded like the run and bounded at 300 s; any failure aborts.
perl -e "$G" $$ "$O/.stop" 300 $SSH "exec /usr/bin/perl -MMIME::Base64 -e 'eval decode_base64 shift; die \$@ if \$@; exit 99' $WRAP sweep" < /dev/null 2>>"$O/remote.log" &
P=$!
wait $P; r=$?; P=
[ $r -eq 0 ] || { sed -i '' '/^hb$/d' "$O/remote.log"; say "ABORT: the sweep on beos-max failed (rc $r; 124 is its 300s bound); see $O/remote.log"; rel; say "DARWIN EXIT=3"; exit 3; }
say "swept earlier runs on beos-max"
# Over 20 at the 1-minute mark the run waits up to 10 min for the load to drop, then starts anyway.
n=0
while a=$(load) && [ -n "$a" ] && awk -v l="${a%% *}" 'BEGIN{exit !(l > 20)}'; do
  [ $n -ge 20 ] && { say "load $a still over 20 after 10m; starting anyway"; break; }
  [ $n -eq 0 ] && say "load $a over 20; waiting up to 10m"
  n=$((n+1)); nap
done
say "load at start (1 5 15 min): $(load)"
say "run on beos-max (bound 3600s), remote run dir ~/munsu-lanes/r/$S7-$$"
( git -C "$M" archive "$SHA" | perl -e "$G" $$ "$O/.stop" 3660 \
  $SSH \
  "exec /usr/bin/perl -MMIME::Base64 -e 'eval decode_base64 shift; die \$@ if \$@; exit 99' $WRAP $S7-$$ $PART $SHA $BODY" 2>>"$O/remote.log" | tar -x -C "$O" ) &
P=$!
# A trapped signal interrupts wait, so the trap runs while the remote run is still going.
wait $P; P=
sed -i '' '/^hb$/d' "$O/remote.log"
if [ -f "$O/rc" ]; then rc=$(cat "$O/rc"); rm -f "$O/rc"; else say "FAIL: no result came back from beos-max; see $O/remote.log"; tail -5 "$O/remote.log"; rc=5; fi
if [ -f "$O/lane2.rc" ]; then
  "$H/json-text.sh" "$O/mac.json" >> "$O/mac.txt"; echo "LANE2 EXIT=$(cat "$O/lane2.rc")" >> "$O/mac.txt"; rm -f "$O/lane2.rc"
  "$H/json-slow.sh" "$O/mac.json" > "$O/mac.slow"
fi
[ -f "$O/mac.txt" ] && { say "mac $O/mac.txt"; grep -E '^LANE[12] EXIT' "$O/mac.txt" | tee -a "$O/runner.log"; }
[ -f "$O/e2e.txt" ] && tee -a "$O/runner.log" < "$O/e2e.txt"
for f in tmux herdr gate-tests rex; do
  [ -f "$O/$f.log" ] || continue
  { echo "== $f"; grep -E '^e2e: real session|^ok|^FAIL|^--- FAIL' "$O/$f.log"; echo "PASS $(grep -c '^--- PASS' "$O/$f.log") FAIL $(grep -c '^--- FAIL' "$O/$f.log") SKIP $(grep -c '^--- SKIP' "$O/$f.log")"; } | tee -a "$O/runner.log"
done
[ -f "$O/load.txt" ] && tee -a "$O/runner.log" < "$O/load.txt"
say "load at end (1 5 15 min): $(load)"
rel
say "DARWIN EXIT=$rc"
exit $rc
