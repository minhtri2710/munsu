#!/bin/sh
# prod-health.sh <label>: one line with each production container's health and the data volume's
# free space; exit 1 unless every listed container is healthy and at least 15 GiB is free
# (Supervisor 2026-10-27: a full disk risks the colima default VM). On low disk it names the top
# consumers. The containers live on the docker context colima and are listed, outside the repo, in
# ~/.config/munsu-lanes/prod-containers: one container name per line, blank lines and text after
# a # ignored. A missing or empty list, a line with more than one name, or a name with characters
# other than letters, digits, . _ or -, fails closed with exit 2, so chain.sh runs no heavy local
# lane.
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
n=$(printf '%s\n' "$N" | wc -l | tr -d ' ')
# shellcheck disable=SC2086 # N is the validated list, one name per word
s=$(docker --context colima inspect -f '{{.Name}}={{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' $N 2>&1 | tr '\n' ' ')
free=$(df -g /System/Volumes/Data | awk 'NR==2{print $4}')
echo "$(date -u +%FT%TZ) health ${1:-}: $s disk_free=${free}GiB"
if [ "$free" -lt 15 ]; then
  echo "blocked: disk low, ${free}GiB free on /System/Volumes/Data; top consumers:"
  du -sh "$HOME/Library/Caches/go-build" "$HOME/.colima" "$HOME/.cache" "$HOME/.paseo/worktrees" /private/tmp "$HOME/Library/Caches" 2>/dev/null | sort -h
  exit 1
fi
[ "$(printf '%s' "$s" | tr ' ' '\n' | grep -c '=healthy$')" -eq "$n" ]
