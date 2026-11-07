# The lane library. chain.sh, snap-sweep.sh, linux.sh and darwin.sh source it from the dir they
# live in; darwin-body.sh sources the snapshot's copy on beos-max. It is plain sh that zsh runs
# alike: an argv lives in a function or in one word, never in a string to split. lock and gate
# call the sourcing script's say (one log line) and quit <rc> (its EXIT line, then exit), and lock
# takes its mutex dir from MX.

# lst prints pid $1's start time in one form whatever the caller's TZ and locale, so a holder
# record one run writes another can read. rec prints this shell's record: pid, tab, lst.
lst() { LC_ALL=C TZ=UTC0 ps -o lstart= -p "$1" 2>/dev/null; }
rec() { printf '%s\t%s\n' $$ "$(lst $$)"; }

# BM is a perl program, one argument, that runs ssh to beos-max with its arguments as the remote
# command: no prompt, a connect bounded at 10 s, and an end after 60 s of silence (ServerAlive
# 15 s x 4). A guard that execs its argv runs `perl -e "$BM" -- ...`; bm runs it here.
BM='exec "ssh", qw(-q -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 beos-max), @ARGV or exit 127'
bm() { perl -e "$BM" -- "$@"; }

# nap sleeps 30 s in 1 s steps: a trap waits for the foreground sleep, so this bounds its delay to 1 s.
nap() { j=0; while [ $j -lt 30 ]; do sleep 1; j=$((j+1)); done; }

# HX: set after mkdir, cleared before rmdir; a signal in either gap fails closed (mutex left held).
HX=
lock() { m=0; until mkdir "$MX" 2>/dev/null; do m=$((m+1)); [ $m -gt 900 ] && { say "ABORT: $MX held 15m"; quit 3; }; sleep 1; done; HX=1; }
unlock() { HX=; rmdir "$MX"; }

# load prints beos-max's 1, 5 and 15 minute load average.
load() { bm sysctl -n vm.loadavg 2>/dev/null | tr -d '{}' | awk '{print $1, $2, $3}'; }
# gate: over 20 at the 1-minute mark, the run waits up to 10 min for the load to drop, then starts anyway.
gate() {
	n=0
	while a=$(load) && [ -n "$a" ] && awk -v l="${a%% *}" 'BEGIN{exit !(l > 20)}'; do
		[ $n -ge 20 ] && { say "load $a still over 20 after 10m; starting anyway"; break; }
		[ $n -eq 0 ] && say "load $a over 20; waiting up to 10m"
		n=$((n+1)); nap
	done
	say "load at start (1 5 15 min): $(load)"
}

# E2E_UNSET clears what the host's terminal and harness set, which an e2e run must not inherit.
E2E_UNSET='unset HERDR_ENV HERDR_SOCKET_PATH HERDR_PANE_ID HERDR_WORKSPACE_ID HERDR_TAB_ID HERDR_BIN_PATH TMUX TMUX_PANE NO_COLOR'
# e2e prints the go test command line of e2e selection $1 (tmux, herdr, gate or rex), the lists of
# e2e-select.sh (sourced first) in single quotes: a lane prints it into sha.txt and runs that text.
e2e() {
	case $1 in
	tmux) printf '%s\n' "E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux\$' -skip '$E2E_SKIP' -v ./e2e/" ;;
	herdr) printf '%s\n' "E2E_HOSTS=herdr go test -count=1 -p 2 -timeout 20m -run '$E2E_HERDR' -skip '/^tmux\$' -v ./e2e/" ;;
	gate) printf '%s\n' "go test -count=1 -p 2 -timeout 5m -run '$E2E_GATE' -v ./e2e/" ;;
	rex) printf '%s\n' "E2E_HOSTS=rex go test -count=1 -timeout 10m -run '$E2E_REX' -v ./e2e/" ;;
	esac
}
# summaries prints, for each e2e log in dir $1, its result lines and its pass, fail and skip counts.
summaries() {
	for f in tmux herdr gate-tests rex; do
		[ -f "$1/$f.log" ] || continue
		echo "== $f"; grep -E '^e2e: real session|^ok|^FAIL|^--- FAIL' "$1/$f.log"
		echo "PASS $(grep -c '^--- PASS' "$1/$f.log") FAIL $(grep -c '^--- FAIL' "$1/$f.log") SKIP $(grep -c '^--- SKIP' "$1/$f.log")"
	done
}
