import { closeSync, constants, fstatSync, openSync, statSync } from "node:fs";

// pi skips an untrusted project's own resources without a word in rpc mode, so munsu asks.
// It also holds this agent to MUNSU_LIVE (LiveGuard in munsu's internal/harness), as a chat's agent
// works on when munsu serve ends: without a serve it ends some time after its turn, and it ends when
// what it wrote for munsu takes too much disk.
export default function (pi) {
  const live = JSON.parse(process.env.MUNSU_LIVE ?? "null");
  let busy = false, since = Date.now(), gone = 0, timer;

  // served is whether a munsu serve has its end of our files open. The dir may be another agent's by now.
  const served = () => {
    try {
      if (statSync(live.dir + "/in").ino !== fstatSync(0).ino) return false;
      closeSync(openSync(live.dir + "/here", constants.O_WRONLY | constants.O_NONBLOCK));
      return true;
    } catch {
      return false;
    }
  };
  const look = () => {
    const now = Date.now();
    gone = served() ? 0 : gone || now;
    let why = "";
    if ((fstatSync(1).blocks + fstatSync(2).blocks) * 512 > live.bytes) why = "its output took more disk than munsu allows";
    else if (gone && now - gone > live.all) why = "no munsu serve came back for it";
    else if (gone && !busy && now - Math.max(gone, since) > live.idle) why = "it had nothing to do and no munsu serve";
    if (!why) return;
    console.error("munsu ended this agent: " + why);
    process.kill(process.pid, "SIGTERM");
  };

  pi.on("agent_start", () => { busy = true; });
  pi.on("agent_settled", () => { busy = false; since = Date.now(); });
  pi.on("session_start", (_event, ctx) => {
    if (!ctx.isProjectTrusted()) ctx.ui.setStatus("munsu-trust", "refused");
    clearInterval(timer);
    if (live) timer = setInterval(look, live.tick);
  });
  pi.on("session_shutdown", () => clearInterval(timer));
}
