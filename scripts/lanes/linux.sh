#!/bin/sh
# linux lane: lane 1 + lane 2 for one SHA of the repo this script lives in, in colima profile ci
# on beos-max. Usage: linux.sh <sha> [e2e|e2e-lead] | --sweep. With e2e it runs lane 1 and the
# tmux e2e and gate selections of e2e-select.sh instead of lane 2 (log <sha7>-e2e.log); with
# e2e-lead, lane 1 and TestDoorbellLadder/tmux/lead (log <sha7>-e2elead.log). Logs go to
# ~/.paseo/reports/munsu/linux/; a run appends to its log, first a line "=== linux.sh <mode> run, sha
# <sha>, pid <pid>", so a rerun keeps earlier runs and a run's result is the EXIT line after the last
# such line (chain.sh reads linux.sh's exit code, not the log). At most 2 munsu ci containers run at
# once: each run takes a slot ~/.paseo/locks/munsu-linux-slots/{1,2} (mkdir, under the colima-ci
# mutex) naming its process group, which the runner leads; a slot whose group has no live member is
# reclaimed.
# Runs once per delivery at the exact merge head. beos-max unreachable = the lane FAILS (exit 4);
# there is no local fallback. The ci profile is shared (apex, jay-garden): every use holds the
# local lock ~/.paseo/locks/colima-ci, owner "ci shared holders", one holders/<pid> per run; the
# first holder starts ci, the last stops it. The source goes to the container as a git archive of
# the SHA on stdin; nothing of the checkout is left on beos-max.
# A runner killed without its trap (SIGKILL) cannot clean up, so: a local guard ends ssh within 2 s
# of the runner's death; the remote wrapper removes the container on every exit and writes a
# heartbeat each 60 s, so a dead ssh (no HUP without a pty) becomes SIGPIPE; under the lock each run
# removes each munsu-linux-*-<pid> container no slot records by that pid and its ps lstart. A dead
# last holder leaves ci up until the next run or `linux.sh --sweep`, which stops ci when no live
# holder is left.
# Every ssh sends ServerAlive probes (15 s x 4), so a silently dropped route ends the local side
# after about 60 s; the next run's orphan check then removes the container left behind.
set -u
[ "$(ps -o pgid= -p $$ | tr -d ' ')" = $$ ] || exec perl -e 'setpgrp(0, 0); exec @ARGV' /bin/sh "$0" "$@"
H=$(cd "$(dirname "$0")" && pwd) && M=$(git -C "$H" rev-parse --show-toplevel) || exit 2
ST=$HOME/.paseo
MODE=unit EX=LINUX HX=
if [ "${1:-}" = --sweep ]; then
  SHA='' S7=sweep MODE=sweep EX=SWEEP
else
  SHA=$(git -C "$M" rev-parse --verify "${1:-}^{commit}") || exit 2
  S7=$(printf %.7s "$SHA")
  case ${2:-} in ('') ;; (e2e|e2e-lead) MODE=$2;; (*) echo "usage: linux.sh <sha> [e2e|e2e-lead] | --sweep"; exit 2;; esac
fi
U='unset HERDR_ENV HERDR_SOCKET_PATH HERDR_PANE_ID HERDR_WORKSPACE_ID HERDR_TAB_ID HERDR_BIN_PATH TMUX TMUX_PANE NO_COLOR'
L1='mkdir -p /tmp/src && tar -x -C /tmp/src && cd /tmp/src && uname -sm && id && go version && tmux -V && command -v lsof && go build ./... && go vet ./... && test -z "$(gofmt -l .)" && echo LANE1 OK'
if [ $MODE = e2e ]; then
  . "$H/e2e-select.sh"
  LOG=$ST/reports/munsu/linux/$S7-e2e.log
  NAME=munsu-linux-e2e-$S7-$$
  RUN="$L1 && $U && { E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux\$' -skip '$E2E_SKIP' -v ./e2e/; t=\$?; echo \"TMUX EXIT=\$t\"; go test -count=1 -p 2 -timeout 5m -run '$E2E_GATE' -v ./e2e/; g=\$?; echo \"GATE EXIT=\$g\"; [ \$t -eq 0 ] && [ \$g -eq 0 ]; }"
elif [ $MODE = e2e-lead ]; then
  LOG=$ST/reports/munsu/linux/$S7-e2elead.log
  NAME=munsu-linux-e2elead-$S7-$$
  RUN="$L1 && $U && E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run TestDoorbellLadder/tmux/lead -v ./e2e/"
else
  LOG=$ST/reports/munsu/linux/$S7.log
  NAME=munsu-linux-$S7-$$
  RUN="$L1 && go test -race -count=1 -p 2 -timeout 20m \$(go list ./... | grep -v /e2e)"
fi
RUN=$(printf '%s\n' "$RUN" | base64 | tr -d '\n')
IMG=munsu-linux:go1.27.2-b2
D="docker --context colima-ci"
WRAP=$(base64 <<'PL' | tr -d '\n'
use POSIX ":sys_wait_h";
my ($ctx, $name, @cmd) = @ARGV;
$| = 1;
my $p = fork;
if (!$p) { exec @cmd or exit 127 }
sub rmc { system("docker --context $ctx rm -f $name >/dev/null 2>&1") }
sub z { my $rc = shift; kill 'TERM', $p; rmc(); exit $rc }
$SIG{HUP} = sub { z(129) }; $SIG{TERM} = sub { z(143) }; $SIG{PIPE} = sub { z(141) };
my $n = 0;
while (1) {
  if (waitpid($p, WNOHANG) > 0) { my $s = $?; rmc(); exit(($s & 127) ? 128 + ($s & 127) : $s >> 8) }
  sleep 5;
  print "lane heartbeat\n" unless ++$n % 12;
}
PL
)
# say writes the log and the script's own stdout, kept as fd 3: a trap can run inside an
# `R ... >>"$LOG"` call, whose stdout is the log.
exec 3>&1
say() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$LOG" >&3; }
# quit frees the mutex if this run holds it, writes the run's EXIT line and exits rc $1: every exit
# after the start line has that line, and only one, so a signal between the two is ignored.
quit() { trap '' TERM INT HUP; [ -z "$HX" ] || unlock; say "$EX EXIT=$1"; exit "$1"; }
# R runs one sh command line on beos-max (its login shell is fish, so wrap in /bin/sh -c);
# fish's startup noise goes to ssh's stderr, which is dropped; the command's own stderr is kept.
R() { ssh -q -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 beos-max "/bin/sh -c 'export PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin; $1' 2>&1" 2>/dev/null; }
ci() { R 'colima list -p ci 2>/dev/null' | awk '$1=="ci"{print $2}'; }
mkdir -p "$ST/reports/munsu/linux" || exit 2
say "=== linux.sh $MODE run, sha ${SHA:-none}, pid $$"
trap 'quit 143' TERM INT HUP
say "host beos-max, colima profile ci"
R true || { say "ABORT: beos-max unreachable; the linux lane fails closed, the merge waits"; quit 4; }
LK=$ST/locks/colima-ci
MX=$ST/locks/colima-ci.mutex
SHARED="ci shared holders"
mkdir -p "$ST/locks"
lock() { m=0; until mkdir "$MX" 2>/dev/null; do m=$((m+1)); [ $m -gt 900 ] && { say "ABORT: $MX held 15m"; quit 3; }; sleep 1; done; HX=1; }
# HX: this run holds the mutex. It is cleared before the rmdir, so a signal between the two can
# leave the mutex held but never removes another run's.
unlock() { HX=; rmdir "$MX"; }
# nap sleeps 30 s in 1 s steps: a trap waits for the foreground sleep, so this bounds its delay to 1 s.
nap() { j=0; while [ $j -lt 30 ]; do sleep 1; j=$((j+1)); done; }
# prune's *sh test and the empty holders/<pid> file are shared with apexinvest (scripts/lib/ci-lock.sh)
# and jay-garden (tools/remote/beos-max.sh), which write and prune the same dir; it moves to a
# pid+lstart holder only when all three move together.
prune() { for f in "$LK"/holders/*; do [ -e "$f" ] || continue; case "$(ps -o comm= -p "${f##*/}" 2>/dev/null)" in (*sh) ;; (*) rm "$f";; esac; done; }
SL=$ST/locks/munsu-linux-slots
# lst prints pid $1's start time in one form whatever the caller's TZ and locale: a slot record
# written by one run is read by another.
lst() { LC_ALL=C TZ=UTC0 ps -o lstart= -p "$1" 2>/dev/null; }
# mine: a slot records runner pid $1 with the ps lstart that pid has now, so that runner holds it.
mine() { for i in 1 2; do IFS='	' read -r g s < "$SL/$i/holder" 2>/dev/null && [ "$g" = "$1" ] && [ -n "$s" ] && [ "$(lst "$g")" = "$s" ] && return 0; done; return 1; }
# orphans removes each munsu-linux-*-<pid> container whose runner holds no slot.
orphans() {
  for c in $(R "$D ps -a --filter name=^munsu-linux- --format {{.Names}}"); do
    o=${c##*-}
    mine "$o" || { say "orphan container $c (runner $o gone): removing"; R "$D rm -f $c" >>"$LOG"; }
  done
}
if [ -z "$SHA" ]; then
  lock
  if [ "$(cat "$LK/owner" 2>/dev/null)" != "$SHARED" ]; then
    say "sweep: lock owner is '$(cat "$LK/owner" 2>/dev/null)'; left as is"
  else
    prune
    if [ -n "$(ls -A "$LK/holders" 2>/dev/null)" ]; then
      say "sweep: live holders $(ls "$LK/holders" | tr '\n' ' '); left as is"
    else
      [ "$(ci)" = Running ] && orphans
      say "colima stop ci (sweep: no live holder)"
      if R 'colima stop -p ci' >>"$LOG"; then rm -r "$LK"; else say "WARN: colima stop failed; lock kept"; fi
    fi
  fi
  unlock
  quit 0
fi
SLOT=
# held: the slot's recorded group still has a live member. Its leader is the recorded process
# (pid and ps lstart), or no process has that pid (a pid is not reused while its group lives).
held() {
  IFS='	' read -r g s < "$1/holder" 2>/dev/null || return 1
  now=$(lst "$g")
  [ "$now" = "$s" ] || { [ -z "$now" ] && perl -e 'exit !kill 0, -$ARGV[0]' "$g"; }
}
n=0
while :; do
  lock; mkdir -p "$SL"
  for i in 1 2; do
    if mkdir "$SL/$i" 2>/dev/null; then :
    elif held "$SL/$i"; then continue
    else say "slot $i: holder group '$(tr '\t' ' ' < "$SL/$i/holder" 2>/dev/null)' has no live member; reclaimed"; rm -rf "${SL:?}/$i"; mkdir "$SL/$i"
    fi
    printf '%s\t%s\n' $$ "$(lst $$)" > "$SL/$i/holder"; SLOT=$i; break
  done
  unlock
  [ -n "$SLOT" ] && break
  [ $n -eq 0 ] && say "both munsu-linux slots held; waiting"
  n=$((n+1)); [ $n -gt 60 ] && { say "ABORT: no slot free after 30m"; quit 3; }; nap
done
say "slot $SLOT of 2"
# Only this run removes its own live slot, so freeing it needs no mutex.
trap '[ "$(cut -f1 "$SL/$SLOT/holder" 2>/dev/null)" = $$ ] && rm -rf "$SL/$SLOT"' EXIT
n=0
while :; do
  lock
  if [ -d "$LK" ] && [ "$(cat "$LK/owner" 2>/dev/null)" = "$SHARED" ]; then
    prune; : > "$LK/holders/$$"
    [ "$(ci)" = Running ] || { say "colima start ci (joined)"; R 'colima start -p ci --activate=false' >>"$LOG"; }
    unlock; break
  elif mkdir "$LK" 2>/dev/null; then
    printf '%s\n' "$SHARED" > "$LK/owner"; mkdir "$LK/holders"; : > "$LK/holders/$$"
    [ "$(ci)" = Stopped ] || { say "ABORT: ci on beos-max is '$(ci)' with no lock holder"; rm -r "$LK"; unlock; quit 3; }
    say "colima start ci"
    R 'colima start -p ci --activate=false' >>"$LOG" || { say "ABORT: colima start failed"; R 'colima stop -p ci' >>"$LOG"; rm -r "$LK"; unlock; quit 3; }
    unlock; break
  fi
  unlock
  [ $n -eq 0 ] && say "lock held by: $(cat "$LK/owner" 2>/dev/null); waiting"
  n=$((n+1)); [ $n -gt 60 ] && { say "ABORT: lock still held after 30m"; quit 3; }; nap
done
# release drops this run's holder; under a foreign owner (a "stuck: ..." note) it touches nothing else.
release() {
  lock
  rm -f "$LK/holders/$$"
  if [ "$(cat "$LK/owner" 2>/dev/null)" != "$SHARED" ]; then
    say "lock owner is now: $(cat "$LK/owner" 2>/dev/null); left as is"
  elif prune; [ -z "$(ls -A "$LK/holders" 2>/dev/null)" ]; then
    say "colima stop ci (last holder)"
    if R 'colima stop -p ci' >>"$LOG"; then rm -r "$LK"; else say "WARN: colima stop failed; lock kept"; fi
  fi
  unlock
}
[ "$(ci)" = Running ] || { say "ABORT: ci is '$(ci)' after start"; release; quit 3; }
lock; orphans; unlock
P=
# An interrupt removes this run's container on beos-max and confirms it is gone before the lock is
# released; if it cannot confirm, the lock stays held under a "stuck: ..." owner.
gone() { R true && [ "$(R "$D ps -aq --filter name=^$NAME\$" | wc -l)" -eq 0 ]; }
interrupted() {
  trap '' TERM INT HUP
  say "INTERRUPTED: removing container $NAME on beos-max before releasing the lock"
  R "$D rm -f $NAME" >>"$LOG"
  if gone; then
    [ -n "$P" ] && wait $P 2>/dev/null
    release
  else
    lock
    printf 'stuck: munsu %s container %s on beos-max since %s; see ~/.paseo/reports/munsu/handoff.md\n' "$S7" "$NAME" "$(date -u +%FT%TZ)" > "$LK/owner"
    unlock
    say "STUCK: could not confirm $NAME gone; lock kept"
  fi
  say "load at end (1 5 15 min): $(load)"
  quit 143
}
trap interrupted TERM INT HUP
R "$D image inspect $IMG >/dev/null 2>&1" || R "printf \"FROM golang:1.27.2-bookworm\\nRUN apt-get update -qq && apt-get install -y -qq tmux lsof >/dev/null && rm -rf /var/lib/apt/lists/* && useradd -m -u 1000 runner\\nUSER runner\\n\" | $D build -q -t $IMG -" >>"$LOG"
load() { R 'sysctl -n vm.loadavg' | tr -d '{}' | awk '{print $1, $2, $3}'; }
# Over 20 at the 1-minute mark the run waits up to 10 min for beos-max's load to drop, then starts anyway.
n=0
while a=$(load) && [ -n "$a" ] && awk -v l="${a%% *}" 'BEGIN{exit !(l > 20)}'; do
  [ $n -ge 20 ] && { say "load $a still over 20 after 10m; starting anyway"; break; }
  [ $n -eq 0 ] && say "load $a over 20; waiting up to 10m"
  n=$((n+1)); nap
done
say "load at start (1 5 15 min): $(load)"
say "run (bound 1800s)"
( git -C "$M" archive "$SHA" | perl -e '$r=shift; $t=time+1800; $p=fork; if(!$p){exec @ARGV or exit 127} while(1){ if(waitpid($p,1)>0){exit(($?&127)?128+($?&127):$?>>8)} if(!kill(0,$r) || time>$t){kill("TERM",$p); waitpid($p,0); exit 124} sleep 2 }' $$ ssh -q -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 beos-max "/bin/sh -c 'export PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin; perl -MMIME::Base64 -e '\''eval decode_base64 shift; exit 99'\'' $WRAP colima-ci $NAME $D run --rm -i --name $NAME -e GOPATH=/tmp/go -e GOCACHE=/tmp/gc $IMG sh -c \"echo $RUN | base64 -d > /tmp/lane.sh && sh /tmp/lane.sh\" 2>&1'" >>"$LOG" 2>/dev/null ) &
P=$!
# A trapped signal interrupts wait, so the trap runs while the remote run is still going.
wait $P
rc=$?
# The remote run is over, so a signal from here on has nothing to interrupt; ignoring it keeps
# release() from running twice (its lock() would wait on its own mutex).
trap '' TERM INT HUP
[ $rc -eq 0 ] || R "$D rm -f $NAME" >>"$LOG"
say "load at end (1 5 15 min): $(load)"
release
quit $rc
