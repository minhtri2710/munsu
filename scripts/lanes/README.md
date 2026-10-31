# Lanes

The heavy verification lanes for one exact SHA. Run them from a checkout of merged main; each lane
tests a `git archive` of the SHA, never the checkout itself. State stays outside the repo:
snapshots and lane 2 logs in `~/.cache`, reports in `~/.paseo/reports/munsu/`, locks in
`~/.paseo/locks/`.

| Script | What it is |
|---|---|
| `chain.sh <checkout> <full 40-hex sha> <tag> [e2e\|mac\|linux]` | Mac lane 1+2 here, the linux lane on beos-max, then e2e tmux/herdr/gate here. A 4th argument runs one part. |
| `linux.sh <sha> [e2e\|e2e-lead] \| --sweep` | The linux lane in colima profile `ci` on beos-max: lane 1 + lane 2, or lane 1 + the e2e tmux and gate selections, or lane 1 + `TestDoorbellLadder/tmux/lead`. `--sweep` stops `ci` once no live holder is left. |
| `darwin.sh <sha> [mac\|e2e\|all] [tag]` | The darwin lanes natively on beos-max under `~/munsu-lanes`, with the chain's selections and log names. |
| `darwin-wrap.pl`, `darwin-body.sh` | The remote half of `darwin.sh`, shipped over ssh on each run. |
| `prod-health.sh <label>` | Production health and free disk, checked around each heavy local lane. |
| `snap-sweep.sh` | Removes chain snapshots whose holder is gone. |
| `json-text.sh`, `json-slow.sh` | `go test -json` to text, and the slowest tests. |

`linux.sh` and `darwin.sh` test SHAs of the repo they live in.

## prod-containers

`prod-health.sh` reads `~/.config/munsu-lanes/prod-containers`, which is never in the repo: one
container name on the docker context `colima` per line; blank lines and text after `#` are
ignored. A missing or empty file, a line with more than one name, or a line that is not a
container name fails closed (exit 2), and `chain.sh` then runs no heavy local lane.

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
