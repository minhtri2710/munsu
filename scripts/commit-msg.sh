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
  # The why is the body without its trailer block: git's trailers are the last paragraph, so a
  # body that is only trailers (Refs:, Co-authored-by:) says no why. A one-paragraph why written
  # as Key: value lines is a trailer block to git too, so it fails here on purpose: write the why
  # as a sentence.
  case $s in (feat*|fix*|refactor*|perf*)
    why=$(git log -1 --format=%b "$c")
    [ -z "$(git log -1 --format='%(trailers:only)' "$c" | tr -d '[:space:]')" ] || why=$(printf '%s\n' "$why" | awk 'BEGIN{RS=""} {p[NR]=$0} END{for(i=1;i<NR;i++) print p[i]}')
    [ -n "$(printf '%s' "$why" | tr -d '[:space:]')" ] || bad 'feat, fix, refactor and perf need a body saying why';;
  esac
done
exit $F
