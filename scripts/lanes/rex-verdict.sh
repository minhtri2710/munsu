#!/bin/sh
# rex-verdict.sh <go test rc> <rex.log>: the claimed rex selection passes only when go test exits 0
# and TestRexLive PASSed; a skip, or no run at all, fails it. Prints REX EXIT=<rc>.
rc=$1
[ "$rc" -eq 0 ] && { grep -q '^--- PASS: TestRexLive ' "$2" && ! grep -q '^--- SKIP' "$2" || { echo "REX EXIT=1 (TestRexLive did not PASS)"; exit 1; }; }
echo "REX EXIT=$rc"
exit "$rc"
