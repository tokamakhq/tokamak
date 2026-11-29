import { existsSync, mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { afterEach, describe, expect, it } from "vitest";
import { build, createServer } from "vite";
import { installerDefaults, renderInstaller } from "./installer-defaults";

const templates = path.resolve(import.meta.dirname, "../public");
const directories: string[] = [];
const names = ["install.ps1", "install.sh"];
// Cold PowerShell module loading can exceed Vitest's 5s default on hosted
// Linux runners. Keep the process deadline shorter than the test deadline so
// hung shells are terminated and reported by spawnSync, not left running.
const shellProcessTimeout = 15_000;
const shellTestTimeout = shellProcessTimeout + 5_000;
const powershell = process.platform === "win32" ? "powershell.exe" : "pwsh";
const hasPowerShell = spawnSync(powershell, ["-NoProfile", "-NonInteractive", "-Command", "exit 0"], { timeout: shellProcessTimeout }).status === 0;
const gitBash = path.join(process.env.ProgramFiles || "C:\\Program Files", "Git/bin/bash.exe");
const bash = process.platform === "win32" && existsSync(gitBash) ? gitBash : "bash";
const hasBash = spawnSync(bash, ["--noprofile", "--norc", "-c", "exit 0"], { timeout: shellProcessTimeout }).status === 0;
const downloadCases = [
  ["https://stag.example.com", "", "", "https://stag.example.com"],
  ["https://dev.example.com", "", "", "https://dev.example.com"],
  ["https://tokamak.sh", "", "", "https://tokamak.sh"],
  ["https://stag.example.com", "https://dev.example.com", "", "https://dev.example.com"],
  ["https://stag.example.com", "https://dev.example.com", "https://stag.example.com", "https://stag.example.com"],
];

function fixture() {
  const root = mkdtempSync(path.join(tmpdir(), "tokamak-installer-"));
  directories.push(root);
  mkdirSync(path.join(root, "public"));
  writeFileSync(path.join(root, "index.html"), "<!doctype html><title>Installer test</title>");
  for (const name of names) {
    writeFileSync(path.join(root, "public", name), readFileSync(path.join(templates, name)));
  }
  return root;
}

afterEach(() => {
  for (const directory of directories.splice(0)) {
    // Only remove the exact temporary fixture directories created by this test.
    expect(path.dirname(directory)).toBe(path.resolve(tmpdir()));
    expect(path.basename(directory)).toMatch(/^tokamak-installer-/);
    rmSync(directory, { recursive: true, force: true });
  }
});

describe("deployment installer defaults", () => {
  it.each([
    ["stag", "https://stag.example.com"],
    ["dev", "https://dev.example.com"],
    ["prod", "https://tokamak.sh"],
    [undefined, "https://tokamak.sh"],
  ])("stamps both built installers for %s without modifying their sources", async (environment, origin) => {
    const root = fixture();
    await build({ root, configFile: false, logLevel: "silent", plugins: [installerDefaults(environment)] });
    for (const name of names) {
      const output = readFileSync(path.join(root, "dist", name), "utf8");
      expect(output).toContain(`"${origin}" # TOKAMAK_INSTALLER_DEFAULT_URL`);
      const original = readFileSync(path.join(templates, name), "utf8");
      expect(readFileSync(path.join(root, "public", name), "utf8")).toBe(original);
      // Only the default changes; explicit overrides and per-band binary,
      // config directory, checksum and auth handling remain in the installer.
      expect(output).toBe(renderInstaller(original, origin));
    }
  });

  it("serves staging defaults through Vite, including query strings", async () => {
    const root = fixture();
    const server = await createServer({ root, configFile: false, logLevel: "silent",
      plugins: [installerDefaults("stag")], server: { host: "127.0.0.1", port: 0 } });
    try {
      await server.listen();
      const address = server.httpServer!.address();
      if (!address || typeof address === "string") throw new Error("Missing test server port");
      for (const name of names) {
        const response = await fetch(`http://127.0.0.1:${address.port}/${name}?test=1`);
        expect(response.status).toBe(200);
        expect(await response.text()).toContain('"https://stag.example.com" # TOKAMAK_INSTALLER_DEFAULT_URL');
      }
    } finally {
      await server.close();
    }
  });

  it("fails the build on an unknown deployment or missing/duplicated template marker", () => {
    expect(() => installerDefaults("staging-typo")).toThrow("Unknown installer ENVIRONMENT");
    expect(() => renderInstaller('return "https://tokamak.sh"', "https://stag.example.com")).toThrow("exactly one");
    const line = 'return "https://tokamak.sh" # TOKAMAK_INSTALLER_DEFAULT_URL\n';
    expect(() => renderInstaller(line + line, "https://stag.example.com")).toThrow("exactly one");
  });

  it.skipIf(!hasPowerShell).each(downloadCases)("PowerShell pipe uses served default %s and preserves overrides (%s, %s)", (origin, envOverride, urlOverride, expected) => {
    const source = renderInstaller(readFileSync(path.join(templates, "install.ps1"), "utf8"), origin);
    // Stop at the first download: never install a binary, change PATH, write
    // user configuration, or launch authentication in a regression test.
    const script = `
function Invoke-RestMethod { param([string]$Uri, [switch]$UseBasicParsing); Write-Host "MANIFEST=$Uri"; throw 'Offline test stops before download' }
$source = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('${Buffer.from(source).toString("base64")}'))
${urlOverride ? `& ([scriptblock]::Create($source)) -Url '${urlOverride}'` : "$source | Invoke-Expression"}
`;
    const result = spawnSync(powershell, ["-NoProfile", "-NonInteractive", "-Command", "-"], {
      input: script, encoding: "utf8", timeout: shellProcessTimeout,
      env: { ...process.env, TOKAMAK_BASE_URL: envOverride },
    });
    expect(result.error).toBeUndefined();
    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain(`MANIFEST=${expected}/cli/manifest.json`);
  }, shellTestTimeout);

  it.skipIf(!hasBash).each(downloadCases)("Bash pipe uses served default %s and preserves overrides (%s, %s)", (origin, envOverride, urlOverride, expected) => {
    const source = renderInstaller(readFileSync(path.join(templates, "install.sh"), "utf8"), origin);
    // Simulate a supported platform on any host and fail the first download.
    // The complete installer runs, but never installs or authenticates anything.
    const stubs = `
uname() { if [[ "$1" == "-s" ]]; then echo Linux; else echo x86_64; fi; }
curl() { return 1; }
`;
    const result = spawnSync(bash, ["--noprofile", "--norc", "-s", "--", ...(urlOverride ? ["-url", urlOverride] : [])], {
      input: stubs + source.replace(/\r\n/g, "\n"), encoding: "utf8", timeout: shellProcessTimeout,
      // TOKAMAK_DEBUG shows the download details (the resolved command name
      // and platform) that a normal install keeps quiet.
      env: { ...process.env, TOKAMAK_BASE_URL: envOverride, TOKAMAK_DEBUG: "1" },
    });
    expect(result.error).toBeUndefined();
    expect(result.status, result.stderr).toBe(1);
    expect(result.stdout).toContain(`Failed to download CLI manifest from ${expected}/cli/manifest.json`);
    const cliName = expected.includes("stag.") ? "tokamak-stag" : expected.includes("dev.") ? "tokamak-dev" : "tokamak";
    const label = cliName === "tokamak-stag" ? " (staging)" : cliName === "tokamak-dev" ? " (development)" : "";
    expect(result.stdout).toContain(`Installing Tokamak${label}...`);
    expect(result.stdout).toContain(`Downloading ${cliName} for linux-x64`);
  }, shellTestTimeout);
});
