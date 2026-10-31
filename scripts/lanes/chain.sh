#!/bin/zsh
# chain.sh <checkout> <full sha> <tag> [e2e|mac|linux]: mac lane 1+2, linux lane, e2e tmux/herdr/gate
# for one exact SHA (lane 1 also vets and builds for GOOS=linux; the full linux lane runs on beos-max
# once per delivery at the merge head), run in a git-archive snapshot so the checkout may keep
# moving. Its helpers come from the dir it lives in. Chains may run at once (grants.md "Heavy-run
# limits lifted (2026-10-27)"); prod-health.sh is checked around each run and an unhealthy or
# unconfigured production stops the chain before a heavy local lane. Each e2e run owns its mktemp
# root (main 6c376c0, #122), so e2e runs need no lock. A 4th argument runs only that part.
set -u
H=${0:A:h}
C=$1; SHA=$2; TAG=$3; ONLY=${4:-}; S7=${SHA[1,7]}
[ "$(git -C "$C" rev-parse --verify -q "$SHA^{commit}")" = "$SHA" ] || { echo "NO SUCH COMMIT"; exit 9; }
$H/snap-sweep.sh
mkdir -p "$HOME/.cache" && W=$(mktemp -d $HOME/.cache/munsu-snap.XXXXXX) || exit 9; T=
printf '%s\t%s\n' $$ "$(ps -o lstart= -p $$)" > "$W/.holder"
# A normal exit or TERM/INT/HUP removes the snapshot (with its GOCACHE) and the e2e TMPDIR. A SIGKILL
# skips the trap; the next chain sweeps that snapshot once its holder is gone.
trap 'cd / && rm -rf "$W" ${T:+"$T"}' EXIT
trap 'exit 143' TERM INT HUP
git -C "$C" archive "$SHA" | tar -x -C "$W" || { echo "SNAPSHOT FAILED"; exit 9; }
cd "$W" || exit 9
# Each chain builds into its own cache inside the snapshot, removed with it: snapshot paths differ, so
# the shared ~/Library/Caches/go-build kept a copy per chain and filled the disk (2026-10-27).
export GOCACHE=$W/.gocache
PH=$H/prod-health.sh
if [ "$ONLY" != e2e ]; then
if [ "$ONLY" != linux ]; then
L=$HOME/.cache/lane2-$TAG-$S7.txt
$PH "before mac $S7" || { echo "PROD UNHEALTHY before mac; stopped"; cd / && rm -rf "$W"; exit 8; }
{ echo "snapshot of $SHA from checkout $C (git archive into $W)"; echo "lane2: go test -json -race -count=1 -p 2 -timeout 30m <every package but ./e2e>, no -run filter"
  env -u HERDR_ENV -u HERDR_SOCKET_PATH -u HERDR_PANE_ID -u HERDR_WORKSPACE_ID -u HERDR_TAB_ID -u HERDR_BIN_PATH sh -c 'go build ./... && go vet ./... && test -z "$(gofmt -l .)" && GOOS=linux go vet ./... && GOOS=linux go build ./...'; echo "LANE1 EXIT=$?"
  env -u HERDR_ENV -u HERDR_SOCKET_PATH -u HERDR_PANE_ID -u HERDR_WORKSPACE_ID -u HERDR_TAB_ID -u HERDR_BIN_PATH perl -e 'alarm 2400; exec @ARGV' go test -json -race -count=1 -p 2 -timeout 30m $(go list ./... | grep -v /e2e) > $L.json 2>$L.stderr; R=$?
  cat $L.stderr; $H/json-text.sh $L.json; echo "LANE2 EXIT=$R"
  } > $L 2>&1
$H/json-slow.sh $L.json > $L.slow
echo "mac $L"; grep -E "^LANE[12] EXIT" $L
fi
if [ "$ONLY" != mac ]; then $H/linux.sh $SHA >/dev/null 2>&1; echo "LINUX EXIT=$? log ~/.paseo/reports/munsu/linux/$S7.log"; fi
fi
[ -n "$ONLY" ] && [ "$ONLY" != e2e ] && { cd / && rm -rf "$W"; echo "removed snapshot"; exit 0; }
D=$HOME/.paseo/reports/munsu/e2e-2026-10-22/$S7-$TAG
$PH "before e2e $S7" || { echo "PROD UNHEALTHY before e2e; stopped"; cd / && rm -rf "$W"; exit 8; }
mkdir -p $D
T=$(mktemp -d /tmp/e2.XXXXXX)
{ echo "snapshot of $SHA from checkout $C (git archive)"; echo "env: six HERDR_*, TMUX, TMUX_PANE, NO_COLOR unset; TMPDIR=/tmp/e2.XXXXXX"
  echo "tmux: E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux\$' -skip '^TestHerdrLive\$' -v ./e2e/"
  echo "herdr: E2E_HOSTS=herdr go test -count=1 -p 2 -timeout 20m -run '<15-test list>' -skip '/^tmux\$' -v ./e2e/"
  echo "gate: go test -count=1 -p 2 -timeout 5m -run 'TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers' -v ./e2e/"; } > $D/sha.txt
env -u HERDR_ENV -u HERDR_SOCKET_PATH -u HERDR_PANE_ID -u HERDR_WORKSPACE_ID -u HERDR_TAB_ID -u HERDR_BIN_PATH -u TMUX -u TMUX_PANE -u NO_COLOR TMPDIR=$T E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux$' -skip '^TestHerdrLive$' -v ./e2e/ > $D/tmux.log 2>&1; echo "TMUX EXIT=$?"
env -u HERDR_ENV -u HERDR_SOCKET_PATH -u HERDR_PANE_ID -u HERDR_WORKSPACE_ID -u HERDR_TAB_ID -u HERDR_BIN_PATH -u TMUX -u TMUX_PANE -u NO_COLOR TMPDIR=$T E2E_HOSTS=herdr go test -count=1 -p 2 -timeout 20m -run 'TestHerdrLive|TestFullLoop|TestLocalLoop|TestResumeMidWork|TestDoorbellLadder|TestRepoMunsuIgnored|TestHookOrder|TestSpawnWrapComposition|TestHookErrors|TestDoneReplay|TestStopApplyRetry|TestEarlyExitEvidence|TestFleetRecovery|TestSeatHerdrIsolated|TestPluginCommand|TestHerdrRestart' -skip '/^tmux$' -v ./e2e/ > $D/herdr.log 2>&1; echo "HERDR EXIT=$?"
env -u HERDR_ENV -u HERDR_SOCKET_PATH -u HERDR_PANE_ID -u HERDR_WORKSPACE_ID -u HERDR_TAB_ID -u HERDR_BIN_PATH -u TMUX -u TMUX_PANE -u NO_COLOR TMPDIR=$T go test -count=1 -p 2 -timeout 5m -run 'TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers' -v ./e2e/ > $D/gate-tests.log 2>&1; echo "GATE EXIT=$?"
for f in tmux herdr gate-tests; do echo "== $f"; grep -E '^e2e: real session|^ok|^FAIL|^--- FAIL' $D/$f.log; echo "PASS $(grep -c '^--- PASS' $D/$f.log) FAIL $(grep -c '^--- FAIL' $D/$f.log)"; done
echo "e2e $D"
rm -rf "$T" && echo "removed TMPDIR"
$PH "after $S7" || echo "PROD UNHEALTHY after"
cd / && rm -rf "$W" && echo "removed snapshot"
