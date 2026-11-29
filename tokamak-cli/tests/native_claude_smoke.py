"""Exercise an installed Claude client against a local mock, with no inference.

Run: python tokamak-cli/tests/native_claude_smoke.py --tokamak /path/to/tokamak
The executable must include the Pool model-reset changes. No real credentials,
user settings, repository prompts or external inference endpoint are used.
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def check(binary, selected, expected_prefix):
    observed = []
    identities = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def reply(self, status, payload):
            body = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("X-Tokamak-Native-Claude-Routing", "configured")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            self.reply(200, {"data": [{"id": "claude-haiku-test"}]})

        def do_POST(self):
            data = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or "{}")
            if "model" in data:
                observed.append(data["model"])
                blocks = data.get("system", [])
                identities.append(blocks[0].get("text", "") if isinstance(blocks, list) and blocks else "")
            self.reply(400, {"type": "error", "error": {
                "type": "invalid_request_error", "message": "Local smoke check complete."
            }})

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    worker = threading.Thread(target=server.serve_forever, daemon=True)
    worker.start()
    try:
        with tempfile.TemporaryDirectory(prefix="tokamak-native-smoke-") as folder:
            root = Path(folder)
            config = root / ".claude"
            config.mkdir()
            settings = config / "settings.json"
            saved = "claude-invalid-saved-selection"
            settings.write_text(json.dumps({"model": saved}), encoding="utf-8")
            env = {k: v for k, v in os.environ.items()
                   if not k.startswith(("ANTHROPIC_", "CLAUDE_", "TOKAMAK_", "OTEL_"))}
            env.update({
                "HOME": folder, "USERPROFILE": folder, "CLAUDE_CONFIG_DIR": str(config),
                "TOKAMAK_API_KEY": "local-test-only",
                "TOKAMAK_BASE_URL": f"http://127.0.0.1:{server.server_port}",
                "TOKAMAK_SKIP_AUTO_UPDATE": "1",
                # Deliberately inherited stale values must be cleared by Tokamak.
                "ANTHROPIC_MODEL": saved, "ANTHROPIC_DEFAULT_OPUS_MODEL": saved,
                "CLAUDE_CODE_AUTO_COMPACT_WINDOW": "200000",
                "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "80",
            })
            command = [binary, "launch", "claude", "--no-pin-claude", "--no-install-skills"]
            command += ["--"]
            if selected:
                command += ["--model", selected]
            command += ["-p", "Reply OK", "--max-turns", "1"]
            subprocess.run(command, cwd=root, env=env, capture_output=True, timeout=45, check=False)
            assert observed, "No model request reached the mock"
            assert all(m != saved and m.startswith(expected_prefix) for m in observed), observed
            assert all("[1m]" not in m for m in observed), observed
            assert json.loads(settings.read_text(encoding="utf-8"))["model"] == saved
            allowed = {
                "You are Claude Code, Anthropic's official CLI for Claude.",
                "You are a Claude agent, built on Anthropic's Claude Agent SDK.",
            }
            assert all(identity in allowed for identity in identities), "Unrecognized client identity block"
            print(json.dumps({"selection": selected or "default", "requested_models": observed, "passed": True}))
    finally:
        server.shutdown()
        server.server_close()
        worker.join()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tokamak", required=True)
    args = parser.parse_args()
    binary = str(Path(args.tokamak).resolve(strict=True))
    for selected, prefix in [
        (None, "claude-"), ("fable", "claude-fable-"),
        ("sonnet", "claude-sonnet-"), ("haiku", "claude-haiku-"),
        ("claude-fable-5-1[1m]", "claude-fable-5-1"),
    ]:
        check(binary, selected, prefix)
