# Body of darwin.sh, run by darwin-wrap.pl in the snapshot dir: sh -c BODY body <part> <sha> <outdir>.
# The e2e selections are those of chain.sh; darwin-wrap.pl has already set the private env.
set -u
PART=$1 SHA=$2 O=$3 F=0
ld() { printf '%s %s load%s\n' "$(date -u +%TZ)" "$1" "$(sysctl -n vm.loadavg | tr -d '{}')" >> "$O/load.txt"; }
ld start
if [ "$PART" != e2e ]; then
  { echo "snapshot of $SHA (git archive over ssh into $PWD) on beos-max: macOS $(sw_vers -productVersion) $(uname -m), $(sysctl -n hw.ncpu) cores, $(go version)"
    echo "lane2: go test -json -race -count=1 -p 2 -timeout 30m <every package but ./e2e>, no -run filter"
    sh -c 'go build ./... && go vet ./... && test -z "$(gofmt -l .)" && GOOS=linux go vet ./... && GOOS=linux go build ./...'; r=$?; echo "LANE1 EXIT=$r"; [ $r -eq 0 ] || F=1
    perl -e 'alarm 2400; exec @ARGV' go test -json -race -count=1 -p 2 -timeout 30m $(go list ./... | grep -v /e2e) > "$O/mac.json" 2> "$O/mac.stderr"; r=$?; echo $r > "$O/lane2.rc"; [ $r -eq 0 ] || F=1
    cat "$O/mac.stderr"; rm -f "$O/mac.stderr"; } > "$O/mac.txt" 2>&1
  ld mac
fi
if [ "$PART" != mac ]; then
  { echo "snapshot of $SHA (git archive over ssh into $PWD) on beos-max: $(go version), $(tmux -V) at $(command -v tmux), $(herdr --version) at $(command -v herdr)"
    echo "env: HERDR_*, TMUX, TMUX_PANE, NO_COLOR unset; HOME, TMUX_TMPDIR in the run dir; TMPDIR $TMPDIR"
    echo "tmux: E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux\$' -skip '^(TestHerdrLive|TestHerdrRestart|TestSeatHerdrIsolated|TestRexLive|TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers)\$' -v ./e2e/"
    echo "herdr: E2E_HOSTS=herdr go test -count=1 -p 2 -timeout 20m -run '<15-test list>' -skip '/^tmux\$' -v ./e2e/"
    echo "gate: go test -count=1 -p 2 -timeout 5m -run 'TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers' -v ./e2e/"
    echo "rex: E2E_HOSTS=rex go test -count=1 -timeout 10m -run '^TestRexLive\$' -v ./e2e/, where rex is on PATH"; } > "$O/sha.txt"
  E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux$' -skip '^(TestHerdrLive|TestHerdrRestart|TestSeatHerdrIsolated|TestRexLive|TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers)$' -v ./e2e/ > "$O/tmux.log" 2>&1; r=$?; echo "TMUX EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1; ld tmux
  E2E_HOSTS=herdr go test -count=1 -p 2 -timeout 20m -run 'TestHerdrLive|TestFullLoop|TestLocalLoop|TestResumeMidWork|TestDoorbellLadder|TestRepoMunsuIgnored|TestHookOrder|TestSpawnWrapComposition|TestHookErrors|TestDoneReplay|TestStopApplyRetry|TestEarlyExitEvidence|TestFleetRecovery|TestSeatHerdrIsolated|TestPluginCommand|TestHerdrRestart' -skip '/^tmux$' -v ./e2e/ > "$O/herdr.log" 2>&1; r=$?; echo "HERDR EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1; ld herdr
  go test -count=1 -p 2 -timeout 5m -run 'TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers' -v ./e2e/ > "$O/gate-tests.log" 2>&1; r=$?; echo "GATE EXIT=$r" >> "$O/e2e.txt"; [ $r -eq 0 ] || F=1; ld gate
  if command -v rex >/dev/null; then
    E2E_HOSTS=rex go test -count=1 -timeout 10m -run '^TestRexLive$' -v ./e2e/ > "$O/rex.log" 2>&1; sh scripts/lanes/rex-verdict.sh $? "$O/rex.log" >> "$O/e2e.txt" || F=1; ld rex
  else echo "rex: NOT RUN (no rex on host)" >> "$O/e2e.txt"; fi
fi
exit $F
