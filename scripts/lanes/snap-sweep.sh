#!/bin/zsh
# snap-sweep.sh: remove each lane snapshot ~/.cache/munsu-snap.<name> whose
# holder record (.holder: pid and its ps lstart) names a process that is gone. A SIGKILLed chain
# cannot run its EXIT trap, so the next chain sweeps for it. A dir with no record, an unreadable
# record or a live holder is left alone.
setopt nullglob
P=$HOME/.cache/munsu-snap.
for d in ${P}*; do
  n=${d#$P}
  case $n in (''|*/*) continue;; esac
  [ -d "$d" ] && [ ! -L "$d" ] || continue
  [ -f "$d/.holder" ] && [ ! -L "$d/.holder" ] || continue
  IFS=$'\t' read -r pid start < "$d/.holder" || continue
  case $pid in (''|*[!0-9]*) continue;; esac
  [ -n "$start" ] || continue
  [ "$(LC_ALL=C TZ=UTC0 ps -o lstart= -p "$pid" 2>/dev/null)" = "$start" ] && continue
  rm -rf "$d" && echo "swept $d (holder $pid gone)"
done
