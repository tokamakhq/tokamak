import { writeFileSync } from "node:fs";

// Only the production band leaves the web origin. Empty/local, dev and stag
// builds retain static CLI serving; the installer/auth origins are not changed here.
const PROD_CLI_ASSETS_ORIGIN = "https://tokamak-cli-assets.pages.dev";
const platforms = [
  "linux-x64",
  "linux-x64-baseline",
  "linux-arm64",
  "darwin-arm64",
  "darwin-x64",
  "windows-x64.exe",
];

const [environment, output] = process.argv.slice(2);
if (process.argv.length !== 4 || !["", "dev", "stag", "prod"].includes(environment)) {
  throw new Error("Usage: node cli-asset-routing.mjs <empty|dev|stag|prod> <output.conf>");
}

const origin = environment === "prod" ? PROD_CLI_ASSETS_ORIGIN : undefined;
let config = "# No external CLI asset routes for local/dev builds.\n";
if (origin) {
  const name = "tokamak";
  const families = platforms.map((platform) => platform.replaceAll(".", "\\.")).join("|");
  config = `# Selected at image build; never redirect CLI auth or arbitrary /cli paths.
set $cli_assets_origin "${origin}";

# Only numbered chunks in the six recognized binary families are downloads.
location ~ "^/cli/(?<cli_asset>${name}-(?:${families})\\.part-[0-9]+)$" {
    include /etc/nginx/security-headers.conf;
    add_header Cache-Control "no-cache, no-store, must-revalidate" always;
    return 302 ${origin}/$cli_asset$is_args$args;
}
`;
}
writeFileSync(output, config);
