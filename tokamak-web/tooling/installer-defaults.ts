import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import type { Plugin, ResolvedConfig } from "vite";

const installers = ["install.ps1", "install.sh"] as const;
const origins = new Map([
  ["prod", "https://tokamak.sh"],
  ["dev", "https://dev.example.com"],
  ["stag", "https://stag.example.com"],
]);
const defaultLine = /^([ \t]*(?:return|echo) )"[^"]+"( # TOKAMAK_INSTALLER_DEFAULT_URL)\r?$/gm;

export function renderInstaller(source: string, origin: string): string {
  if ([...source.matchAll(defaultLine)].length !== 1) {
    throw new Error("Installer must have exactly one TOKAMAK_INSTALLER_DEFAULT_URL marker");
  }
  return source.replace(defaultLine, `$1"${origin}"$2`);
}

/** Vite copies public files verbatim; stamp the installer default explicitly. */
export function installerDefaults(environment = "prod"): Plugin {
  const origin = origins.get(environment || "prod");
  if (!origin) throw new Error(`Unknown installer ENVIRONMENT: ${environment}`);
  let config: ResolvedConfig;

  const render = (name: (typeof installers)[number]): string => {
    return renderInstaller(readFileSync(path.join(config.publicDir, name), "utf8"), origin);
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
