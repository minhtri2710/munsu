import { writeFileSync } from "node:fs";

export default function (pi) {
  const put = (state) => {
    const file = process.env.MUNSU_BUSY;
    if (file) writeFileSync(file, `gen=${process.env.MUNSU_GEN} state=${state}\n`);
  };
  pi.on("session_start", () => put("idle"));
  pi.on("agent_start", () => put("busy"));
  pi.on("agent_settled", () => put("idle"));
}
