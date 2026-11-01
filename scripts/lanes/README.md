# Lanes

The heavy verification lanes for one exact SHA. Run them from a checkout of merged main; each lane
tests a `git archive` of the SHA, never the checkout itself. State stays outside the repo:
snapshots in `~/.cache`, reports in `~/.paseo/reports/munsu/`, locks in
`~/.paseo/locks/`.

| Script | What it is |
|---|---|
| `chain.sh <checkout> <full 40-hex sha> <tag> [e2e\|linux]` | The linux lane on beos-max, then e2e tmux/herdr/gate/rex here. A 4th argument runs one part. |
| `linux.sh <sha> [e2e\|e2e-lead] \| --sweep` | The linux lane in colima profile `ci` on beos-max: lane 1 + lane 2, or lane 1 + the e2e tmux and gate selections, or lane 1 + `TestDoorbellLadder/tmux/lead`. `--sweep` stops `ci` once no live holder is left. |
| `darwin.sh <sha> [mac\|e2e\|all] [tag]` | The darwin lanes natively on beos-max under `~/munsu-lanes`, mac lane 1+2 and the e2e selections of `chain.sh`. |
| `darwin-wrap.pl`, `darwin-body.sh` | The remote half of `darwin.sh`, shipped over ssh on each run. |
| `prod-health.sh <label>` | Production health and free disk, checked around the local e2e run. |
| `snap-sweep.sh` | Removes chain snapshots whose holder is gone. |
| `rex-verdict.sh <rc> <log>` | The rex selection's verdict: REX EXIT=0 only when TestRexLive PASSed. |
| `json-text.sh`, `json-slow.sh` | `go test -json` to text, and the slowest tests. |

`linux.sh` and `darwin.sh` test SHAs of the repo they live in.

## e2e selections

Each e2e test runs in one selection. `-run '/^tmux$'` runs every top-level test and, of its
subtests, only those named tmux, so a test with no host subtests runs there too: whole, or with its
own subtests filtered out. The tmux selection of every lane therefore skips the tests another
selection owns: `TestHerdrLive`, `TestHerdrRestart` and `TestSeatHerdrIsolated` (herdr),
`TestRexLive` (rex) and the six gate tests. A new top-level test that herdr, rex or gate owns joins
that skip list.

## rex

The `rex` selection is `TestRexLive` alone. A claimed selection never passes on a skip: the
selection claims rex (`E2E_HOSTS=rex`), and `rex-verdict.sh` fails it unless TestRexLive PASSed, so
on this Mac, which has rex, a skip fails the lane. beos-max has no rex, so `darwin-body.sh` runs no
rex selection there and reports `rex: NOT RUN (no rex on host)` on its own line, which never counts
as a PASS.

Every rex process runs under `sandbox-exec` with `e2e/testdata/rex.sb`, and whatever a block runs
inherits it. A setuid binary cannot exec in any sandbox, so `/bin/ps` exits 126 there, and munsu
reads processes with `ps`. A real `munsu exec-seat` in a block of that server therefore cannot pass,
and TestRexLive runs none. Keep it so: loosening `rex.sb` to let one run would open the fence that
keeps the Human's Rex untouched. A real rex seat is checked by hand, from a Rex terminal.

## prod-containers

`prod-health.sh` reads `~/.config/munsu-lanes/prod-containers`, which is never in the repo: one
container name on the docker context `colima` per line; blank lines and text after `#` are
ignored. A missing or empty file, a line with more than one name, or a line that is not a
container name fails closed (exit 2), and `chain.sh` then runs no local e2e.

## beos-max scope

- Touch only the approved paths:
  - `~/munsu-lanes/`;
  - the per-run `<DARWIN_USER_TEMP_DIR>m.<pid>` dirs;
  - the e2e suite's own `/tmp/munsu-e2e.*`;
  - the user-level brew tmux;
  - the colima `ci` profile, through `linux.sh` only.
- Never touch colima `default`, other projects' files, containers or processes, or any server the run did not start.
- One darwin run at a time: `darwin.sh` holds `~/.paseo/locks/munsu-darwin`.
- Up to two linux runs, beside a darwin run: each holds a slot in `~/.paseo/locks/munsu-linux-slots/{1,2}` and the shared `~/.paseo/locks/colima-ci` holders lock. No lock spans the two lanes; the load gate below is what spaces them.
- Load gate: when beos-max's 1-minute load is over 20, a lane waits up to 10 min and then starts anyway, logging the load at start and end. `darwin.sh` sweeps earlier runs' leftovers before it waits.
- A run's remote side dies with its runner: a SIGKILL, an interrupt or a dropped ssh (ServerAlive 15 s x 4). What a lost connection leaves behind, the next run ends.
- Signal only processes a run recorded; never `pkill` or `killall`.
