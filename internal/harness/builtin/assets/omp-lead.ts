import { spawn, spawnSync } from "node:child_process";

// munsu lead loads this. Its bell, run as MUNSU_BIN, finds the lead by MUNSU_LEAD_PID, which it
// inherits; munsu lead sets both (spec §6 Lead bell).
export default function (pi) {
  const bin = process.env.MUNSU_BIN;
  if (!bin) return;
  let waiter;
  const wait = () => {
    let line = "";
    waiter = spawn(bin, ["lead", "bell", "--wait"], { stdio: ["ignore", "ignore", "pipe"] });
    waiter.stderr.on("data", (d) => (line += d));
    waiter.on("exit", (code) => {
      waiter = undefined;
      if (code !== 2) return;
      pi.sendMessage({ customType: "munsu", content: line.trim(), display: true }, { deliverAs: "aside" });
      wait();
    });
  };
  pi.on("session_start", () => {
    if (!waiter) wait();
  });
  pi.on("session_shutdown", () => waiter?.kill());
  pi.on("session_stop", () => {
    const r = spawnSync(bin, ["lead", "bell"], { encoding: "utf8" });
    if (r.status === 2) return { decision: "block", reason: r.stderr.trim() };
  });
}
