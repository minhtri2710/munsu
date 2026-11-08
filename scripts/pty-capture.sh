#!/bin/sh
# Capture a munsu screen under a real pty on a private tmux server.
# Exit 0 captured, 1 refused, 2 usage error, timeout, or tmux failure.
set -u

USAGE='usage: pty-capture.sh -b BINARY -H FIXTURE_HOME -s COLSxROWS -o OUTDIR [-t SECONDS] STEP... [-- ARGS...]

  -b BINARY        absolute path of the munsu binary under test
  -H FIXTURE_HOME  directory copied to the pane HOME; never the real home. The copy names the
                   copy wherever the fixture named itself, and each project path the binary reads
                   from the config of the copy must be absolute and inside the copy
  -s COLSxROWS     pane size, e.g. 100x30
  -o OUTDIR        existing directory that receives the captures
  -t SECONDS       deadline for each -w step and for settling (default 10)
  ARGS             passed to the binary; put them after --

Steps run in the order given, and the first one must be -w:
  -w TEXT          wait until TEXT is on the screen
  -k KEYS          send tmux key names, space separated, e.g. "j Enter"
  -c NAME          capture now to OUTDIR/NAME.raw (capture-pane -e -p) and NAME.txt (-p)
A capture named "final" is always taken last.'

NL='
'
ROOT=
SOCK=
TMP=
TMUX_BIN=
TPATH=
ESC=$(printf '\033')

usage() { printf '%s\n' "$USAGE" >&2; exit 2; }
die() { printf 'pty-capture: %s\n' "$*" >&2; exit 2; }
refuse() { printf 'pty-capture: refused: %s\n' "$*" >&2; exit 1; }

tm() {
	env -i HOME="$ROOT/home" PATH="$TPATH" TERM=xterm-256color COLORTERM=truecolor \
		TMUX_TMPDIR="$ROOT/tmux" "$TMUX_BIN" -S "$SOCK" -f /dev/null "$@" </dev/null
}

# near_real_home DIR: DIR is the real home, holds it, or is inside it.
near_real_home() {
	d=${1%/}
	case $REAL_HOME/ in "$d"/*) return 0 ;; esac
	case $d/ in "$REAL_HOME"/*) return 0 ;; esac
	return 1
}

# The ownership proof for a stray process is this run's unique root in its arguments, as the
# tmux servers' -S and libexec paths put it, or its cwd or an open file under the root, as every
# pane, seat and watcher has. It reads no process environment, which may hold another agent's secrets.
root_pids() {
	{
		ps -A -ww -o pid=,args= | while read -r pid rest; do
			case $rest in *"$ROOT/"*) echo "$pid" ;; esac
		done
		lsof -t +D "$ROOT" 2>/dev/null
	} | sort -u
}
root_match() {
	case $(ps -ww -p "$1" -o args= 2>/dev/null) in *"$ROOT/"*) return 0 ;; esac
	[ -n "$(lsof -t -a -p "$1" +D "$ROOT" 2>/dev/null)" ]
}

reap() {
	i=0
	while [ "$i" -lt 5 ]; do
		pids=$(root_pids | grep -vx "$$")
		[ -n "$pids" ] || return 0
		for p in $pids; do
			root_match "$p" && kill -KILL "$p" 2>/dev/null
		done
		sleep 0.2
		i=$((i + 1))
	done
}

cleanup() {
	rc=$?
	trap '' INT TERM HUP
	case $ROOT in
	"$TMP"/pty-capture.??????)
		if [ -d "$ROOT" ] && [ ! -L "$ROOT" ] && [ "$(cat "$ROOT/.owner" 2>/dev/null)" = "$$" ]; then
			reap
			rm -rf "$ROOT"
		fi
		;;
	esac
	exit "$rc"
}

now() { date +%s; }
screen() { tm capture-pane -p -t cap; }
pane_dead() { [ "$(tm display-message -p -t cap '#{pane_dead}')" = 1 ]; }

check_refused() {
	[ -s "$ROOT/refused" ] || return 0
	cp "$ROOT/refused" "$OUT/final.txt"
	cp "$ROOT/refused" "$OUT/final.raw"
	cat "$ROOT/refused" >&2
	exit 1
}

settle() {
	end=$(( $(now) + TIMEOUT ))
	prev=$(screen)
	while [ "$(now)" -le "$end" ]; do
		sleep 0.2
		cur=$(screen)
		[ "$cur" = "$prev" ] && return 0
		prev=$cur
	done
}

capture() {
	settle
	tm capture-pane -e -p -t cap > "$OUT/$1.raw" || die "capture-pane failed"
	tm capture-pane -p -t cap > "$OUT/$1.txt" || die "capture-pane failed"
	n=$(grep -o "$ESC\[[34]8;2;" "$OUT/$1.raw" | wc -l | tr -d ' ')
	printf 'pty-capture: %s: %s truecolor escapes\n' "$1" "$n"
}

fail() {
	capture final
	die "$1"
}

wait_for() {
	end=$(( $(now) + TIMEOUT ))
	while [ "$(now)" -le "$end" ]; do
		check_refused
		dead=0
		pane_dead && dead=1
		screen | grep -F -q -- "$1" && return 0
		if [ "$dead" = 1 ]; then
			check_refused
			fail "pane exited before: $1"
		fi
		sleep 0.1
	done
	fail "timed out after ${TIMEOUT}s waiting for: $1"
}

BIN= FIXTURE= SIZE= OUT= TIMEOUT=10 STEPS=
while getopts b:H:s:o:t:w:k:c: opt; do
	case $opt in
	b) BIN=$OPTARG ;;
	H) FIXTURE=$OPTARG ;;
	s) SIZE=$OPTARG ;;
	o) OUT=$OPTARG ;;
	t) TIMEOUT=$OPTARG ;;
	c)
		case $OPTARG in '' | *[!A-Za-z0-9._-]*) usage ;; esac
		STEPS="$STEPS$opt$OPTARG$NL"
		;;
	w | k)
		case $OPTARG in *"$NL"*) usage ;; esac
		STEPS="$STEPS$opt$OPTARG$NL"
		;;
	*) usage ;;
	esac
done
shift $((OPTIND - 1))

[ -n "$BIN" ] && [ -n "$FIXTURE" ] && [ -n "$SIZE" ] && [ -n "$OUT" ] || usage
case $TIMEOUT in '' | *[!0-9]*) usage ;; esac
[ "$TIMEOUT" -gt 0 ] || usage
case $SIZE in *x*x*) usage ;; esac
COLS=${SIZE%x*}
ROWS=${SIZE#*x}
case $COLS in '' | *[!0-9]*) usage ;; esac
case $ROWS in '' | *[!0-9]*) usage ;; esac
case $STEPS in w*) ;; *) usage ;; esac

case $BIN in /*) ;; *) refuse "binary is not an absolute path: $BIN" ;; esac
{ [ -f "$BIN" ] && [ -x "$BIN" ]; } || refuse "binary is not an executable file: $BIN"
[ -d "$OUT" ] || refuse "output dir is missing: $OUT"
[ -d "$FIXTURE" ] || refuse "fixture home is not a directory: $FIXTURE"

REAL_RAW=$(eval echo ~"$(id -un)")
case $REAL_RAW in /*) ;; *) refuse "cannot determine the real home" ;; esac
REAL_HOME=$(cd "$REAL_RAW" 2>/dev/null && pwd -P) || refuse "the real home is not a directory"
FIX=$(cd "$FIXTURE" && pwd -P) || refuse "fixture home is not readable: $FIXTURE"
near_real_home "$FIX" && refuse "fixture home is, contains, or is inside the real home: $FIX"
# A FIFO would block the scans below, which only ever open regular files.
link=$(find "$FIX" ! -type f ! -type d -print | sed -n 1p)
[ -z "$link" ] || refuse "fixture home holds a symlink or special file: $link"
named=$(grep -rlF -e "$REAL_RAW" -e "$REAL_HOME" "$FIX" 2>/dev/null | sed -n 1p)
[ -z "$named" ] || refuse "fixture home names the real home: $named"
# FIXL is the fixture home as given, so a config written with /tmp still matches /private/tmp.
FIXL=$(cd "$FIXTURE" && pwd -L) || refuse "fixture home is not readable: $FIXTURE"
OUT=$(cd "$OUT" && pwd -P) || refuse "output dir is not readable: $OUT"

command -v lsof >/dev/null || die "lsof not found"
TMUX_BIN=$(command -v tmux) || die "tmux not found"
case $TMUX_BIN in /*) ;; *) die "tmux is not an absolute path: $TMUX_BIN" ;; esac

TMP=${TMPDIR:-/tmp}
TMP=${TMP%/}
if TMPP=$(cd "${TMP:-/}" 2>/dev/null && pwd -P); then
	near_real_home "$TMPP" && refuse "TMPDIR is, contains, or is inside the real home: $TMPP"
	# tmux resolves TMUX_TMPDIR, and a socket path holds at most 103 bytes on macOS.
	probe=$TMPP/pty-capture.XXXXXX/tmux/tmux-$(id -u)/default
	n=$(printf '%s' "$probe" | wc -c | tr -d ' ')
	[ "$n" -le 103 ] ||
		refuse "TMPDIR is too long for tmux sockets: $probe is $n bytes, over 103; set TMPDIR to a short dir such as /tmp"
fi
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
ROOT=$(mktemp -d "$TMP/pty-capture.XXXXXX") || die "mktemp failed"
printf '%s\n' "$$" > "$ROOT/.owner"
printf 'pty-capture: root %s\n' "$ROOT"
mkdir "$ROOT/home" "$ROOT/tmux" "$ROOT/bin" "$ROOT/libexec" || die "cannot create $ROOT/home"
ln -s "$TMUX_BIN" "$ROOT/libexec/tmux" || die "cannot link tmux"
cp "$(dirname "$0")/pty-tmux.sh" "$ROOT/bin/tmux" || die "cannot copy pty-tmux.sh"
chmod 755 "$ROOT/bin/tmux"
cp -R "$FIX/." "$ROOT/home/" || die "cannot copy the fixture home"
FIX=$FIX FIXL=$FIXL TO=$ROOT/home perl -MFile::Find -e '
	find({no_chdir => 1, wanted => sub {
		return if -l || !-f;
		my $f = $_;
		open(my $in, "<", $f) or die "$f: $!\n";
		my $s = do { local $/; <$in> };
		close $in;
		my $n = 0;
		$n += $s =~ s{(?<![^\s"\x27\[{,:=])\Q$_\E(?=[/\s"\x27\]},:#]|$)}{$ENV{TO}}gm for $ENV{FIX}, $ENV{FIXL};
		return unless $n;
		open(my $out, ">", $f) or die "$f: $!\n";
		print $out $s or die "$f: $!\n";
		close $out or die "$f: $!\n";
	}}, $ENV{TO});' || die "cannot point the copy at itself"
TPATH=$ROOT/bin:/bin:/usr/bin:/usr/sbin:/sbin
ln -s "$BIN" "$ROOT/bin/munsu" || die "cannot link the binary"
# mu runs the binary on the copy as the pane will, with the copy as HOME and the pane PATH.
mu() { (cd "$ROOT/home" && env -i HOME="$ROOT/home" PATH="$TPATH" TERM=dumb TMUX_TMPDIR="$ROOT/tmux" "$BIN" "$@" </dev/null); }
# Seats run munsu and each harness command the copy's config and user layouts name by name, so
# each gets a link in $ROOT/bin rather than its dir on the pane PATH, which could hold herdr. A
# harness the binary loads no adapter for runs the command of its name.
hs=
if [ -f "$ROOT/home/.munsu/config.yaml" ]; then
	# Decide from what the binary itself reads: a spelling the rewrite missed still names the
	# original here. munsu hands a relative path to git as is, which resolves it from the cwd.
	doc=$(mu config show --json 2>"$ROOT/config.err") ||
		refuse "the binary cannot read the copy's config: $(sed -n 1p "$ROOT/config.err")"
	# A primary that is a linked worktree reaches its repo through the git common dir, so that
	# must lie in the copy too.
	away=$(printf '%s' "$doc" | H=$ROOT/home HOMES="$ROOT/home $(cd "$ROOT/home" && pwd -P)" TPATH=$TPATH perl -MJSON::PP -e '
		my $d = decode_json(do { local $/; <STDIN> });
		my @homes = split / /, $ENV{HOMES};
		sub inside { my $p = shift; $p =~ m{^/} && $p !~ m{/\.\.?(?:/|$)} && grep { $p eq $_ || index($p, "$_/") == 0 } @homes }
		open(STDERR, ">", "/dev/null");
		for my $n (sort keys %{$d->{projects} || {}}) {
			my $p = $d->{projects}{$n}{path};
			if (!inside($p)) {
				print "fixture config puts project $n at $p, not an absolute path inside the copy\n";
				exit;
			}
			open(my $g, "-|", "env", "-i", "HOME=$ENV{H}", "PATH=$ENV{TPATH}", "git", "-c", "core.fsmonitor=false", "-C", $p,
				"rev-parse", "--path-format=absolute", "--git-common-dir") or next;
			chomp(my $c = <$g> // "");
			close $g or next;
			next if inside($c);
			print "fixture config puts project $n at $p, whose git common dir $c lies outside the copy\n";
			exit;
		}') || refuse "cannot read the binary's config output"
	[ -z "$away" ] || refuse "$away"
	hs=$(printf '%s' "$doc" | perl -MJSON::PP -0777 -ne '$d = decode_json($_); print "$_\n" for map { @{$_->{harness}} } map { values %{$_->{roles}} } $d->{defaults}, values %{$d->{projects}}')
fi
layouts=$(mu layout list --json 2>/dev/null) || {
	printf 'pty-capture: note: munsu layout list fails, so no user layout gets its harness commands linked\n'
	layouts='[]'
}
for l in $(printf '%s' "$layouts" | perl -MJSON::PP -0777 -ne 'print "$_->{name}\n" for grep { $_->{source} ne "built-in" } @{decode_json($_)}'); do
	y=$(mu layout show "$l" --json 2>/dev/null) || {
		printf 'pty-capture: note: layout %s does not load, so its harness commands get no link\n' "$l"
		continue
	}
	hs=$hs$NL$(printf '%s' "$y" | perl -MJSON::PP -0777 -ne 'print "$_\n" for map { @{$_->{harness} || []} } values %{decode_json($_)->{roles} || {}}')
done
for c in $(for n in $(printf '%s\n' "$hs" | sort -u); do
	case $n in (.* | */*) continue ;; esac
	a=$(mu harness show "$n" --json 2>/dev/null) || { printf '%s\n' "$n"; continue; }
	printf '%s' "$a" | perl -MJSON::PP -0777 -ne '$h = decode_json($_)->{adapter}; print "$h->{command}[0]\n$h->{version_cmd}[0]\n"'
done | sort -u); do
	case $c in */*) continue ;; esac
	[ ! -e "$ROOT/bin/$c" ] || continue
	p=$(command -v "$c") || p=
	case $p in
	/*) ln -s "$p" "$ROOT/bin/$c" || die "cannot link $p" ;;
	*)
		printf 'pty-capture: note: harness command %s is not on PATH, so seats that run it cannot start\n' "$c"
		continue
		;;
	esac
	# A script whose #! runs its interpreter through env needs that interpreter on the pane PATH.
	i=$(head -c 256 "$p" | perl -ne 'print $1 if m{^#!\s*\S*/env(?:\s+-\S+)*\s+([^\s=]+)(?:\s|$)}; exit')
	[ -z "$i" ] || PATH=$TPATH command -v "$i" >/dev/null ||
		printf 'pty-capture: note: harness command %s runs %s, which is not on the pane PATH, so seats that run it cannot start\n' "$c" "$i"
done
cp "$(dirname "$0")/pty-guard.sh" "$ROOT/guard.sh" || die "cannot copy pty-guard.sh"
SOCK=$ROOT/tmux/sock

tm new-session -d -s sentinel -x 80 -y 24 cat -u || die "cannot start tmux"
tm set-option -gw remain-on-exit on && tm set-option -gw remain-on-exit-format "" || die "tmux 3.3 or newer is required"
tm new-session -d -s cap -c "$ROOT/home" -x "$COLS" -y "$ROWS" \
	env -i HOME="$ROOT/home" PATH="$TPATH" TERM=xterm-256color COLORTERM=truecolor \
	TMUX_TMPDIR="$ROOT/tmux" /bin/sh "$ROOT/guard.sh" "$ROOT" "$BIN" "$@" || die "cannot start the capture pane"

while IFS= read -r step; do
	[ -n "$step" ] || continue
	check_refused
	arg=${step#?}
	case $step in
	w*) wait_for "$arg" ;;
	k*)
		set -f
		# shellcheck disable=SC2086
		tm send-keys -t cap -- $arg || fail "send-keys failed: $arg"
		set +f
		;;
	c*) capture "$arg" ;;
	esac
done <<EOF
$STEPS
EOF
check_refused
capture final
