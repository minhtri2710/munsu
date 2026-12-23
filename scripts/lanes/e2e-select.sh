# shellcheck shell=sh
# shellcheck disable=SC2034
# The e2e selections of every lane, sourced by linux.sh and darwin-body.sh. The tmux run
# runs each top-level test but those in E2E_SKIP, and each subtest but herdr; herdr, gate and rex
# each run their own list. A test owned by herdr, gate or rex is in its list and in E2E_SKIP; a test with both a
# tmux and a herdr subtest is in E2E_HERDR only. A new top-level test that calls present(t, "herdr")
# or present(t, "rex"), or lives in e2e/session_test.go (gate), joins its list and E2E_SKIP;
# TestE2ESelect in scripts/lanes_test.go fails until it does.
E2E_SKIP='^(TestHerdrLive|TestHerdrRestart|TestSeatHerdrIsolated|TestRexLive|TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers)$'
E2E_HERDR='^(TestHerdrLive|TestFullLoop|TestLocalLoop|TestResumeMidWork|TestDoorbellLadder|TestRepoMunsuIgnored|TestHookOrder|TestHookErrors|TestDoneReplay|TestStopApplyRetry|TestEarlyExitEvidence|TestFleetRecovery|TestSeatHerdrIsolated|TestPluginCommand|TestHerdrRestart|TestFork|TestRewind)$'
E2E_GATE='^(TestSessionDiff|TestE2EBinary|TestStrays|TestSnapNotes|TestJudge|TestLeftovers)$'
E2E_REX='^(TestRexLive)$'
