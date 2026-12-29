# shellcheck shell=sh
# Body of darwin.sh, run by it in the snapshot dir under the run's private env: sh darwin-body.sh
# <part> <sha> <outdir>. The e2e selections come from the snapshot's scripts/lanes/e2e-select.sh
# and their command lines from its lib.sh.
set -u
PART=$1 SHA=$2 O=$3 F=0
# ALONE bounds a wall-clock latency, which the tests of another package beside it break: lane 2 leaves
# it out and it runs by itself after lane 2.
ALONE=TestHeadlessBurstAckToActLatency
if [ "$PART" != e2e ]; then
  { echo "snapshot of $SHA (git archive into $PWD): macOS $(sw_vers -productVersion) $(uname -m), $(sysctl -n hw.ncpu) cores, $(go version)"
    echo "lane2: go test -json -race -count=1 -p 2 -timeout 30m -skip '^$ALONE\$' <every package but ./e2e>, no -run filter"
    echo "latency: go test -json -race -count=1 -run '^$ALONE\$' ./internal/watch, after lane 2"
    sh -c 'go build ./... && go vet ./... && test -z "$(gofmt -l .)" && GOOS=linux go vet ./... && GOOS=linux go build ./... && shellcheck scripts/*.sh scripts/lanes/*.sh && staticcheck ./... && GOOS=linux staticcheck ./...'; r=$?; echo "LANE1 EXIT=$r"; [ $r -eq 0 ] || F=1
    # shellcheck disable=SC2046
    perl -e 'alarm 2400; exec @ARGV' go test -json -race -count=1 -p 2 -timeout 30m -skip "^$ALONE\$" $(go list ./... | grep -v /e2e) > "$O/mac.json" 2> "$O/mac.stderr"; r=$?; echo $r > "$O/lane2.rc"; [ $r -eq 0 ] || F=1
    cat "$O/mac.stderr"; rm -f "$O/mac.stderr"
    go test -json -race -count=1 -run "^$ALONE\$" ./internal/watch > "$O/latency.json"; r=$?
    jq -j '.Output // empty' "$O/latency.json"
    # A -run that matches no test exits 0, as does a test that skips itself.
    [ $r -ne 0 ] || jq -en --arg t "$ALONE" 'any(inputs; .Action == "pass" and .Test == $t)' "$O/latency.json" > /dev/null || { r=3; echo "$ALONE did not run and pass"; }
    echo "LATENCY EXIT=$r"; [ $r -eq 0 ] || F=1; } > "$O/mac.txt" 2>&1
fi
if [ "$PART" != mac ]; then
  . scripts/lanes/e2e-select.sh
  . scripts/lanes/lib.sh
  { echo "snapshot of $SHA (git archive into $PWD): $(go version), $(tmux -V) at $(command -v tmux), $(herdr --version) at $(command -v herdr), rex at $(command -v rex)"
    echo "env: HERDR_*, REX_*, TMUX, TMUX_PANE, NO_COLOR unset; HOME, TMUX_TMPDIR in the run dir; TMPDIR $TMPDIR"
    echo "tmux: $(e2e tmux)"
    echo "herdr: $(e2e herdr)"
    echo "gate: $(e2e gate)"
    echo "rex: $(e2e rex)"; } > "$O/sha.txt"
  eval "$(e2e tmux)" > "$O/tmux.log" 2>&1; r=$?; echo "TMUX EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1
  eval "$(e2e herdr)" > "$O/herdr.log" 2>&1; r=$?; echo "HERDR EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1
  eval "$(e2e gate)" > "$O/gate-tests.log" 2>&1; r=$?; echo "GATE EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1
  # A sha whose lib.sh predates the rex selection prints none, and a -run that matches no test
  # exits 0: either would pass without a rex test.
  c=$(e2e rex)
  if [ -z "$c" ]; then echo "REX EXIT=2 (the lib.sh of $SHA has no rex selection)" >> "$O/e2e.txt"; F=1
  else
    eval "$c" > "$O/rex.log" 2>&1; r=$?
    [ $r -ne 0 ] || grep -q '^--- PASS' "$O/rex.log" || { r=3; echo "the rex selection passed no test" >> "$O/rex.log"; }
    echo "REX EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1
  fi
fi
exit $F
