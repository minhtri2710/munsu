#!/bin/zsh
# chain.sh <checkout> <full sha> <tag> [e2e|linux]: the linux lane on beos-max, then e2e
# tmux/herdr/gate/rex here, for one exact SHA, run in a git-archive snapshot so the checkout may
# keep moving. Its helpers come from the dir it lives in. Chains may run at once;
# prod-health.sh is checked around the local e2e run and an unhealthy or unconfigured production
# stops the chain before it. Each e2e run owns its mktemp root, so e2e runs need no lock.
# A 4th argument runs only that part. <tag> is letters, digits, . _ - and names the log dir
# ~/.paseo/reports/munsu/e2e/<sha7>-<tag>. Exits 2 on usage, 9 when the commit or snapshot fails,
# 8 when production is unhealthy (before e2e: nothing ran; after: the e2e run may have disturbed
# it, so the run is not green), else 1 when any lane it ran exited non-zero, after every lane's
# line, the summaries and the cleanup.
set -u
H=${0:A:h}
. "$H/lib.sh"
usage() { echo "usage: chain.sh <checkout> <full sha> <tag> [e2e|linux]; <tag>: letters, digits, . _ - only"; exit 2; }
[ $# -eq 3 ] || [ $# -eq 4 ] || usage
C=$1; SHA=$2; TAG=$3; ONLY=${4:-}; S7=${SHA[1,7]}; F=0
case $ONLY in (""|e2e|linux) ;; (*) usage;; esac
case $TAG in (''|*[!A-Za-z0-9._-]*) usage;; esac
[ "$(git -C "$C" rev-parse --verify -q "$SHA^{commit}")" = "$SHA" ] || { echo "NO SUCH COMMIT"; exit 9; }
"$H/snap-sweep.sh"
mkdir -p "$HOME/.cache" && W=$(mktemp -d "$HOME/.cache/munsu-snap.XXXXXX") || exit 9; T=
rec > "$W/.holder"
# A normal exit or TERM/INT/HUP removes the snapshot (with its GOCACHE) and the e2e TMPDIR. A
# SIGKILL skips the trap; the next chain sweeps that snapshot once its holder is gone.
trap 'cd / && rm -rf "$W" ${T:+"$T"}' EXIT
trap 'exit 143' TERM INT HUP
git -C "$C" archive "$SHA" | tar -x -C "$W" || { echo "SNAPSHOT FAILED"; exit 9; }
cd "$W" || exit 9
# Each chain builds into its own cache inside the snapshot, removed with it: snapshot paths differ,
# so the shared ~/Library/Caches/go-build kept a copy per chain and filled the disk (2026-10-27).
export GOCACHE="$W/.gocache"
PH=$H/prod-health.sh
. "$H/e2e-select.sh"
if [ "$ONLY" != e2e ]; then "$H/linux.sh" "$SHA" >/dev/null 2>&1; R=$?; echo "LINUX EXIT=$R log ~/.paseo/reports/munsu/linux/$S7.log"; [ $R -eq 0 ] || F=1; fi
[ -n "$ONLY" ] && [ "$ONLY" != e2e ] && { cd / && rm -rf "$W"; echo "removed snapshot"; exit $F; }
D=$HOME/.paseo/reports/munsu/e2e/$S7-$TAG
"$PH" "before e2e $S7" || { echo "PROD UNHEALTHY before e2e; stopped"; cd / && rm -rf "$W"; exit 8; }
mkdir -p "$D"
T=$(mktemp -d /tmp/e2.XXXXXX)
{ echo "snapshot of $SHA from checkout $C (git archive)"; echo "env: six HERDR_*, TMUX, TMUX_PANE, NO_COLOR unset; TMPDIR=/tmp/e2.XXXXXX"
  echo "tmux: $(e2e tmux)"
  echo "herdr: $(e2e herdr)"
  echo "gate: $(e2e gate)"
  echo "rex: MUNSU_SEAT, MUNSU_TASK and REX_SERVER, REX_SESSION, REX_BLOCK also unset; $(e2e rex)"; } > "$D/sha.txt"
TMPDIR="$T" sh -c "$E2E_UNSET; $(e2e tmux)" > "$D/tmux.log" 2>&1; R=$?; echo "TMUX EXIT=$R"; [ $R -eq 0 ] || F=1
TMPDIR="$T" sh -c "$E2E_UNSET; $(e2e herdr)" > "$D/herdr.log" 2>&1; R=$?; echo "HERDR EXIT=$R"; [ $R -eq 0 ] || F=1
TMPDIR="$T" sh -c "$E2E_UNSET; $(e2e gate)" > "$D/gate-tests.log" 2>&1; R=$?; echo "GATE EXIT=$R"; [ $R -eq 0 ] || F=1
TMPDIR="$T" sh -c "$E2E_UNSET MUNSU_SEAT MUNSU_TASK REX_SERVER REX_SESSION REX_BLOCK; $(e2e rex)" > "$D/rex.log" 2>&1; "$H/rex-verdict.sh" $? "$D/rex.log" || F=1
summaries "$D"
echo "e2e $D"
rm -rf "$T" && echo "removed TMPDIR"
"$PH" "after $S7" || { echo "PROD UNHEALTHY after"; F=8; }
cd / && rm -rf "$W" && echo "removed snapshot"
exit $F
