#!/bin/sh
# linux lane: lane 1 + lane 2 for one SHA of the repo this script lives in, in colima profile ci on
# this host. Usage: linux.sh <sha> [e2e] | --sweep. With e2e it runs lane 1 and the tmux e2e and
# gate selections of e2e-select.sh instead of lane 2 (log <sha7>-e2e.log). Logs go to
# ~/.cache/munsu-lanes/reports/linux/; a run appends to its log, first a line "=== linux.sh <mode> run,
# sha <sha>, pid <pid>", so a rerun keeps earlier runs and a run's result is the EXIT line after
# the last such line. At most 2 munsu ci containers run at once: each run takes a slot
# ~/.cache/munsu-lanes/locks/munsu-linux-slots/{1,2} (mkdir, under the colima-ci mutex) naming its process
# group, which the runner leads; a slot whose group has no live member is reclaimed.
# Runs once per delivery at the exact merge head. The ci profile is shared by the run's slots:
# every use holds the lock ~/.cache/munsu-lanes/locks/colima-ci, owner "ci shared holders", one holders/<pid>
# per run recording its pid and ps lstart; the first holder starts ci (creating it with 2 cpu, 4 GiB, 30 GiB disk if it does not
# exist), the last stops it. Docker is always `docker --context colima-ci`: the global context and
# profile default are never touched. The source goes to the container as a git archive of the SHA
# on stdin; nothing of the checkout is left behind.
# A runner killed without its trap (SIGKILL) cannot clean up: lib.sh GUARD ends the docker client
# within 1 s of the runner's death, and under the lock each run removes each munsu-linux-*-<pid>
# container no slot records by that pid and its ps lstart. A dead last holder leaves ci up until the
# next run or `linux.sh --sweep`, which stops ci when no live holder is left.
# Needs colima, docker, git and perl on this host; the image brings go, tmux, lsof, shellcheck
# lib.sh SCV, pinned by checksum: bookworm's apt 0.9.0 reports SC2317 where later ones say SC2329,
# and staticcheck lib.sh STM, which go install checks against the Go checksum database.
# A run touches only colima profile ci, the colima-ci lock, the munsu-linux-slots and containers
# named munsu-linux-*; never colima default, the global docker context, another project's files,
# containers or processes, or a server it did not start. It signals only processes it recorded,
# never by pkill or killall.
set -u
# The runner leads its own process group. One re-exec makes it lead; if ps still does not show it
# leading (as under a sandbox that blocks ps), it stops rather than re-exec without end.
if [ "$(ps -o pgid= -p $$ | tr -d ' ')" != $$ ]; then
  [ "${LINUX_LANE_PGRP:-}" != $$ ] || { echo "linux.sh: ps does not show pid $$ leading its process group" >&2; exit 2; }
  LINUX_LANE_PGRP=$$ exec perl -e 'setpgrp(0, 0); exec @ARGV' /bin/sh "$0" "$@"
fi
H=$(cd "$(dirname "$0")" && pwd) && M=$(git -C "$H" rev-parse --show-toplevel) || exit 2
# shellcheck disable=SC1091
. "$H/lib.sh"
ST=$HOME/.cache/munsu-lanes
MODE=unit EX=LINUX
if [ "${1:-}" = --sweep ]; then
  SHA='' S7=sweep MODE=sweep EX=SWEEP
else
  SHA=$(git -C "$M" rev-parse --verify "${1:-}^{commit}") || exit 2
  S7=$(printf %.7s "$SHA")
  case ${2:-} in ('') ;; (e2e) MODE=$2;; (*) echo "usage: linux.sh <sha> [e2e] | --sweep"; exit 2;; esac
fi
# shellcheck disable=SC2016
L1='mkdir -p /tmp/src && tar -x -C /tmp/src && cd /tmp/src && uname -sm && id && go version && tmux -V && command -v lsof && go build ./... && go vet ./... && test -z "$(gofmt -l .)" && shellcheck scripts/*.sh scripts/lanes/*.sh && staticcheck ./... && echo LANE1 OK'
if [ "$MODE" = e2e ]; then
  # shellcheck disable=SC1091
  . "$H/e2e-select.sh"
  LOG=$ST/reports/linux/$S7-e2e.log
  NAME=munsu-linux-e2e-$S7-$$
  RUN="$L1 && $E2E_UNSET && { $(e2e tmux); t=\$?; echo \"TMUX EXIT=\$t\"; $(e2e gate); g=\$?; echo \"GATE EXIT=\$g\"; [ \$t -eq 0 ] && [ \$g -eq 0 ]; }"
else
  LOG=$ST/reports/linux/$S7.log
  NAME=munsu-linux-$S7-$$
  RUN="$L1 && go test -race -count=1 -p 2 -timeout 20m \$(go list ./... | grep -v /e2e)"
fi
RUN=$(printf '%s\n' "$RUN" | base64 | tr -d '\n')
# The tag names SCV and STV, so a new one builds a new image rather than reusing one with the old
# checker.
IMG=munsu-linux:go1.27.4-sc$SCV-st$STV-b6
D="docker --context colima-ci"
# say writes the log and the script's own stdout, kept as fd 3: a trap can run inside an
# `R ... >>"$LOG"` call, whose stdout is the log.
exec 3>&1
say() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$LOG" >&3; }
# quit frees the mutex if this run holds it, writes the run's EXIT line and exits rc $1: every exit
# after the start line has that line, and only one, so a signal between the two is ignored.
quit() { trap '' TERM INT HUP; [ -z "$HX" ] || unlock; say "load: $(uptime)"; say "$EX EXIT=$1"; exit "$1"; }
# R runs one sh command line, its stderr on its stdout.
R() { /bin/sh -c "$1" 2>&1; }
# ci prints the profile's state (Running, Stopped), or nothing when it does not exist; cstart
# creates it with the sizes the shared profile has, or starts it.
ci() { colima list -p ci 2>/dev/null | awk '$1=="ci"{print $2}'; }
cstart() { if [ -z "$(ci)" ]; then colima start -p ci --cpu 2 --memory 4 --disk 30 --activate=false; else colima start -p ci --activate=false; fi 2>&1; }
mkdir -p "$ST/reports/linux" || exit 2
say "=== linux.sh $MODE run, sha ${SHA:-none}, pid $$"
trap 'runner || exit 143; quit 143' TERM INT HUP
say "load: $(uptime)"
say "host local, colima profile ci"
LK=$ST/locks/colima-ci
# shellcheck disable=SC2034
MX=$ST/locks/colima-ci.mutex
SHARED="ci shared holders"
mkdir -p "$ST/locks"
# prune drops each holder whose recorded runner (pid and ps lstart) is gone.
prune() { for f in "$LK"/holders/*; do [ -e "$f" ] || continue; IFS='	' read -r p s < "$f" && [ -n "$s" ] && [ "$(lst "$p")" = "$s" ] || rm "$f"; done; }
SL=$ST/locks/munsu-linux-slots
# mine: a slot records runner pid $1 with the ps lstart that pid has now, so that runner holds it.
mine() { for i in 1 2; do IFS='	' read -r g s < "$SL/$i/holder" 2>/dev/null && [ "$g" = "$1" ] && [ -n "$s" ] && [ "$(lst "$g")" = "$s" ] && return 0; done; return 1; }
orphans() {
  for c in $(R "$D ps -a --filter name=^munsu-linux- --format {{.Names}} 2>/dev/null"); do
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
      say "sweep: live holders $(find "$LK/holders" -mindepth 1 -maxdepth 1 -exec basename {} \; | tr '\n' ' '); left as is"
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
    rec > "$SL/$i/holder"; SLOT=$i; break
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
    prune; rec > "$LK/holders/$$"
    [ "$(ci)" = Running ] || { say "colima start ci (joined)"; cstart >>"$LOG"; }
    unlock; break
  elif mkdir "$LK" 2>/dev/null; then
    printf '%s\n' "$SHARED" > "$LK/owner"; mkdir "$LK/holders"; rec > "$LK/holders/$$"
    case $(ci) in (Stopped|'') ;; (*) say "ABORT: ci is '$(ci)' with no lock holder"; rm -r "$LK"; unlock; quit 3;; esac
    say "colima start ci"
    cstart >>"$LOG" || { say "ABORT: colima start failed"; R 'colima stop -p ci' >>"$LOG"; rm -r "$LK"; unlock; quit 3; }
    unlock; break
  fi
  unlock
  [ $n -eq 0 ] && say "lock held by: $(cat "$LK/owner" 2>/dev/null); waiting"
  n=$((n+1)); [ $n -gt 60 ] && { say "ABORT: lock still held after 30m"; quit 3; }; nap
done
# release drops this run's holder; under a foreign owner (a "stuck: ..." note) it touches
# nothing else.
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
# An interrupt removes this run's container and confirms it is gone before the lock is released;
# if it cannot confirm (docker's own error counts as a container), the lock stays held under a
# "stuck: ..." owner.
# shellcheck disable=SC2329
gone() { x=$(R "$D ps -aq --filter name=^$NAME\$"); [ -z "$x" ]; }
# shellcheck disable=SC2329
interrupted() {
  trap '' TERM INT HUP
  say "INTERRUPTED: removing container $NAME before releasing the lock"
  R "$D rm -f $NAME" >>"$LOG"
  if gone; then
    [ -n "$P" ] && wait "$P" 2>/dev/null
    release
  else
    lock
    printf 'stuck: munsu %s container %s since %s; see %s\n' "$S7" "$NAME" "$(date -u +%FT%TZ)" "$LOG" > "$LK/owner"
    unlock
    say "STUCK: could not confirm $NAME gone; lock kept"
  fi
  quit 143
}
trap 'runner || exit 143; interrupted' TERM INT HUP
# shellcheck disable=SC2016
R "$D image inspect $IMG >/dev/null 2>&1" || printf 'FROM golang:1.27.4-bookworm\nRUN apt-get update -qq && apt-get install -y -qq tmux lsof xz-utils >/dev/null && rm -rf /var/lib/apt/lists/* && a=$(uname -m) && case $a in aarch64) h=ce1d8583a588c1065afc6808ee2d80746d463228323281e625300b3c5df35491;; x86_64) h=28827970d4166f58329182a0593f506ea54b40e34f18414ff43392baff9dc754;; *) exit 1;; esac && curl -fsSL -o /tmp/sc.txz https://github.com/koalaman/shellcheck/releases/download/v%s/shellcheck-v%s.linux.$a.tar.xz && echo "$h  /tmp/sc.txz" | sha256sum -c - && tar -xJf /tmp/sc.txz -C /usr/local/bin --strip-components=1 shellcheck-v%s/shellcheck && rm /tmp/sc.txz && GOTOOLCHAIN=local GOBIN=/usr/local/bin go install honnef.co/go/tools/cmd/staticcheck@%s && go clean -cache -modcache && useradd -m -u 1000 runner\nUSER runner\n' "$SCV" "$SCV" "$SCV" "$STM" | $D build -q -t "$IMG" - >>"$LOG" 2>&1 || { say "ABORT: image build failed"; release; quit 3; }
say "run (bound 1800s)"
# shellcheck disable=SC2086
( git -C "$M" archive "$SHA" | perl -e "$GUARD" $$ 1800 $D run --rm -i --name "$NAME" -e GOPATH=/tmp/go -e GOCACHE=/tmp/gc -e GOTOOLCHAIN=local "$IMG" sh -c "echo $RUN | base64 -d > /tmp/lane.sh && sh /tmp/lane.sh" ) >>"$LOG" 2>&1 &
P=$!
# A trapped signal interrupts wait, so the trap runs while the run is still going.
wait $P
rc=$?
# The run is over, so a signal from here on has nothing to interrupt; ignoring it keeps release()
# from running twice (its lock() would wait on its own mutex).
trap '' TERM INT HUP
[ $rc -eq 0 ] || R "$D rm -f $NAME" >>"$LOG"
release
quit $rc
