# The lane library, sourced by linux.sh and darwin.sh from the dir they live in and by
# darwin-body.sh from the snapshot's copy. It is plain sh. lock calls the sourcing script's say (one
# log line) and quit <rc> (its EXIT line, then exit), and takes its mutex dir from MX.

# lst prints pid $1's start time in one form whatever the caller's TZ and locale, so a holder
# record one run writes another can read. rec prints this shell's record: pid, tab, lst.
lst() { LC_ALL=C TZ=UTC0 ps -o lstart= -p "$1" 2>/dev/null; }
rec() { printf '%s\t%s\n' $$ "$(lst $$)"; }

# GUARD is a perl program: `perl -e "$GUARD" <runner pid> <seconds> cmd...` runs cmd in its own
# process group and, on every exit of cmd, after seconds, when the runner is gone or on TERM, INT or
# HUP, ends what is left of that group (TERM, 3 s, KILL). It exits with cmd's status, 124 on the
# bound or a gone runner, 143 on a signal.
GUARD='$r=shift; $t=time+shift; $p=fork; if(!$p){setpgrp(0,0); exec @ARGV or exit 127}
$SIG{$_}=sub{$x=143} for qw(TERM INT HUP);
while(1){ if(waitpid($p,1)>0){$c=($?&127)?128+($?&127):$?>>8; last} if($x||!kill(0,$r)||time>$t){$c=$x||124; last} select(undef,undef,undef,.2) }
sub live{ waitpid($p,1); kill(0,-$p) }
kill("TERM",-$p); for(1..30){last unless live(); select(undef,undef,undef,.1)}
if(live()){kill("KILL",-$p); for(1..30){last unless live(); select(undef,undef,undef,.1)}}
exit $c'

# nap sleeps 30 s in 1 s steps: a trap waits for the foreground sleep, so this bounds its delay
# to 1 s.
nap() { j=0; while [ $j -lt 30 ]; do sleep 1; j=$((j+1)); done; }

# HX: set after mkdir, cleared before rmdir; a signal in either gap fails closed (mutex left held).
HX=
lock() { m=0; until mkdir "$MX" 2>/dev/null; do m=$((m+1)); [ $m -gt 900 ] && { say "ABORT: $MX held 15m"; quit 3; }; sleep 1; done; HX=1; }
unlock() { HX=; rmdir "$MX"; }

# E2E_UNSET clears what the host's terminal and harness set, which an e2e run must not inherit.
E2E_UNSET='unset HERDR_ENV HERDR_SOCKET_PATH HERDR_PANE_ID HERDR_WORKSPACE_ID HERDR_TAB_ID HERDR_BIN_PATH TMUX TMUX_PANE NO_COLOR'
# e2e prints the go test command line of e2e selection $1 (tmux, herdr or gate), the lists of
# e2e-select.sh (sourced first) in single quotes: a lane prints it into sha.txt and runs that text.
# No lane runs the rex selection: agents may not run rex.
e2e() {
	case $1 in
	tmux) printf '%s\n' "E2E_HOSTS=tmux go test -count=1 -p 2 -timeout 20m -run '/^tmux\$' -skip '$E2E_SKIP' -v ./e2e/" ;;
	herdr) printf '%s\n' "E2E_HOSTS=herdr go test -count=1 -p 2 -timeout 20m -run '$E2E_HERDR' -skip '/^tmux\$' -v ./e2e/" ;;
	gate) printf '%s\n' "go test -count=1 -p 2 -timeout 5m -run '$E2E_GATE' -v ./e2e/" ;;
	esac
}
summaries() {
	for f in tmux herdr gate-tests; do
		[ -f "$1/$f.log" ] || continue
		echo "== $f"; grep -E '^e2e: real session|^ok|^FAIL|^--- FAIL' "$1/$f.log"
		echo "PASS $(grep -c '^--- PASS' "$1/$f.log") FAIL $(grep -c '^--- FAIL' "$1/$f.log") SKIP $(grep -c '^--- SKIP' "$1/$f.log")"
	done
}
