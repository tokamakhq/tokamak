#!/usr/bin/env python3
"""Exercise customer/admin nginx security and callback log contracts locally."""

from pathlib import Path
import re
import subprocess
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

ROOT = Path(__file__).resolve().parents[1]


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True).strip()


def get(base, path, expected=None, headers=None):
    request = Request(base + path, headers=headers or {})
    try:
        response = urlopen(request, timeout=5)
    except HTTPError as error:
        response = error
    with response:
        if expected is not None:
            assert response.status == expected, (path, response.status)
        return response.status, response.headers


def assert_baseline(headers):
    assert headers["X-Content-Type-Options"] == "nosniff"
    assert headers["Referrer-Policy"] == "no-referrer"
    assert "object-src 'none'" in headers["Content-Security-Policy"]
    assert "base-uri 'self'" in headers["Content-Security-Policy"]


def run_case(name, config, security, port, spa_paths, template=False):
    with tempfile.TemporaryDirectory(prefix=f"tokamak-{name}-security-") as directory:
        public = Path(directory)
        public.chmod(0o755)
        (public / "assets").mkdir()
        (public / "assets").chmod(0o755)
        (public / "assets/index-12345678.js").write_text("console.log('fixture');", encoding="utf-8")
        (public / "index.html").write_text("<h1>fixture</h1>", encoding="utf-8")
        rendered = public / "nginx.conf"
        config_text = config.read_text(encoding="utf-8")
        if template:
            config_text = config_text.replace("${TOKAMAK_BACKEND}", "http://127.0.0.1:9")
        rendered.write_text(config_text, encoding="utf-8")
        mounts = [
            "--mount", f"type=bind,src={rendered},dst=/etc/nginx/nginx.conf,readonly",
            "--mount", f"type=bind,src={security},dst=/etc/nginx/security-headers.conf,readonly",
            "--mount", f"type=bind,src={public},dst=/usr/share/nginx/html,readonly",
        ]
        if not template:
            mounts.extend([
                "--mount",
                f"type=bind,src={ROOT / 'tokamak-web/nginx-docs-static.conf'},dst=/etc/nginx/tokamak-docs.conf,readonly",
            ])
        container = docker(
            "run", "--rm", "-d", "-p", f"127.0.0.1::{port}", *mounts,
            "nginx:alpine",
        )
        try:
            base = "http://" + docker("port", container, f"{port}/tcp")
            for attempt in range(30):
                try:
                    get(base, "/health", expected=200)
                    break
                except (URLError, TimeoutError, ConnectionError):
                    if attempt == 29:
                        raise
                    time.sleep(0.1)
            _, callback_headers = get(
                base,
                "/auth/callback?code=credential-canary&state=state-canary",
                expected=200,
                headers={"Referer": "https://idp.example/callback?code=referrer-canary"},
            )
            assert_baseline(callback_headers)
            assert "no-store" in ",".join(callback_headers.get_all("Cache-Control", []))
            # Trailing-slash and CLI callbacks are SPA routes too, never proxied.
            for path in spa_paths:
                _, headers = get(base, path + "?code=credential-canary", expected=200)
                assert_baseline(headers)
                assert "no-store" in ",".join(headers.get_all("Cache-Control", []))
            _, asset_headers = get(
                base,
                "/assets/index-12345678.js?token=query-canary",
                expected=200,
                headers={"Referer": "https://example.test/?token=referrer-canary"},
            )
            assert_baseline(asset_headers)
            assert "immutable" in ",".join(asset_headers.get_all("Cache-Control", []))
            time.sleep(0.1)
            # nginx:alpine links access.log to stdout, so read the container
            # stream rather than catting the symlink from a second process.
            logs = docker("logs", container)
            assert "credential-canary" not in logs
            assert "query-canary" not in logs
            assert "referrer-canary" not in logs
            assert re.search(r'"(?:GET|HEAD) /(?:auth/callback|index.html)(?: HTTP/1.1)"', logs)
            print(f"PASS {name} callback, headers, cache and access-log contract")
        finally:
            subprocess.run(["docker", "rm", "-f", container], check=False, stdout=subprocess.DEVNULL)


def main():
    run_case(
        "web",
        ROOT / "tokamak-web/nginx.conf",
        ROOT / "tokamak-web/security-headers.conf",
        3001,
        ["/auth/callback/", "/auth/cli-callback", "/auth/cli-callback/"],
    )
    run_case(
        "admin",
        ROOT / "tokamak-admin/nginx.conf.template",
        ROOT / "tokamak-admin/security-headers.conf",
        3003,
        ["/auth/callback/"],
        template=True,
    )
    print("Web security regression checks passed.")


if __name__ == "__main__":
    main()
