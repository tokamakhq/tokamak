# Pinned secret-scanner rules

`gitleaks-default.toml` contains the complete default rules and default value
allowlists from [gitleaks v8.30.1](https://github.com/gitleaks/gitleaks/blob/v8.30.1/config/gitleaks.toml),
under the accompanying [MIT license](GITLEAKS_LICENSE). The **only semantic** edit
is removal of the global path regex `gitleaks\.toml`, which otherwise hides every
config-like filename (including `.gitleaks.toml` and `unsafe.gitleaks.toml`).
The final upstream blank line is normalized for `git diff --check`; all other
default rules and exclusions are unchanged. In particular, binary,
dependency and lockfile exclusions still exist; a clean scan is not proof that
all bytes of every repository file were inspected.

- Upstream SHA-256: `e163e53b9e7e8a8511e77271e2b323ed057759542a6d988258afe3a1fa329caf`
- Edited SHA-256: `dc9b08b900e51a523f49888fad0805f402f521f696294e07e0ccb0842c360aad`

The [repository configuration](../../.gitleaks.toml) extends this file instead of
`useDefault = true`: gitleaks appends the built-in global allowlists when extending
defaults, so an empty local path list cannot remove that implicit filename hole.
Run scanner commands from the repository root; extension paths resolve from the
working directory. This scanner copy is independent of the unmodified default
rules embedded by the backend guardrail engine; do not change guardrail behavior
as part of a CI-scanner upgrade.

## Contract and maintenance

```sh
python3 scripts/test-gitleaks-contract.py --gitleaks /path/to/gitleaks
/path/to/gitleaks dir . --config .gitleaks.toml --redact
/path/to/gitleaks git . --config .gitleaks.toml --log-opts '--all' --redact
```

The contract requires Python 3.11+ and exactly gitleaks 8.30.1, checks both hashes,
and verifies each local exception as an exact literal and with a detecting
near miss. It also checks formerly excluded paths in both relative-directory
and Git modes, UUID-shaped credentials beside known identifier fixtures,
deleted historical findings, PR-range boundaries and non-current refs. Synthetic canaries are assembled at runtime and findings stay
in temporary directories; tests print only counts or failing path/rule metadata.
Use `TMPDIR` to choose a local test-artifact directory when needed.

Local exceptions are rule-scoped, anchored exact values. The sole line-target
exception permits only the exact upstream Bedrock detector-definition line;
that default rule matches its own literal prefix. A credential assignment with
the same prefix, even beside that definition line, must still be detected.
Exceptions do not suppress complete files or arbitrary UUIDs. The UUID entries are reviewed
error codes and deterministic usage-dimension IDs, including retired files still
in history. A new UUID-shaped credential therefore remains detectable. Exact
known fixture bytes remain allowlisted wherever copied: never reuse a fixture
value as an actual credential. Some default rules extract a fixed-length prefix
(e.g. the GitLab PAT rule extracts 20 characters); exactness is bounded by that
upstream detector's extracted secret, not a promise to inspect arbitrary suffixes.

When updating the scanner, review the upstream archive checksum, default rules,
license and exclusions together; update the workflow and contract version/hashes,
and re-review every newly exposed finding locally. Never add a finding to the
allowlist merely because CI failed. Keep scans redacted and do not upload raw
reports. The PR event runs the working-tree scan and base..head history range;
main, schedule and manual events scan all refs fetched by full-depth checkout.
No workflow execution or deployment is implied by local source validation.
