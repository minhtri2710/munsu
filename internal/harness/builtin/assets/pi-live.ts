// pi skips an untrusted project's own resources without a word in rpc mode, so munsu asks.
export default function (pi) {
  pi.on("session_start", (_event, ctx) => {
    if (!ctx.isProjectTrusted()) ctx.ui.setStatus("munsu-trust", "refused");
  });
}
