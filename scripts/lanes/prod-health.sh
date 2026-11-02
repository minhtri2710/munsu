#!/bin/sh
# prod-health.sh <label>: one line with each production container's state and this host's data
# volume's free space; exit 1 unless every listed container is healthy and at least 15 GiB is free
# (Supervisor 2026-10-27: a full disk risks the production VM). On low disk it names the top
# consumers. The containers run on the Tart VM prod-vm (since 2026-11-02), read through its agent
# gate with one `ssh prod-vm status`, bounded to 30s; a failed, timed-out or refused call, or one
# that prints no `name status` line, exits 8. A listed container is healthy when its status starts
# with Up and ends in (healthy) or has no parenthesized part (no healthcheck); one that appears on
# more than one status line reads duplicate, and a df that prints no free count blocks. The names are
# listed, outside the repo, in ~/.config/munsu-lanes/prod-containers: one container name per line,
# blank lines and text after a # ignored. A missing or empty list, a line with more than one name,
# or a name with characters other than letters, digits, . _ or -, fails closed with exit 2, so
# chain.sh runs no local lane.
set -u
set -f
F=$HOME/.config/munsu-lanes/prod-containers
[ -f "$F" ] || { echo "blocked: no production container list at $F (one container name per line, # comments)"; exit 2; }
N=$(awk '{ sub(/#.*/, "") } NF > 1 { exit 3 } NF { print $1 }' "$F"); r=$?
[ $r -ne 3 ] || { echo "blocked: a line in $F names more than one container; one name per line"; exit 2; }
[ $r -eq 0 ] || { echo "blocked: cannot read $F"; exit 2; }
[ -n "$N" ] || { echo "blocked: $F names no container"; exit 2; }
bad=$(printf '%s\n' "$N" | grep -v '^[A-Za-z0-9][A-Za-z0-9_.-]*$' | head -1)
[ -z "$bad" ] || { echo "blocked: $F holds '$bad', not a container name"; exit 2; }
o=$(perl -e 'alarm 30; exec @ARGV or exit 127' ssh -o BatchMode=yes -o ConnectTimeout=10 prod-vm status < /dev/null 2>&1); r=$?
P="$(date -u +%FT%TZ) health ${1:-}:"
if [ $r -ne 0 ]; then
  [ $r -eq 142 ] && why="timed out after 30s" || why="exited $r"
  echo "$P blocked: ssh prod-vm status $why: $(printf '%s\n' "$o" | head -1)"; exit 8
fi
# shellcheck disable=SC2086 # N is the validated list, one name per word
s=$(printf '%s\n' "$o" | awk -v names="$(printf '%s ' $N)" '
$1 ~ /^[A-Za-z0-9][A-Za-z0-9_.-]*$/ && NF > 1 { seen = 1; v = $0; sub(/^[ \t]*[^ \t]+[ \t]+/, "", v); sub(/[ \t\r]+$/, "", v); if ($1 in S) D[$1] = 1; S[$1] = v }
END {
  if (!seen) exit 3
  n = split(names, L, " ")
  for (i = 1; i <= n; i++) {
    if (!(L[i] in S)) { printf "%s=missing ", L[i]; continue }
    if (L[i] in D) { printf "%s=duplicate ", L[i]; continue }
    v = S[L[i]]
    if (v ~ /^Up( |$)/ && v !~ /\(/) { st = "up"; ok++ }
    else if (v ~ /^Up .*\(healthy\)$/) { st = "healthy"; ok++ }
    else if (v ~ /^Up .*\)$/) { st = v; sub(/.*\(/, "", st); sub(/\)$/, "", st); sub(/^health: /, "", st) }
    else if (v ~ /^Up/) st = "unknown"
    else { st = v; sub(/ .*/, "", st) }
    st = tolower(st); gsub(/[^a-z0-9]+/, "_", st)
    printf "%s=%s ", L[i], st
  }
  exit (ok < n)
}'); h=$?
[ $h -ne 3 ] || { echo "$P blocked: ssh prod-vm status printed no 'name status' line"; exit 8; }
free=$(df -g /System/Volumes/Data | awk 'NR==2{print $4}')
case $free in ''|*[!0-9]*) echo "$P ${s}disk_free=?"; echo "blocked: df -g /System/Volumes/Data printed no free GiB count"; exit 1;; esac
echo "$P ${s}disk_free=${free}GiB"
if [ "$free" -lt 15 ]; then
  echo "blocked: disk low, ${free}GiB free on /System/Volumes/Data; top consumers:"
  du -sh "$HOME/Library/Caches/go-build" "$HOME/.tart" "$HOME/.colima" "$HOME/.cache" "$HOME/.paseo/worktrees" /private/tmp "$HOME/Library/Caches" 2>/dev/null | sort -h
  exit 1
fi
exit $h
