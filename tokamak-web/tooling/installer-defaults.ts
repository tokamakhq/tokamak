import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import type { Plugin, ResolvedConfig } from "vite";

const installers = ["install.ps1", "install.sh"] as const;
/** Where an installer fetches the CLI from unless told otherwise. */
export const DEFAULT_RELEASES_URL = "https://github.com/tokamakhq/tokamak/releases/latest/download";
const defaultLine = /^([ \t]*(?:return|echo) )"[^"]+"( # TOKAMAK_INSTALLER_DEFAULT_URL)\r?$/gm;

interface InstallerDeployment {
  band?: string;
  apiUrl?: string;
}

function stamp(source: string, pattern: RegExp, value: string, variable: string): string {
  if ([...source.matchAll(pattern)].length !== 1) {
    throw new Error(`Installer must have exactly one ${variable} marker`);
  }
  return source.replace(pattern, (_, prefix: string, suffix: string) => `${prefix}"${value}"${suffix}`);
}

export function renderInstaller(source: string, origin: string, deployment: InstallerDeployment = {}): string {
  let rendered = stamp(source, defaultLine, origin, "TOKAMAK_INSTALLER_DEFAULT_URL");
  if (deployment.band) {
    rendered = stamp(rendered, /^(.*?)"[^"\r\n]*"( # TOKAMAK_INSTALLER_DEFAULT_BAND)\r?$/gm,
      deployment.band, "TOKAMAK_INSTALLER_DEFAULT_BAND");
  }
  if (deployment.apiUrl) {
    rendered = stamp(rendered, /^(.*?)"[^"\r\n]*"(,? # TOKAMAK_INSTALLER_DEFAULT_API_URL)\r?$/gm,
      deployment.apiUrl, "TOKAMAK_INSTALLER_DEFAULT_API_URL");
  }
  return rendered;
}

/**
 * Vite copies public files verbatim; stamp the installer default explicitly.
 * `releasesUrl` (build variable TOKAMAK_INSTALLER_RELEASES_URL) lets a
 * self-hosted web app point its installers at its own release source, for
 * example `https://tokamak.example.com/cli`; the default is the latest GitHub
 * Release. Users can still override it with TOKAMAK_RELEASES_URL.
 */
export function installerDefaults(releasesUrl?: string, deployment: InstallerDeployment = {}): Plugin {
  const origin = (releasesUrl || DEFAULT_RELEASES_URL).trim().replace(/\/+$/, "");
  const isShellSafeUrl = (value: string) => /^https?:\/\/[^\s"'$`\\]+$/.test(value);
  if (!isShellSafeUrl(origin)) {
    throw new Error(`Invalid TOKAMAK_INSTALLER_RELEASES_URL: ${releasesUrl}`);
  }
  if (deployment.band && !["prod", "dev", "stag"].includes(deployment.band)) {
    throw new Error("Invalid TOKAMAK_INSTALLER_BAND");
  }
  if (deployment.apiUrl && !isShellSafeUrl(deployment.apiUrl)) {
    throw new Error("Invalid TOKAMAK_INSTALLER_API_URL");
  }
  let config: ResolvedConfig;

  const render = (name: (typeof installers)[number]): string => {
    return renderInstaller(readFileSync(path.join(config.publicDir, name), "utf8"), origin, deployment);
  };

  return {
    name: "tokamak-installer-defaults",
    configResolved(resolved) {
      config = resolved;
    },
    // Use the same defaults under Vite as in the nginx/Pages build output.
    configureServer(server) {
      server.middlewares.use((req, res, next) => {
        const pathname = req.url?.split("?", 1)[0];
        const name = installers.find((file) => pathname === `/${file}`);
        if (!name || (req.method !== "GET" && req.method !== "HEAD")) return next();
        try {
          res.setHeader("Content-Type", "text/plain; charset=utf-8");
          res.setHeader("Cache-Control", "no-cache");
          res.end(req.method === "HEAD" ? undefined : render(name));
        } catch (error) {
          next(error);
        }
      });
    },
    writeBundle() {
      for (const name of installers) {
        writeFileSync(path.resolve(config.root, config.build.outDir, name), render(name));
      }
    },
  };
}
