#!/bin/sh
# Runs inside the capture pane before the binary: guard.sh ROOT BINARY [ARGS...]
root=$1
bin=$2
shift 2

refuse() {
	printf 'pty-capture: refused: %s\n' "$1" > "$root/refused"
	cat "$root/refused"
	exit 97
}

real=$(eval echo ~"$(id -un)")
real_phys=$(cd "$real" 2>/dev/null && pwd -P)
[ -n "$real_phys" ] || refuse "cannot determine the real home"
[ -n "${HOME-}" ] || refuse "HOME is unset"
home_phys=$(cd "$HOME" 2>/dev/null && pwd -P)
if [ "$HOME" = "$real" ] || [ "$home_phys" = "$real_phys" ]; then
	refuse "HOME is the real home"
fi
[ "$HOME" = "$root/home" ] || refuse "HOME is not $root/home"
if env | grep -q '^HERDR_'; then
	refuse "a HERDR_ variable is set"
fi
case ${TMUX_TMPDIR-} in
"$root"/*) ;;
*) refuse "TMUX_TMPDIR is not under $root" ;;
esac

herdr=$(command -v herdr)
[ -z "$herdr" ] || refuse "herdr is reachable on PATH: $herdr"

exec "$bin" "$@"
