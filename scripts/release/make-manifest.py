#!/usr/bin/env python3
"""Generate manifest.json and SHA256SUMS for a Tokamak CLI release.

The release workflow (.github/workflows/release.yml) and local installer tests
share this script. Given a directory holding the release binaries it writes

  manifest.json   {"version": "2.6.0", "sha256_tokamak-linux-x64": "<hex>", ...}
  SHA256SUMS      "<hex>  <name>" per binary, for `sha256sum -c`

manifest.json is the flat shape that `tokamak update` (src/commands/update.rs),
`tokamak status` and install.sh / install.ps1 read: `version`, one
`sha256_<asset>` key per published binary, and optionally
`claude_code_version` (the Claude Code pin, tokamak-cli/src/claude/pin.rs).
The binaries themselves are served next to it under their asset names.

Standard library only; the output is deterministic for a given input.
"""

import argparse
import hashlib
import json
import re
import sys
from pathlib import Path

# The binaries a full release publishes, before applying a deployment band.
ASSET_NAMES = (
    "tokamak-linux-x64",
    "tokamak-linux-arm64",
    "tokamak-darwin-arm64",
    "tokamak-darwin-x64",
    "tokamak-windows-x64.exe",
)

VERSION_RE = re.compile(r"^\d+\.\d+\.\d+(?:[.+-][0-9A-Za-z.+-]+)?$")


def normalize_version(value: str) -> str:
    """`v2.6.0` and `2.6.0` both name 2.6.0; anything else is rejected."""
    version = value.strip()
    if version[:1] in ("v", "V"):
        version = version[1:]
    if not VERSION_RE.match(version):
        raise ValueError(f"not a release version: {value!r}")
    return version


def sha256_of(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def build(directory: Path, version: str, claude_code_version=None, allow_partial=False, band="prod"):
    """Return (manifest dict, SHA256SUMS text) for the binaries in `directory`."""
    version = normalize_version(version)
    assets = ASSET_NAMES if band == "prod" else tuple(
        name.replace("tokamak-", f"tokamak-{band}-", 1) for name in ASSET_NAMES
    )
    found = [name for name in assets if (directory / name).is_file()]
    missing = [name for name in assets if name not in found]
    if not found:
        raise ValueError(f"no release binaries in {directory}")
    if missing and not allow_partial:
        raise ValueError("missing release binaries: " + ", ".join(missing))
    for name in found:
        if (directory / name).stat().st_size == 0:
            raise ValueError(f"empty release binary: {name}")

    manifest = {"version": version}
    if claude_code_version:
        manifest["claude_code_version"] = claude_code_version.strip()
    sums = []
    for name in found:
        checksum = sha256_of(directory / name)
        manifest[f"sha256_{name}"] = checksum
        sums.append(f"{checksum}  {name}\n")
    return manifest, "".join(sums)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("directory", type=Path, help="directory holding the binaries; outputs are written here")
    parser.add_argument("--version", required=True, help="release version or tag, e.g. 2.6.0 or v2.6.0")
    parser.add_argument("--claude-code-version", help="optional Claude Code pin to publish in the manifest")
    parser.add_argument("--band", choices=("prod", "dev", "stag"), default="prod")
    parser.add_argument("--allow-partial", action="store_true",
                        help="publish only the binaries present (local testing); a release needs all five")
    args = parser.parse_args(argv)
    try:
        manifest, sums = build(args.directory, args.version, args.claude_code_version, args.allow_partial, args.band)
    except ValueError as error:
        print(f"make-manifest: {error}", file=sys.stderr)
        return 1
    (args.directory / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    (args.directory / "SHA256SUMS").write_text(sums, encoding="utf-8")
    print(f"wrote manifest.json and SHA256SUMS for {manifest['version']} "
          f"({len(sums.splitlines())} binaries) in {args.directory}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
