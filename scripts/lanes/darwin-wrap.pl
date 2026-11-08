use strict;
use warnings;
use POSIX qw(:sys_wait_h strftime);
# Remote half of darwin.sh on beos-max. Args `sweep`: end and remove what earlier runs left, then
# exit (darwin.sh calls it under its lock, before the load gate, so an orphaned body adds no load
# while the run waits); the sweep runs in its own process group, ended with its ssh like a body.
# Args id part sha body-base64: run; stdin is git archive of sha.
# One run dir ~/munsu-lanes/r/<id> and one TMPDIR <DARWIN_USER_TEMP_DIR>m.<runner pid>, whose
# .runner record names the id: outside the real home, since scripts/pty-capture.sh refuses a temp
# dir inside it, and short, since the e2e puts tmux sockets under MkdirTemp("") and a socket path
# holds at most 103 bytes (Lead, 2026-10-31); the
# body runs in its own process group with HOME, TMUX_TMPDIR (so the default herdr socket too) in
# the run dir. The run's outputs leave as a tar on
# stdout. A heartbeat on stderr every 2 s turns a dead ssh into SIGPIPE. Every exit, and the next
# sweep for a wrapper that died without one, tears the run down: its process group, each tmux or
# herdr server on a socket in the run dir or in an e2e root the run made (by the root's owner
# record), then the e2e suite's own sweep of roots whose owner is gone.
my ($id, $part, $sha, $body) = @ARGV;
my $IDRE = qr/\A[0-9a-f]{7}-[0-9]+\z/;
my $SWEEP = ($id // '') eq 'sweep';
unless ($SWEEP) {
  die "bad id\n" unless defined $id && $id =~ $IDRE;
  die "bad part\n" unless ($part // '') =~ /\A(mac|e2e|all)\z/;
  die "bad sha\n" unless ($sha // '') =~ /\A[0-9a-f]{40}\z/;
}
my $L = "$ENV{HOME}/munsu-lanes";
my $R = "$L/r/$id";
my $GOCAP_KB = 8 * 1024 * 1024;
chomp(my $UT = `/usr/bin/getconf DARWIN_USER_TEMP_DIR`);
$UT =~ m{\A/\S+/\z} or die "no DARWIN_USER_TEMP_DIR\n";
# The longest socket path the e2e makes under TMPDIR; over 100 bytes the run refuses to start.
my $SOCKTAIL = '/end9999999999/h/.munsu/tmux.sock';
sub tmp_of { my $d = shift; "${UT}m." . (split m{-}, (split m{/}, $d)[-1])[-1] }
STDOUT->autoflush(1);
STDERR->autoflush(1);
open my $TL, '>>', "$L/teardown.log" or die "teardown.log: $!\n";
$TL->autoflush(1);
sub note { my $l = strftime("%FT%TZ", gmtime) . " $id @_\n"; print $TL $l; print STDERR $l }
# lstart is in one form whatever TZ and LC_* (ssh passes the runner's LC_*): a sweep reads the
# records an earlier run wrote.
sub lstart { my $p = shift; my $s = `LC_ALL=C TZ=UTC0 /bin/ps -o lstart= -p $p 2>/dev/null`; chomp $s; $s }
# rec writes pid, its ps lstart and an optional id; readrec returns pid, lstart and id.
sub rec { my ($f, $p, $i) = @_; open my $h, '>', $f or die "$f: $!\n"; print $h join("\t", $p, lstart($p), $i // ()) . "\n"; close $h }
sub readrec { my $f = shift; open my $h, '<', $f or return; my $l = <$h> // ''; chomp $l; my ($p, $s, $i) = split /\t/, $l, 3; ($p // '') =~ /\A[0-9]+\z/ && $p > 1 && ($s // '') ne '' ? ($p, $s, $i // '') : () }
sub env_for {
  my $d = shift;
  delete $ENV{$_} for grep { /\AHERDR_/ || /\A(TMUX|TMUX_PANE|NO_COLOR|GOFLAGS|GOENV|GOTMPDIR)\z/ } keys %ENV;
  %ENV = (%ENV, HOME => "$d/h", TMPDIR => tmp_of($d), TMUX_TMPDIR => "$d/tmux", GOCACHE => "$L/cache",
    GOPATH => "$L/gopath", GOTOOLCHAIN => 'local', PATH => "$L/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin");
}
# roots: the e2e roots a run made; none without its record of the roots that were there before. A
# root is the run's when the e2e suite's owner record in it names, as program, a test binary go
# built under the run's TMPDIR: a root another process made during the run is not.
sub program { open my $h, '<', "$_[0]/owner" or return ''; for (<$h>) { return $1 if /\Aprogram: ['"]?(\S+)/ } '' }
sub roots { my $d = shift; open my $h, '<', "$d/e2e-before" or return (); chomp(my @l = <$h>); my %b; @b{@l} = (); my $t = tmp_of($d) . '/';
  grep { !exists $b{$_} && index(program($_), $t) == 0 } glob('/tmp/munsu-e2e.*') }
# servers: the sockets a run's servers listen on, by the paths the lane and the e2e give them, as
# [tmux sockets] and [herdr sockets]. Roots are the run's own e2e roots (each dir in an e2e run dir
# it recorded) and the TestEnd roots, end*, in its TMPDIR; HOME and TMUX_TMPDIR are the lane's
# (run dir h and tmux) or the rig's (root h and tmux). Only an existing socket that is no symlink.
sub servers {
  my $d = shift;
  my $t = tmp_of($d);
  my @r = ((grep { -d && !-l } map { glob("$_/*") } roots($d)), (grep { -d && !-l } glob("$t/end*")));
  my $def = "tmux-$</default";
  my @tmux = ("$d/tmux/$def", "$t/$def", map { ("$_/tmux/lead", "$_/h/.munsu/tmux.sock", "$_/tmux/$def") } @r);
  my @herdr = ("$d/h/.config/herdr/herdr.sock", map { "$_/h/.config/herdr/herdr.sock" } @r);
  my $ok = sub { grep { -S && !-l } @_ };
  ([$ok->(@tmux)], [$ok->(@herdr)]);
}
# group ends pgid g, recorded at fork: signalled only while its leader is that process, or no
# process has pid g (a pid is not reused while its group lives, so the group is still ours).
sub group {
  my ($g, $s) = @_;
  my $now = lstart($g);
  return note("group $g: pid reused, not signalled") if $now ne '' && $now ne $s;
  return unless kill 0, -$g;
  kill 'TERM', -$g;
  for (1 .. 30) { last unless kill 0, -$g; select undef, undef, undef, 0.1 }
  kill 'KILL', -$g if kill 0, -$g;
  for (1 .. 30) { last unless kill 0, -$g; select undef, undef, undef, 0.1 }
  note(kill(0, -$g) ? "group $g STILL ALIVE" : "group $g ended");
}
sub bounded { my ($t, @c) = @_; my $p = fork // return; if (!$p) { setpgrp(0, 0); open STDIN, '<', '/dev/null'; exec @c or exit 127 }
  for (1 .. $t * 10) { return $? if waitpid($p, WNOHANG) > 0; select undef, undef, undef, 0.1 } kill 'KILL', -$p; waitpid($p, 0); 124 }
sub teardown {
  my ($d, $g, $s) = @_;
  ($g, $s) = readrec("$d/pgid") unless $g;
  group($g, $s) if $g;
  my @roots = roots($d);
  my ($tmux, $herdr) = servers($d);
  for my $k (@$tmux) { note("tmux server on $k: kill-server rc=" . (bounded(10, "$L/bin/tmux", '-S', $k, 'kill-server') >> 8)) }
  for my $k (@$herdr) { local $ENV{HERDR_SOCKET_PATH} = $k; note("herdr server on $k: server stop rc=" . (bounded(10, "$L/bin/herdr", 'server', 'stop') >> 8)) }
  if (@roots && -d "$d/src/e2e") {
    my $pid = fork // die "fork: $!\n";
    if (!$pid) { env_for($d); chdir "$d/src" or exit 1; open STDOUT, '>>', "$L/teardown.log"; open STDERR, '>&', \*STDOUT;
      exec 'go', 'test', '-count=1', '-run', '^$', './e2e/' or exit 127 }
    waitpid($pid, 0);
    note("e2e sweep of @roots: rc=" . ($? >> 8));
  }
  my @left = roots($d);
  note(@left ? "LEFT e2e roots: @left" : "no e2e root left");
}
sub remove {
  my $d = shift;
  for my $x ($d, tmp_of($d)) {
    next unless $x =~ m{\A(\Q$L\E/r/[0-9a-f]{7}-|\Q$UT\Em\.)[0-9]+\z} && -d $x && !-l $x;
    system('/bin/rm', '-rf', $x);
  }
}

mkdir "$L/r";
for ("$L/.metadata_never_index") { open my $h, '>>', $_ or die "$_: $!\n" }
# The sweep ignores SIGPIPE, so only the wrapper's heartbeat sees a dead ssh, and it ends the whole
# sweep group, the e2e suite's go test included.
if ($SWEEP) {
  my $c = fork // die "fork: $!\n";
  if (!$c) { setpgrp(0, 0); $SIG{PIPE} = 'IGNORE'; open STDIN, '<', '/dev/null'; sweep(); exit 0 }
  my $cs = lstart($c);
  my $end = sub { $SIG{$_} = 'IGNORE' for qw(HUP TERM INT PIPE); note("$_[0]: ending the sweep"); group($c, $cs); exit $_[1] };
  $SIG{HUP} = sub { $end->('HUP', 129) };
  $SIG{TERM} = sub { $end->('TERM', 143) };
  $SIG{INT} = sub { $end->('INT', 130) };
  $SIG{PIPE} = sub { $end->('PIPE: the ssh is gone', 141) };
  note("wrapper $$, sweep group $c");
  my ($n, $t) = (0, time + 300);
  while (1) {
    exit(($? & 127) ? 128 + ($? & 127) : $? >> 8) if waitpid($c, WNOHANG) > 0;
    $end->('300s bound', 124) if time > $t;
    select undef, undef, undef, 0.5;
    print STDERR "hb\n" unless ++$n % 4;
  }
}
sub sweep {
  # A run's ids: its run dir's name, or the id in a temp dir's runner record when that id maps
  # back to it.
  my %ids = map { (split m{/}, $_)[-1] => 1 } grep { -d && !-l } glob("$L/r/*");
  for my $t (grep { -d && !-l } glob("${UT}m.*")) { my $i = (readrec("$t/.runner"))[2] // ''; $ids{$i} = 1 if $i =~ $IDRE && tmp_of("$L/r/$i") eq $t }
  for my $i (grep { $_ =~ $IDRE } sort keys %ids) {
    my $old = "$L/r/$i";
    my ($w, $ws) = readrec("$old/wrapper");
    ($w, $ws) = readrec(tmp_of($old) . "/.runner") unless $w;
    # A temp dir with no run dir is ours only by its runner record.
    next unless $w || -d $old;
    for (1 .. 20) { last unless $w && lstart($w) eq $ws; sleep 1 }
    # This run holds the runner's lock, so that run's runner is done or gone: a wrapper still here
    # lost its ssh without a close (no SIGPIPE), and is ended by its recorded pid.
    # wrapper: pid w is still the recorded wrapper, by start time and comm.
    my $wrapper = sub { lstart($w) eq $ws && `/bin/ps -o comm= -p $w 2>/dev/null` =~ m{(\A|/)perl\s*\z} };
    if ($w && $wrapper->()) {
      note("orphan wrapper $w of $old: TERM");
      kill 'TERM', $w;
      for (1 .. 30) { last unless $wrapper->(); sleep 1 }
      if ($wrapper->()) { note("orphan wrapper $w: KILL"); kill 'KILL', $w; sleep 1 }
    } elsif ($w && lstart($w) eq $ws) {
      note("pid $w of $old has its start time but is not perl: not signalled"); exit 3;
    }
    note("sweeping $old (its wrapper is gone)");
    teardown($old);
    remove($old);
  }
}
length(tmp_of($R) . $SOCKTAIL) <= 100 or do { note("refused: TMPDIR " . tmp_of($R) . " leaves no room for $SOCKTAIL under 100 bytes"); exit 3 };
mkdir $R or die "$R: $!\n";
mkdir "$R/$_" or die "$R/$_: $!\n" for qw(src out h tmux);
mkdir tmp_of($R) or die tmp_of($R) . ": $!\n";
rec("$R/wrapper", $$);
rec(tmp_of($R) . "/.runner", $$, $id);
for ("$R/.metadata_never_index", tmp_of($R) . "/.metadata_never_index") { open my $h, '>', $_ or die "$_: $!\n" }
# go writes under env_for's HOME and TMPDIR, so it runs once the run's dirs exist.
my $kb = (split ' ', `/usr/bin/du -sk $L/cache 2>/dev/null` // '0')[0] || 0;
if ($kb > $GOCAP_KB) { note("GOCACHE ${kb}KB over cap: go clean -cache"); my $p = fork // die; if (!$p) { env_for($R); exec 'go', 'clean', '-cache' or exit 127 } waitpid($p, 0) }
{ open my $h, '>', "$R/e2e-before" or die; print $h "$_\n" for glob('/tmp/munsu-e2e.*'); close $h }
system('/usr/bin/tar', '-x', '-C', "$R/src") == 0 or do { note("source tar failed"); remove($R); exit 3 };
open STDIN, '<', '/dev/null';
my $child;
my $done = sub { my $rc = shift; $SIG{$_} = 'IGNORE' for qw(HUP TERM INT PIPE); teardown($R, $child, $child ? lstart($child) || 'gone' : undef); remove($R); note("wrapper exit $rc"); exit $rc };
$SIG{HUP} = sub { note('HUP'); $done->(129) };
$SIG{TERM} = sub { note('TERM'); $done->(143) };
$SIG{INT} = sub { note('INT'); $done->(130) };
$SIG{PIPE} = sub { note('PIPE: the ssh is gone'); $done->(141) };
$child = fork // die "fork: $!\n";
if (!$child) {
  setpgrp(0, 0);
  env_for($R);
  chdir "$R/src" or exit 1;
  open STDOUT, '>', "$R/out/body.log";
  open STDERR, '>&', \*STDOUT;
  exec '/bin/sh', '-c', decode_b64($body), 'body', $part, $sha, "$R/out" or exit 127;
}
rec("$R/pgid", $child);
note("run $sha part $part, body group $child");
my ($n, $rc, $t) = (0, undef, time + 3600);
until (defined $rc) {
  if (waitpid($child, WNOHANG) > 0) { $rc = ($? & 127) ? 128 + ($? & 127) : $? >> 8; last }
  if (time > $t) { note('3600s bound: ending the body'); group($child, lstart($child)); $rc = 124; last }
  select undef, undef, undef, 0.5;
  print STDERR "hb\n" unless ++$n % 4;
}
{ open my $h, '>', "$R/out/rc" or die; print $h "$rc\n"; close $h }
system('/usr/bin/tar', '-c', '-C', "$R/out", '.');
$done->($rc);
sub decode_b64 { require MIME::Base64; MIME::Base64::decode_base64(shift) }
