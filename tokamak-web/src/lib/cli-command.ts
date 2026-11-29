import { apiOrigin } from "./api-origin";

// The CLI ships as one binary under three names — `tokamak` (prod),
// `tokamak-dev` and `tokamak-stag` — each bound to its own API host and its
// own ~/.tokamak-<band> config dir (tokamak-cli/src/band.rs). Every command the
// web app tells a user to type must therefore name the binary that talks to
// THIS deployment: a staging page that says `tokamak auth` sends the user to
// the prod binary, whose config dir and default endpoint are prod's.
//
// The band is read off the deployment's API origin, the same way the CLI maps
// a URL back to a band, so the two can never disagree. Anything that is not a
// known tokamak.sh host (a custom gateway, a local stack) is the plain
// `tokamak` binary pointed at that host with --api-url.
const BAND_HOSTS: ReadonlyArray<readonly [hosts: readonly string[], command: string]> = [
  [["api-stag.example.com", "stag.example.com"], "tokamak-stag"],
  [["api-dev.example.com", "dev.example.com"], "tokamak-dev"],
];

export const DEFAULT_CLI_COMMAND = "tokamak";

/** The CLI binary name for a deployment, from its API origin (defaults to this page's). */
export function cliCommandName(origin: string = apiOrigin()): string {
  let host: string;
  try {
    host = new URL(origin).hostname.toLowerCase();
  } catch {
    return DEFAULT_CLI_COMMAND;
  }
  for (const [hosts, command] of BAND_HOSTS) {
    if (hosts.includes(host)) return command;
  }
  return DEFAULT_CLI_COMMAND;
}
