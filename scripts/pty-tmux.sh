#!/bin/sh
# Installed as <root>/bin/tmux, the only tmux a pane can find. It forwards to <root>/libexec/tmux
# unless a -S socket resolves outside <root>.
here=$(cd "$(dirname "$0")" && pwd -P)
root=${here%/bin}

refuse() {
	printf 'pty-capture: refused: %s\n' "$1" > "$root/refused"
	cat "$root/refused" >&2
	exit 97
}

while getopts ':2CDc:f:L:lNS:T:uVv' opt; do
	case $opt in
	S)
		dir=$(cd "$(dirname "$OPTARG")" 2>/dev/null && pwd -P)
		case $dir/ in
		"$root"/*) ;;
		*) refuse "tmux socket outside the root: $OPTARG" ;;
		esac
		;;
	'?' | :) refuse "tmux flag not understood: -$OPTARG" ;;
	esac
done

exec "$root/libexec/tmux" "$@"
