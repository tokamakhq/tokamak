#!/usr/bin/env python3
"""Compare the coding clients' latest upstream releases with the versions
tokamak-cli's launchers were reviewed against.

The reviewed and floor versions are read from
tokamak-cli/src/launch/client_versions.rs, so this script never carries its own
copy. Upstream sources are public, unauthenticated feeds:

  Codex CLI       https://registry.npmjs.org/@openai/codex/latest
  Codex app       https://persistent.oaistatic.com/codex-app-prod/windows-store-update.json
  Claude Desktop  https://claude.ai/api/desktop/win32/x64/msix/latest/redirect (Location)

It also compares the live Codex config schema with the schema at the reviewed
tag: a changed schema is a reason to re-run the integration checklist even
before a version bump matters.

Writes a Markdown report (--report) and, under GitHub Actions, sets the step
output drift=true|false. Exit status is 0 unless the source file cannot be read.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import sys
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SOURCE = ROOT / "tokamak-cli" / "src" / "launch" / "client_versions.rs"
TIMEOUT = 30
USER_AGENT = "tokamak-client-upstream-watch"

CODEX_SCHEMA_LIVE = "https://developers.openai.com/codex/config-schema.json"
CODEX_SCHEMA_AT_TAG = "https://raw.githubusercontent.com/openai/codex/rust-v{version}/codex-rs/core/config.schema.json"


def reviewed_clients(source: str) -> dict[str, dict[str, str]]:
    """{CONST_NAME: {label, reviewed, floor}} from the Rust constants."""
    out: dict[str, dict[str, str]] = {}
    pattern = re.compile(
        r"pub const (\w+): ReviewedClient = ReviewedClient \{\s*"
        r'label: "([^"]+)",\s*reviewed: "([^"]+)",\s*floor: "([^"]+)",',
        re.S,
    )
    for name, label, reviewed, floor in pattern.findall(source):
        out[name] = {"label": label, "reviewed": reviewed, "floor": floor}
    return out


def version_key(version: str) -> tuple[int, ...]:
    numeric = re.split(r"[-+]", version.strip(), maxsplit=1)[0]
    return tuple(int(part) for part in numeric.split(".") if part.isdigit())


def fetch(url: str, method: str = "GET") -> urllib.request.addinfourl:
    request = urllib.request.Request(url, method=method, headers={"User-Agent": USER_AGENT})
    return urllib.request.urlopen(request, timeout=TIMEOUT)  # noqa: S310 - fixed https URLs


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):  # type: ignore[override]
        return None


def latest_codex_cli() -> str:
    with fetch("https://registry.npmjs.org/@openai/codex/latest") as response:
        return json.load(response)["version"]


def latest_codex_app() -> str:
    url = "https://persistent.oaistatic.com/codex-app-prod/windows-store-update.json"
    with fetch(url) as response:
        return json.load(response)["buildVersion"]


def latest_claude_desktop() -> str:
    url = "https://claude.ai/api/desktop/win32/x64/msix/latest/redirect"
    opener = urllib.request.build_opener(NoRedirect)
    # GET without following: the endpoint answers HEAD with 405, and the
    # redirect target (the MSIX itself) is ~300 MB.
    request = urllib.request.Request(url, method="GET", headers={"User-Agent": USER_AGENT})
    try:
        opener.open(request, timeout=TIMEOUT)
    except urllib.error.HTTPError as redirect:
        location = redirect.headers.get("Location", "")
        match = re.search(r"/releases/win32/x64/(\d+(?:\.\d+)+)/", location)
        if match:
            return match.group(1)
        raise RuntimeError(f"no version in redirect (HTTP {redirect.code})") from redirect
    raise RuntimeError("expected a redirect to the latest MSIX")


def schema_digest(url: str) -> str:
    with fetch(url) as response:
        document = json.load(response)
    canonical = json.dumps(document, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(canonical.encode()).hexdigest()


LATEST = {
    "CODEX_CLI": latest_codex_cli,
    "CODEX_APP": latest_codex_app,
    "CLAUDE_DESKTOP": latest_claude_desktop,
}


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--report", type=Path, required=True)
    args = parser.parse_args()

    try:
        clients = reviewed_clients(SOURCE.read_text(encoding="utf-8"))
    except OSError as error:
        print(f"cannot read {SOURCE}: {error}", file=sys.stderr)
        return 1
    missing = sorted(set(LATEST) - set(clients))
    if missing:
        print(f"{SOURCE} no longer defines {', '.join(missing)}", file=sys.stderr)
        return 1

    rows: list[str] = []
    drift = False
    for name, read_latest in LATEST.items():
        client = clients[name]
        try:
            latest = read_latest()
        except Exception as error:  # noqa: BLE001 - every feed failure is reported, not fatal
            rows.append(f"| {client['label']} | {client['reviewed']} | could not read ({type(error).__name__}) | unknown |")
            drift = True
            continue
        if version_key(latest) > version_key(client["reviewed"]):
            status = "**newer upstream**"
            drift = True
        else:
            status = "reviewed"
        rows.append(f"| {client['label']} | {client['reviewed']} | {latest} | {status} |")

    schema_note = ""
    codex_reviewed = clients["CODEX_CLI"]["reviewed"]
    try:
        live = schema_digest(CODEX_SCHEMA_LIVE)
        tagged = schema_digest(CODEX_SCHEMA_AT_TAG.format(version=codex_reviewed))
        if live != tagged:
            schema_note = (
                f"\nThe published Codex config schema differs from the one at `rust-v{codex_reviewed}`; "
                "re-check every key the Codex and Codex app launchers write.\n"
            )
            drift = True
    except Exception as error:  # noqa: BLE001
        schema_note = f"\nThe Codex config schema could not be compared ({type(error).__name__}).\n"
        drift = True

    report = "\n".join(
        [
            "Weekly comparison of upstream client releases with the versions the launchers were reviewed",
            "against (`tokamak-cli/src/launch/client_versions.rs`). Generated by "
            "`.github/workflows/client-upstream-watch.yml`; this issue is updated in place.",
            "",
            "| Client | Reviewed | Latest upstream | Status |",
            "|---|---|---|---|",
            *rows,
            schema_note,
            "To clear an entry: run the upgrade checklist in "
            "`.agents/skills/tokamak-tool-integration/SKILL.md` against the new release, then bump "
            "`reviewed` in `client_versions.rs`. A newer release is not a failure: launches warn only "
            "below the floor.",
            "",
        ]
    )
    args.report.write_text(report, encoding="utf-8")
    print(report)

    output = os.environ.get("GITHUB_OUTPUT")
    if output:
        with open(output, "a", encoding="utf-8") as handle:
            handle.write(f"drift={'true' if drift else 'false'}\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
