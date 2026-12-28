// The rig every spec runs against: munsu built from this tree, a throwaway HOME under /tmp with
// the fake harness, a git project, a foreground watcher and munsu serve on a free loopback port.
// It owns what it starts (process groups it spawned, the tmux server on its home's socket, its temp
// root) and ends only those.
import { execFileSync, spawn } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import net from "node:net";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
export const repoRoot = path.resolve(here, "..", "..");
const testdata = path.join(repoRoot, "e2e", "testdata");

// The layout the browser loop drives: a hand-in writer and a reader, with review on demand so
// the browser, not the hand-in, opens the round.
const layoutYAML = `name: webloop
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
limits: {max_seats: 2, max_rounds: 1}
review_on_demand: true
watch: {silent_after: 20m, review_timeout: 45m}
`;

// The layout of a chat's plans: its writer and its reader are headless, so a step ends by itself.
const planLayoutYAML = `name: planned
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
`;

function sh(file, args, opts = {}) {
  return execFileSync(file, args, { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], ...opts });
}

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.once("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address();
      srv.close(() => resolve(port));
    });
  });
}

function sleep(ms) {
  return new Promise((r) => setTimeout(r, ms));
}

async function waitFor(what, ms, ok) {
  const end = Date.now() + ms;
  let last;
  for (;;) {
    try {
      if (await ok()) return;
    } catch (e) {
      last = e;
    }
    if (Date.now() > end) throw new Error(`no ${what} within ${ms}ms${last ? ": " + last.message : ""}`);
    await sleep(200);
  }
}

function alive(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

// ours is whether pid still runs this rig's munsu binary, so a pid reused by another process
// after the rig's ended is never signalled.
function ours(pid, bin) {
  if (!alive(pid)) return false;
  try {
    return sh("ps", ["-o", "command=", "-p", String(pid)]).trim().startsWith(path.join(bin, "munsu") + " ");
  } catch {
    return false;
  }
}

// sweep ends the rigs of runs that were killed before their teardown: a /tmp/mwbe.* root whose
// owner process is gone.
async function sweep() {
  for (const name of fs.readdirSync("/tmp")) {
    if (!name.startsWith("mwbe.")) continue;
    const file = path.join("/tmp", name, "rig.json");
    let owner;
    try {
      owner = JSON.parse(fs.readFileSync(file, "utf8")).owner;
    } catch {
      continue;
    }
    if (owner && !alive(owner)) await teardown(file).catch((e) => console.error(`e2e: left ${name}: ${e.message}`));
  }
}

// Rig is the state the setup writes to rig.json, which the specs and the teardown read back.
export class Rig {
  constructor(state) {
    Object.assign(this, state);
  }

  static load() {
    const file = process.env.MUNSU_E2E_RIG;
    if (!file) throw new Error("MUNSU_E2E_RIG is unset: run the suite with npx playwright test, whose global setup sets it");
    return new Rig(JSON.parse(fs.readFileSync(file, "utf8")));
  }

  get env() {
    return {
      HOME: this.home,
      PATH: `${this.bin}:/usr/bin:/bin:/usr/sbin:/sbin`,
      USER: process.env.USER || "e2e",
      LOGNAME: process.env.USER || "e2e",
      SHELL: "/bin/sh",
      TERM: "xterm-256color",
      LANG: "en_US.UTF-8",
      TMUX_TMPDIR: path.join(this.root, "tmux"),
    };
  }

  get munsuHome() {
    return path.join(this.home, ".munsu");
  }

  get tmuxSock() {
    return path.join(this.munsuHome, "tmux.sock");
  }

  munsu(...args) {
    return sh(path.join(this.bin, "munsu"), args, { env: this.env, cwd: this.repo });
  }

  json(...args) {
    return JSON.parse(this.munsu(...args, "--json"));
  }

  // git runs git in the app project's checkout.
  git(...args) {
    return sh("git", args, { env: this.env, cwd: this.repo }).trim();
  }

  // task is id as munsu ls --json shows it, or undefined once it is not live.
  task(id) {
    return this.json("ls").tasks?.find((t) => t.id === id);
  }

  tmux(...args) {
    return sh(path.join(this.bin, "tmux"), ["-S", this.tmuxSock, ...args], { env: this.env });
  }

  // pane is the tmux pane id of seat tag (id/seat) on the home's seat server.
  pane(tag) {
    const out = this.tmux("list-panes", "-a", "-F", "#{pane_id} #{@munsu_seat}");
    for (const l of out.split("\n")) {
      const [id, label] = l.split(" ");
      if (label === tag) return id;
    }
    return "";
  }

  capture(tag) {
    const p = this.pane(tag);
    if (!p) throw new Error(`no pane for ${tag}`);
    return this.tmux("capture-pane", "-p", "-J", "-S", "-200", "-t", p);
  }

  seatCfg(id, seat, ...elem) {
    return path.join(this.munsuHome, "tasks", id, "seats", seat, "cfg", ...elem);
  }

  waitFor(what, ms, ok) {
    return waitFor(what, ms, ok);
  }

  // start runs munsu args in the background as name, recorded for the teardown.
  start(name, args) {
    const log = fs.openSync(path.join(this.root, name + ".log"), "a", 0o600);
    const c = spawn(path.join(this.bin, "munsu"), args, { env: this.env, cwd: this.munsuHome, detached: true, stdio: ["ignore", log, log] });
    fs.closeSync(log);
    this.groups.push({ name, pid: c.pid });
    fs.writeFileSync(path.join(this.root, "rig.json"), JSON.stringify(this, null, 2));
    c.unref();
  }

  async startServe() {
    this.start("serve", ["serve", "--listen", `127.0.0.1:${this.port}`]);
    await waitFor("munsu serve answering", 15000, async () => (await fetch(this.base + "/")).status === 200);
  }

  // restartServe ends munsu serve and starts it again on the same port.
  async restartServe() {
    const { pid } = this.groups.findLast((g) => g.name === "serve");
    if (!ours(pid, this.bin)) throw new Error("munsu serve is not running");
    process.kill(-pid, "SIGTERM");
    await waitFor("end of munsu serve", 10000, () => !alive(pid));
    await this.startServe();
  }
}

// setup builds the rig and returns it with its teardown; a failure part way ends what it started. With
// lead it is the rig of a lead agent's chats: that agent, two projects, and one serve, as the serve that
// holds the chats of a home must be the one the specs restart.
export async function setup({ lead = false } = {}) {
  await sweep();
  const root = fs.realpathSync(fs.mkdtempSync("/tmp/mwbe."));
  const state = {
    root,
    bin: path.join(root, "bin"),
    home: path.join(root, "h"),
    repo: path.join(root, "repo"),
    owner: process.pid,
    groups: [],
  };
  const rig = new Rig(state);
  const stateFile = path.join(root, "rig.json");
  const save = () => fs.writeFileSync(stateFile, JSON.stringify(state, null, 2));
  try {
    save();
    for (const d of [state.bin, state.home, state.repo, path.join(root, "tmux")]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
    if (Buffer.byteLength(rig.tmuxSock) > 103) throw new Error(`tmux socket path ${rig.tmuxSock} is over 103 bytes`);
    sh("go", ["build", "-o", path.join(state.bin, "munsu"), "."], { cwd: repoRoot, env: process.env });
    fs.copyFileSync(path.join(testdata, "fake"), path.join(state.bin, "fake"));
    fs.chmodSync(path.join(state.bin, "fake"), 0o755);
    if (lead) sh("go", ["build", "-o", path.join(state.bin, "fakelead"), "./e2e/testdata/fakelead"], { cwd: repoRoot, env: process.env });
    fs.symlinkSync(sh("/bin/sh", ["-c", "command -v tmux"], { env: process.env }).trim(), path.join(state.bin, "tmux"));

    fs.writeFileSync(path.join(state.home, ".gitconfig"), "[user]\n\tname = e2e\n\temail = e2e@localhost\n[init]\n\tdefaultBranch = main\n");
    fs.writeFileSync(path.join(state.repo, "README"), "e2e\n");
    const git = (...a) => sh("git", a, { cwd: state.repo, env: rig.env });
    git("init", "-q");
    git("add", "README");
    git("commit", "-qm", "init");

    const docs = path.join(root, "docs");
    if (lead) git("clone", "-q", state.repo, docs);

    const mh = rig.munsuHome;
    for (const d of ["layouts", "harnesses", "secrets"]) fs.mkdirSync(path.join(mh, d), { recursive: true, mode: 0o700 });
    fs.writeFileSync(
      path.join(mh, "config.yaml"),
      `defaults: {host: tmux, worktree: git-worktree, layout: webloop${lead ? ", chat_model: fake/lead" : ""}}
labels: {lead: general}
projects:
  app:
    path: ${state.repo}
    required_checks:
      - {name: readme, command: [sh, -c, "echo checking the readme; test -s README && echo readme ok"]}
${lead ? `  docs: {path: ${docs}}\n` : ""}`,
      { mode: 0o600 },
    );
    fs.writeFileSync(path.join(mh, "layouts", "webloop.yaml"), layoutYAML, { mode: 0o600 });
    fs.copyFileSync(path.join(testdata, "fake.yaml"), path.join(mh, "harnesses", "fake.yaml"));
    if (lead) fs.copyFileSync(path.join(testdata, "fakelead.yaml"), path.join(mh, "harnesses", "fakelead.yaml"));
    rig.token = crypto.randomBytes(32).toString("hex");
    fs.writeFileSync(path.join(mh, "secrets", "api-token"), rig.token + "\n", { mode: 0o600 });
    rig.munsu("harness", "verify", "fake", "--project", "app");
    if (lead) {
      fs.writeFileSync(path.join(mh, "layouts", "planned.yaml"), planLayoutYAML, { mode: 0o600 });
      rig.munsu("harness", "verify", "fake", "--project", "app", "--layout", "planned", "--headless");
    }

    rig.start("watch", ["watch"]);
    await waitFor("a ready watcher", 30000, () => {
      const b = fs.readFileSync(path.join(mh, "watch.beat"), "utf8");
      const m = /^ready:\s*(\S+)/m.exec(b);
      return m && !m[1].startsWith("0001");
    });

    rig.port = await freePort();
    rig.base = `http://127.0.0.1:${rig.port}`;
    await rig.startServe();
    if (lead) return { rig, stateFile, teardown: () => teardown(stateFile) };
    // A second serve with --lan, on loopback too, serves the pairing views over HTTPS with its
    // self-signed certificate; its log holds the pairing link it prints.
    rig.lanPort = await freePort();
    rig.lanBase = `https://127.0.0.1:${rig.lanPort}`;
    rig.start("serve-lan", ["serve", "--lan", "--lan-host", "127.0.0.1", "--listen", `127.0.0.1:${rig.lanPort}`]);
    await waitFor("munsu serve --lan listening", 15000, () => /listening on https:/.test(fs.readFileSync(path.join(root, "serve-lan.log"), "utf8")));
    return { rig, stateFile, teardown: () => teardown(stateFile) };
  } catch (e) {
    const tail = ["watch", "serve", "serve-lan"].map((n) => {
      try {
        return `--- ${n}.log\n` + fs.readFileSync(path.join(root, n + ".log"), "utf8").slice(-2000);
      } catch {
        return "";
      }
    });
    await teardown(stateFile).catch((te) => console.error("e2e teardown:", te));
    throw new Error(`${e.message}${e.stderr ? "\n" + e.stderr : ""}\n${tail.join("\n")}`);
  }
}

// teardown ends what the rig in stateFile started: its process groups (TERM, then KILL after 10s),
// the tmux server on its home's socket and the headless seats, then its root. A group is signalled only while its leader
// is still the process the rig spawned in this root's session of record.
export async function teardown(stateFile) {
  let state;
  try {
    state = JSON.parse(fs.readFileSync(stateFile, "utf8"));
  } catch {
    return;
  }
  const rig = new Rig(state);
  const errors = [];
  const live = state.groups.filter((g) => ours(g.pid, state.bin));
  for (const g of [...live].reverse()) {
    try {
      process.kill(-g.pid, "SIGTERM");
    } catch (e) {
      if (e.code !== "ESRCH") errors.push(`TERM ${g.name}: ${e.message}`);
    }
  }
  for (const g of live) {
    const end = Date.now() + 10000;
    while (alive(g.pid) && Date.now() < end) await sleep(100);
    if (alive(g.pid)) {
      try {
        process.kill(-g.pid, "SIGKILL");
      } catch (e) {
        if (e.code !== "ESRCH") errors.push(`KILL ${g.name}: ${e.message}`);
      }
    }
  }
  if (fs.existsSync(rig.tmuxSock)) {
    try {
      rig.tmux("kill-server");
    } catch (e) {
      if (!/no server running|error connecting|No such file/.test(String(e.stderr))) errors.push(`tmux kill-server: ${e.stderr || e.message}`);
    }
  }
  // A headless seat leads a process group of its own, which outlives the watcher that started it.
  for (const line of sh("ps", ["-axo", "pid=,pgid=,command="]).split("\n")) {
    const [, pid, group, command] = /^\s*(\d+)\s+(\d+)\s+(.*)$/.exec(line) || [];
    if (pid !== group || !command?.includes(state.bin + "/fake")) continue;
    try {
      process.kill(-group, "SIGTERM");
    } catch (e) {
      if (e.code !== "ESRCH") errors.push(`TERM a headless seat: ${e.message}`);
    }
  }
  const keep = process.env.MUNSU_E2E_KEEP === "1";
  if (!keep) {
    // git worktrees under the home have read-only object files; make them writable first.
    try {
      sh("chmod", ["-R", "u+w", state.root]);
    } catch {}
    fs.rmSync(state.root, { recursive: true, force: true });
  } else {
    console.log(`e2e: kept ${state.root} (MUNSU_E2E_KEEP=1)`);
  }
  if (errors.length) throw new Error(errors.join("; "));
}
