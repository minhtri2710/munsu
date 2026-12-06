#!/bin/sh
# commit-msg.sh <range>: checks each non-merge commit message in the git range (e.g. main..<sha>)
# against AGENTS.md "Commits". A message git writes itself (Merge, Revert, fixup!, squash!,
# amend!) is exempt. Exit 0 when every message passes, 1 when one fails (each failure printed),
# 2 on a bad range. The Lander runs it on main..<sha> before the lanes.
set -u
[ $# -eq 1 ] || { echo 'usage: commit-msg.sh <range>' >&2; exit 2; }
shas=$(git rev-list --no-merges "$1") || exit 2
F=0
for c in $shas; do
  s=$(git log -1 --format=%s "$c")
  case $s in ('Merge '*|'Revert "'*|'fixup! '*|'squash! '*|'amend! '*) continue;; esac
  bad() { echo "$(printf %.12s "$c") $s: $1"; F=1; }
  printf '%s\n' "$s" | grep -Eq '^(feat|fix|refactor|perf|test|docs|chore)(\([a-z0-9, /._-]+\))?: [^ ]' || bad 'type: want type: or type(scope): from feat fix refactor perf test docs chore'
  [ ${#s} -le 72 ] || bad "subject is ${#s} characters, over 72"
  case $s in (*.) bad 'subject ends with a period';; esac
  [ -z "$(git log -1 --format=%B "$c" | sed -n 2p)" ] || bad 'no blank line after the subject'
  case $s in (feat*|fix*|refactor*|perf*)
    [ -n "$(git log -1 --format=%b "$c" | tr -d '[:space:]')" ] || bad 'feat, fix, refactor and perf need a body saying why';;
  esac
done
exit $F
