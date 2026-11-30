#!/bin/sh
# Installed as <root>/bin/tmux, the only tmux a pane can find. It forwards to <root>/libexec/tmux
# only when the server socket tmux would pick is under <root>. A -L label with a slash is joined
# to the socket directory unchecked, so it can leave the root. tmux picks -S, else $TMUX when
# there is no -L, else tmux-UID/<name> under $TMUX_TMPDIR, which falls back to /tmp when
# TMUX_TMPDIR is unset or unusable.
here=$(cd "$(dirname "$0")" && pwd -P)
root=${here%/bin}

refuse() {
	printf 'pty-capture: refused: %s\n' "$1" > "$root/refused"
	cat "$root/refused" >&2
	exit 97
}

under() {
	dir=$(cd "$1" 2>/dev/null && pwd -P)
	case $dir/ in
	"$root"/*) return 0 ;;
	esac
	return 1
}

socket() {
	[ ! -L "$1" ] || refuse "tmux socket is a symlink: $1"
	under "$(dirname "$1")" || refuse "tmux socket outside the root: $1"
}

s=0
l=0
while getopts ':2CDc:f:hL:lNS:T:uVv' opt; do
	case $opt in
	S)
		s=1
		socket "$OPTARG"
		;;
	L)
		l=1
		case $OPTARG in */*) refuse "tmux socket label holds a slash: $OPTARG" ;; esac
		;;
	2 | C | D | c | f | h | l | N | T | u | V | v) ;;
	'?' | :) refuse "tmux flag not understood: -$OPTARG" ;;
	esac
done

if [ "$s" = 0 ]; then
	sock=${TMUX-}
	sock=${sock%%,*}
	if [ "$l" = 0 ] && [ -n "$sock" ]; then
		socket "$sock"
	else
		base=${TMUX_TMPDIR:-/tmp}
		under "$base" || refuse "tmux socket outside the root: $base/tmux-$(id -u)"
	fi
fi

exec "$root/libexec/tmux" "$@"
