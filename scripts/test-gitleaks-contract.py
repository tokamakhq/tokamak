#!/usr/bin/env python3
"""Exercise the repository's scanner policy using synthetic, local-only fixtures.

Run from the repository root with Python 3.11+ and the exact CI scanner:
    python3 scripts/test-gitleaks-contract.py --gitleaks /path/to/gitleaks

Scanner output and findings stay in an isolated temporary directory. Only paths
and rule IDs are used in assertions; no credential values are printed.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import tomllib


VERSION = "8.30.1"
ROOT = Path(__file__).resolve().parents[1]
CONFIG = ROOT / ".gitleaks.toml"


def run(args, cwd=None, env=None):
    result = subprocess.run(args, cwd=cwd, env=env, capture_output=True, text=True, timeout=120)
    if result.returncode != 0:
        raise AssertionError(f"command failed ({result.returncode}): {Path(args[0]).name}")
    return result.stdout.strip()


def scan(binary, config, directory, report, history=None, relative=False):
    args = [binary, "dir" if history is None else "git", "." if relative else str(directory),
            "--config", str(config), "--redact", "--no-banner",
            "--report-format", "json", "--report-path", str(report)]
    if history is not None:
        args += ["--log-opts", history]
    result = subprocess.run(args, cwd=directory if relative else ROOT, capture_output=True, text=True, timeout=120)
    if result.returncode not in (0, 1) or not report.is_file():
        raise AssertionError("scanner execution failed or did not produce a report")
    findings = json.loads(report.read_text())
    if not isinstance(findings, list) or bool(findings) != (result.returncode == 1):
        raise AssertionError("scanner exit status and findings disagree")
    metadata = set()
    for finding in findings:
        if finding.get("Secret") != "REDACTED":
            raise AssertionError("scanner emitted an unredacted secret")
        file = Path(finding["File"])
        if file.is_absolute():
            file = file.relative_to(directory)
        if ".." in file.parts or not finding.get("RuleID"):
            raise AssertionError("invalid scanner path/rule metadata")
        metadata.add((file.as_posix(), finding["RuleID"]))
    return metadata


def write(directory, name, content):
    file = directory / name
    file.parent.mkdir(parents=True, exist_ok=True)
    file.write_text(content + "\n")


def literal(pattern):
    # Enforce exact literals, not arbitrary regex families. Bracketed single
    # characters merely break scanner-shaped prefixes in the config itself.
    if not pattern.startswith("^") or not pattern.endswith("$"):
        raise AssertionError("every fixture exception must be anchored")
    pattern = pattern[1:-1]
    pattern = re.sub(r"\[([A-Za-z])\]", r"\1", pattern)
    value = []
    i = 0
    while i < len(pattern):
        char = pattern[i]
        if char == "\\":
            i += 1
            if i == len(pattern) or pattern[i].isalnum():
                raise AssertionError("fixture exception is not an exact literal")
            char = pattern[i]
        elif char in ".*+?{}[]()|^$":
            raise AssertionError("fixture exception contains a regex family")
        value.append(char)
        i += 1
    return "".join(value)


def content(rule, value):
    if rule == "curl-auth-header":
        return 'curl https://example.invalid/v1/models -H "Authorization: Bearer ' + value + '"'
    if rule == "generic-api-key":
        return 'api_key = "' + value + '"'
    return value


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--gitleaks", default="gitleaks")
    args = parser.parse_args()
    binary = shutil.which(args.gitleaks)
    if not binary or run([binary, "version"]) != VERSION:
        raise AssertionError(f"gitleaks {VERSION} is required")
    policy = tomllib.loads(CONFIG.read_text())
    if policy.get("extend") != {"path": "scripts/security/gitleaks-default.toml"} or "allowlists" in policy:
        raise AssertionError("pinned default rules must be retained; no custom global allowlists")
    defaults = (ROOT / policy["extend"]["path"]).read_bytes()
    if hashlib.sha256(defaults).hexdigest() != "dc9b08b900e51a523f49888fad0805f402f521f696294e07e0ccb0842c360aad":
        raise AssertionError("pinned default rules changed; review their provenance")
    original = defaults.replace(b"paths = [\n", b"paths = [\n    '''gitleaks\\.toml''',\n", 1) + b"\n"
    if hashlib.sha256(original).hexdigest() != "e163e53b9e7e8a8511e77271e2b323ed057759542a6d988258afe3a1fa329caf":
        raise AssertionError("defaults differ from upstream beyond the filename exclusion and trailing blank line")
    for rule in policy.get("rules", []):
        if set(rule) != {"id", "allowlists"}:
            raise AssertionError("default detecting rules must not be overridden")
        for allowlist in rule["allowlists"]:
            allowed_fields = {"description", "regexes"}
            if rule["id"] == "aws-amazon-bedrock-api-key-short-lived":
                allowed_fields.add("regexTarget")
                if allowlist.get("regexTarget") != "line":
                    raise AssertionError("Bedrock detector definition must be scoped to its exact source line")
            if set(allowlist) != allowed_fields:
                raise AssertionError("only rule-scoped exact exceptions are permitted")

    # Respect the caller's temp directory (CI uses RUNNER_TEMP). All reports,
    # synthetic credentials and repositories disappear after the test.
    with tempfile.TemporaryDirectory(prefix="gitleaks-contract-") as temp:
        base = Path(temp)
        safe, near, paths = base / "safe", base / "near", base / "paths"
        for directory in (safe, near, paths):
            directory.mkdir()
        expected = set()
        count = 0
        for rule in policy["rules"]:
            for allowlist in rule["allowlists"]:
                for pattern in allowlist["regexes"]:
                    if rule["id"] == "aws-amazon-bedrock-api-key-short-lived":
                        if not pattern.startswith("(?m)^regex = "):
                            raise AssertionError("detector exception must match only its literal source line")
                        pattern = pattern.removeprefix("(?m)")
                    value = literal(pattern)
                    name = f"fixture-{count}.txt"
                    safe_content = content(rule["id"], value)
                    if rule["id"] == "aws-amazon-bedrock-api-key-short-lived":
                        safe_content = "# detector definition\n" + safe_content
                    write(safe, name, safe_content)
                    # Change a body character, preserving the detecting prefix.
                    # For PEM/JWT shapes change the body, not the closing armor.
                    if rule["id"] == "aws-amazon-bedrock-api-key-short-lived":
                        # The upstream rule detects a fixed prefix. Allow only
                        # its literal definition line, never that prefix in a
                        # credential assignment, even beside an allowed line.
                        changed = value + '\napi_key = "' + value.split("'''")[1] + 'Q7m4Z9x2"'
                    elif rule["id"] == "private-key":
                        changed = value.replace("MIIE", "MIIF", 1)
                    elif rule["id"] == "jwt":
                        changed = value.replace("signaturevalue", "signatureother")
                    elif rule["id"] == "curl-auth-header":
                        changed = value + "Q7xyz"
                    else:
                        changed = value[:-1] + ("Z" if value[-1] != "Z" else "Y")
                        if rule["id"] == "digitalocean-pat":
                            changed = value[:-1] + "a"
                        if re.fullmatch(r"[0-9a-f-]{36}", value):
                            changed = value[:-1] + ("a" if value[-1] != "a" else "b")
                    if rule["id"] == "generic-api-key" and value in ("idempotency-1", "RC.API_KEY_SCOPE_MISSING.v1", "JWT_SIGNING_SECRET=", "TOKAMAK_DELEGATION_JWKS_URL="):
                        changed = value + "Q7m4Z9x2"
                    write(near, name, content(rule["id"], changed))
                    # The default scanner deduplicates overlapping PAT/generic
                    # detections. A changed PAT assignment is caught by PAT first.
                    detecting_rule = "github-pat" if rule["id"] == "generic-api-key" and value.startswith("gh" + "p_") else rule["id"]
                    expected.add((name, detecting_rule))
                    count += 1
        assert scan(binary, CONFIG, safe, base / "safe.json") == set(), "known fixtures must be allowed"
        actual = scan(binary, CONFIG, near, base / "near.json")
        missing = expected - actual
        assert not missing, f"near misses not detected (path/rule only): {sorted(missing)}"

        # Runtime joins (not compiler-folded concatenation) keep both this
        # script and its .pyc cache from becoming their own canary findings.
        token = "".join(("gh", "p_", "Q7m2V9a4R8c1E6z3T5y0U2i9O4p7A1s8D6f3"))
        uuid = "-".join(("f19a74c3", "892e", "4d61", "b7a5", "63e0219ca84d"))
        # One historical public account identifier is not a family exemption.
        # Derive its value from the reviewed exact rule instead of copying the
        # scanner-shaped historical fixture into this script or its bytecode.
        public_account_rules = [
            pattern
            for rule in policy["rules"] if rule["id"] == "generic-api-key"
            for allowlist in rule["allowlists"]
            if allowlist["description"] == "Historical public account identifier in the gateway delegation-refusal fixture; not a credential."
            for pattern in allowlist["regexes"]
        ]
        assert len(public_account_rules) == 1, "exactly one historical public-account exception is permitted"
        public_account = literal(public_account_rules[0])
        assert re.fullmatch(r"usr_[0-9a-f]{32}", public_account), "exception must be one public account identifier"
        account_near = base / "public-account-near"
        account_near.mkdir()
        altered = public_account[:-1] + ("a" if public_account[-1] != "a" else "b")
        variants = {
            "changed-account.txt": altered,
            "prefixed-account.txt": "Z9" + public_account,
            "suffixed-account.txt": public_account + "Z9",
            "unrelated-key.txt": uuid,
        }
        for name, value in variants.items():
            write(account_near, name, content("generic-api-key", value))
        assert scan(binary, CONFIG, account_near, base / "public-account-near.json") == {
            (name, "generic-api-key") for name in variants
        }, "historical account exception must not exempt altered/prefixed/suffixed ids or unrelated keys"

        # Reviewed history: each reviewed UUID in its exact source context is allowed,
        # while a one-character change in that same context is still detected.
        # The values come from the policy, so this file only holds allowed ones.
        generic = {
            literal(pattern)
            for rule in policy["rules"] if rule["id"] == "generic-api-key"
            for allowlist in rule["allowlists"] for pattern in allowlist["regexes"]
        }
        source_contexts = {
            "authsyncoutboxrepo.go": ("1c6e8a24-5b97-4f3d-8e02-7a4d9c1b6e35",
                                      '\t\t\t"failed to read auth sync fact state", "{}")'),
            "people-settings.test.tsx": ("5f0c2b1e-8d4a-4c6e-9b7f-2a1d3e4f5a6b",
                                         'const KEYCLOAK_SUB = "{}";'),
        }
        context_safe, context_near = base / "context-safe", base / "context-near"
        for directory in (context_safe, context_near):
            directory.mkdir()
        for name, (value, line) in source_contexts.items():
            assert value in generic, "reviewed history value must stay an exact generic-api-key exception"
            write(context_safe, name, line.format(value))
            middle = 20  # a hex digit of the fourth group, not a hyphen
            changed = value[:middle] + ("a" if value[middle] != "a" else "b") + value[middle + 1:]
            write(context_near, name, line.format(changed))
        assert scan(binary, CONFIG, context_safe, base / "context-safe.json") == set(), "reviewed history source lines must be allowed"
        assert scan(binary, CONFIG, context_near, base / "context-near.json") == {
            (name, "generic-api-key") for name in source_contexts
        }, "one-character changes of the reviewed values must still be detected in their source context"

        former_paths = [
            "README.md", "nested/README.md", ".claude/skills/check/SKILL.md",
            "tokamak-services/services/auth/swagger/swagger.json",
            "tokamak-services/services/core/swagger/swagger.yaml",
            "gitleaks-results.json", "nested/gitleaks-report.json",
            "nested/.gitleaks.toml", "unsafe.gitleaks.toml",
            "tokamak-services/services/core/internal/domain/example.go",
            "api-service/example.go", "tokamak-services/docs/rollouts/example.md",
        ]
        for name in former_paths:
            write(paths, name, 'api_key = "' + token + '"')
        go = "tokamak-services/services/auth/internal/uuid.go"
        write(paths, go, 'const reasonID = "' + literal("^a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d$")
              + '"\nconst api_key = "' + uuid + '"')
        write(paths, ".env.example", 'api_key = "' + uuid + '"')
        write(paths, "runbook.md", 'api_key = "' + uuid + '"')
        # The root policy file must remain scannable too; use a separate config
        # outside the scanned directory so the appended synthetic assignment is
        # scanner input, not executable TOML.
        write(paths, ".gitleaks.toml", CONFIG.read_text() + '\n# api_key = "' + token + '"')
        expected_paths = {(name, "github-pat") for name in former_paths + [".gitleaks.toml"]}
        expected_paths |= {(name, "generic-api-key") for name in (go, ".env.example", "runbook.md")}
        actual_paths = scan(binary, CONFIG, paths, base / "paths.json")
        assert expected_paths <= actual_paths, f"formerly hidden paths missed (path/rule only): {sorted(expected_paths - actual_paths)}"

        # Reproduce the exact relative-path mode that hid service Go sources.
        # Extension paths resolve from cwd, so the fixture runner uses a copy
        # differing only in the absolute location of the same pinned defaults.
        relative_config = base / "relative-policy.toml"
        extension = ROOT / policy["extend"]["path"]
        relative_config.write_text(CONFIG.read_text().replace(
            'path = "scripts/security/gitleaks-default.toml"',
            'path = "' + extension.as_posix() + '"'))
        assert expected_paths <= scan(binary, relative_config, paths, base / "relative-dir.json", relative=True), "relative-directory canary missed"

        # Isolate Git config/hooks/signing from the developer's account.
        env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
                   GIT_AUTHOR_NAME="Scanner fixture", GIT_COMMITTER_NAME="Scanner fixture",
                   GIT_AUTHOR_EMAIL="fixture@example.invalid", GIT_COMMITTER_EMAIL="fixture@example.invalid")
        def path_git(*argv):
            return run(["git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", *argv], cwd=paths, env=env)
        path_git("init", "-q")
        path_git("add", ".")
        path_git("commit", "-qm", "synthetic path canaries")
        assert expected_paths <= scan(binary, relative_config, paths, base / "relative-git.json", "--all", relative=True), "relative-git canary missed"

        repo = base / "history"
        repo.mkdir()
        def git(*argv):
            return run(["git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", *argv], cwd=repo, env=env)
        git("init", "-q")
        write(repo, "README.md", token)
        git("add", ".")
        git("commit", "-qm", "synthetic base finding")
        base_sha = git("rev-parse", "HEAD")
        git("rm", "README.md")
        git("commit", "-qm", "remove base finding")
        clean_sha = git("rev-parse", "HEAD")
        assert scan(binary, CONFIG, repo, base / "clean.json") == set(), "working tree should be clean"
        assert scan(binary, CONFIG, repo, base / "deleted.json", "--all") == {("README.md", "github-pat")}, "deleted history missed"
        assert scan(binary, CONFIG, repo, base / "range-clean.json", f"{base_sha}..{clean_sha}") == set(), "PR range included base history"
        write(repo, "added.md", token)
        git("add", ".")
        git("commit", "-qm", "synthetic PR finding")
        head = git("rev-parse", "HEAD")
        assert scan(binary, CONFIG, repo, base / "range-added.json", f"{clean_sha}..{head}") == {("added.md", "github-pat")}, "PR addition missed"
        git("checkout", "-qb", "other-ref", clean_sha)
        write(repo, "other.md", token)
        git("add", ".")
        git("commit", "-qm", "synthetic other-ref finding")
        git("checkout", "--detach", "-q", head)
        assert ("other.md", "github-pat") in scan(binary, CONFIG, repo, base / "all-refs.json", "--all"), "non-current ref missed"
    print(f"PASS: {count} exact fixtures and near misses; formerly excluded paths; UUID credentials; directory/history/PR/all-ref contracts")


if __name__ == "__main__":
    main()
