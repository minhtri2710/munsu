// Builds the rig once for the run and returns its teardown, which Playwright runs after the last
// spec, failed or not. The rig's state file is handed to the specs through MUNSU_E2E_RIG.
import { setup } from "./rig.js";

export default async function globalSetup() {
  const { stateFile, teardown } = await setup();
  process.env.MUNSU_E2E_RIG = stateFile;
  return teardown;
}
