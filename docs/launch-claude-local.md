# Launch Claude Code against your local Tokamak stack

`tokamak launch claude` starts Claude Code with its API traffic routed through your own gateway, so every request is
priced and metered by your stack and shows up in its Analytics. This page is the verified, minimal procedure for a
self-hosted stack built from this repository (`make tokamak-start`, `make tokamak-onboard`).

> **Verified 2026-11-29** on Linux with a stack on gateway port 48080, Claude Code **2.1.332** and a `tokamak` CLI built
> from this branch (`cargo build --release`, reports `2.6.0 (dev build)`), one-shot prompts only. Section
> [What was and was not verified](#what-was-and-was-not-verified) lists the limits.

## Prerequisites

| You need | Check |
|---|---|
| A running stack with a **real** provider and a priced model | `make tokamak-doctor` is green; `curl -s -H "Authorization: Bearer $TOKAMAK_API_KEY" "$TOKAMAK_BASE_URL/v1/models"` lists the model ([onboarding](onboarding.md)) |
| Claude Code installed and on `PATH` | `claude --version` |
| The `tokamak` CLI | built from `tokamak-cli/` (`cargo build --release --locked --manifest-path tokamak-cli/Cargo.toml`, binary in `tokamak-cli/target/release/tokamak`) or installed from a release |
| The endpoint and key onboarding saved | `.tokamak-onboard/credentials.env` holds `TOKAMAK_BASE_URL` (the **gateway** origin, not the web app) and `TOKAMAK_API_KEY` |

The bundled `demo` preset answers with a fixed synthetic reply. It is enough for a one-line smoke test (see
[the demo model](#the-demo-model)) but it is not a model: use `--preset openai|anthropic|compatible` for real work.

## 1. Load the endpoint and key

From the repository root:

```bash
set -a; . .tokamak-onboard/credentials.env; set +a
tokamak status
```

`TOKAMAK_BASE_URL` plus `TOKAMAK_API_KEY` is the whole login. When both are set the CLI ignores its config file, so no
`tokamak auth` is needed. `tokamak status` (from this branch) reports `Config: environment` and probes the gateway.

![tokamak status with the environment pair](assets/launch-claude/01-env-pair-status.png)

`Latest: (unknown)` and `Note: HTTP 404` are expected at the reviewed revision: the version check asked `http://localhost:3001/cli/manifest.json`,
a port your stack does not serve (the CLI now reads its release source instead, see `TOKAMAK_RELEASES_URL`). Older releases (verified with `v0.1.99`) ignore the environment pair in `status` and
print `none stored`; `tokamak usage` and `launch` read it in every release tried.

## 2. Choose a model

A non-interactive launch needs `--model` with an id from your catalog:

```bash
curl -s -H "Authorization: Bearer $TOKAMAK_API_KEY" "$TOKAMAK_BASE_URL/v1/models" | jq -r '.data[].id'
tokamak launch claude --model <id> --no-pin-claude --check      # offline: prints the plan, calls nothing
```

![model catalog and the offline launch check](assets/launch-claude/04-models-and-check.png)

How the model is mapped:

- `--model <id>` becomes the session model; Claude Code sends that exact id to `POST /v1/messages`. The id must be one
  the gateway serves and that has a price. An unknown id launches, then fails with `404 Model not found` on the first
  request.
- With one `--model`, a one-shot run produced exactly one `/v1/messages` request: no separate small-model call went to
  another id.
- Claude Code builds `/model` from `GET /v1/models` rather than its built-in list. It prints
  `Claude Code doesn't recognize the model ...` for ids that are not Anthropic ones (for example the demo model); that
  is a warning about its context-window guess, not a failure.
- The context window comes from the catalog when it has one (`Context: 1000000 tokens (cache)`); otherwise
  Claude Code assumes its own default.

For the official DeepSeek provider, configure `https://api.deepseek.com/v1` as its endpoint.
Tokamak sends Claude Code Messages requests to `https://api.deepseek.com/anthropic/v1/messages`
and keeps OpenAI-format requests on the configured endpoint.

## 3. Launch

```bash
tokamak launch claude --model anthropic/claude-sonnet-5-51m --no-pin-claude \
  -- -p "Reply with the single word: ok" --max-turns 1
```

Everything after `--` belongs to Claude Code. Expected output ends with the model's reply:

![tokamak launch claude](assets/launch-claude/02-launch-claude.png)

Drop `-- -p ... --max-turns 1` for an interactive session. Flags that matter on a self-hosted stack:

| Flag or variable | Why |
|---|---|
| `--no-pin-claude` (or `TOKAMAK_SKIP_CLAUDE_PIN=1`) | By default the launcher reconciles the global Claude Code install to the version pinned in `tokamak-cli/src/version.rs` (2.1.321 at this commit), reinstalling it when yours differs. This flag keeps the version you have. |
| `--no-install-skills` | The launch otherwise writes a `tokamak-cli` skill under `~/.claude/skills/`. |
| `TOKAMAK_DISABLE_AUTO_UPDATE=1` | Skips the pre-launch self-update check (6 hour cooldown). See [what leaves your machine](#what-leaves-your-machine). |

## 4. See the request metered

The gateway answers `/v1/messages`, the request is priced from your catalog, and it lands in usage:

```bash
tokamak usage
curl -s -H "Authorization: Bearer $TOKAMAK_API_KEY" "$TOKAMAK_BASE_URL/v1/usage/me" | jq .total_usage
```

![tokamak usage and /v1/usage/me](assets/launch-claude/03-tokamak-usage.png)

One launch, measured before and after (`/v1/usage/me`, model `anthropic/claude-sonnet-5-51m`, local rates
$0.02 in / $0.10 out per 1M tokens):

| | Before | After | Change |
|---|---|---|---|
| Requests (model) | 32 | 33 | +1 |
| Billable prompt tokens | 4664 | 4666 | +2 |
| Completion tokens | 241 | 245 | +4 |
| Total tokens, all models | 53,415 | 70,284 | +16,869 |
| Cost, all models | $0.19940138 | $0.19940182 | +$0.00000044 |

A one-word reply is about 16.9k tokens because Claude Code sends its system prompt and tool definitions each time; almost
all of that is cache write/read, which is why billable prompt tokens barely move. With a real provider those tokens are
billed at that provider's prices. Usage is ingested asynchronously: reading `/v1/usage/me` in the same second as the
reply can still show the old totals; wait a few seconds.

In the web app, open **Analytics**, set the range to 24 hours and choose the **Requests** tab. Each launch is one row
with model, provider, tokens, usage cost and time to first token:

![Analytics requests](assets/launch-claude/05-web-analytics-requests.png)

The Overview tab charts the same requests:

![Analytics overview](assets/launch-claude/06-web-analytics-overview.png)

## What leaves your machine

All inference went to the gateway only. Two other things can call out, and both are on by default:

| Caller | What it does | Switch it off |
|---|---|---|
| Claude Code | Startup traffic to `api.anthropic.com` (telemetry, feature flags, release notes). It carries no Tokamak key and no inference. Observed: one run connected to `160.79.104.10:443` with the default settings. | `export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` before launching. With it, a run connected only to loopback. With saved credentials, `tokamak config set claude_disable_nonessential_traffic true` does the same. |
| `tokamak` | Pre-launch self-update check against the release manifest. It asks the release source (the latest GitHub Release of `tokamakhq/tokamak`, or `TOKAMAK_RELEASES_URL`) whatever the gateway is, and a newer published release would be downloaded and installed. | `export TOKAMAK_DISABLE_AUTO_UPDATE=1` |

The launch with no route to the release source or Anthropic was not tested (see the end of this page); the launcher's update and
manifest calls have short deadlines and failures are non-fatal by design.

## Saved credentials instead of the environment pair

`tokamak auth` stores a key in `~/.tokamak/config.json` and unlocks `tokamak config set ...`. It mints a new key on the
stack, so use it only if you want that.

```bash
tokamak auth --api-url http://localhost:8080            # browser approval; the default gateway port
echo "$ACCESS_TOKEN" | tokamak auth-token --api-url http://localhost:8180 --org "Acme Local" --stdin   # no browser
```

The CLI treats any loopback base as a local stack: a four-digit `8xxx` port is the gateway, anything else (such as
48080) is replaced by `http://localhost:8080` with the web app at `3001`. Use the environment pair for any other port.
`auth-token` was verified with the gateway on 8180 (a plain TCP forward to the stack), reading a token from stdin; it
asks for `--org` when your user belongs to more than one organization. `tokamak auth logout` revokes the key.

## Try it without changing your own configuration

Run everything under a throwaway home. Claude Code needs no login: the launcher supplies the base URL and the key, and
the session never reads your real `~/.claude` or `~/.tokamak`.

```bash
H=$(mktemp -d); chmod 700 "$H"
export HOME=$H XDG_CONFIG_HOME=$H/.config XDG_CACHE_HOME=$H/.cache
unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_BASE_URL CLAUDE_CODE_OAUTH_TOKEN
set -a; . /path/to/repo/.tokamak-onboard/credentials.env; set +a
export TOKAMAK_DISABLE_AUTO_UPDATE=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
tokamak launch claude --model <id> --no-pin-claude -- -p "Reply with the single word: ok" --max-turns 1
```

Keep `--no-pin-claude` here: the pin reconcile reinstalls the global Claude Code, and a throwaway home does not protect
that install.

## Undo and clean up

- Environment pair: close the shell. Nothing was written outside the launch's own files.
- Throwaway home: `rm -rf "$H"`.
- Saved credentials: `tokamak auth logout`, then remove `~/.tokamak` if you want a clean slate.
- Skill: the launch installs `~/.claude/skills/tokamak-cli`; delete it, or pass `--no-install-skills`.
- Keys: revoke the onboarding key in the web app (API keys) or rerun `make tokamak-onboard ARGS="--reset-key"`.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `Select a Tokamak catalog model: tokamak launch claude --model <catalog-id>` | non-interactive launch without `--model` | pass `--model <id>` from `/v1/models` |
| `Tokamak API not reachable at ... skipping API key check`, then the launch hangs | wrong `TOKAMAK_BASE_URL` (web port, typo, stack down); the preflight only warns | use the gateway origin; `curl "$TOKAMAK_BASE_URL/healthz"` |
| `Tokamak rejected the saved API key`, then Claude Code retries 401s for a minute or more | bad, revoked or other-stack key | reload `.tokamak-onboard/credentials.env`; `make tokamak-doctor` checks it |
| `Model not found: <id>` (404 from `/v1/messages`) | `--model` is not in the catalog (the launcher only warns `not in the model catalog`) | pick an id from `/v1/models` |
| Usage and Analytics show nothing right after the run | ingestion is asynchronous | wait a few seconds and refresh |
| `tokamak status` says `none stored` | an older CLI reads only the config file | use `tokamak usage`, or build the CLI from this branch |
| `Latest: (unknown)` / `HTTP 404` in `status` | the version check targets `localhost:3001` | harmless; ignore |
| `tokamak auth --api-url http://localhost:<port>` talks to the wrong stack | non-`8xxx` loopback ports map to 8080 / 3001 | use the environment pair, or a four-digit `8xxx` gateway port |
| Claude Code version changes after a launch | the version pin was enforced | add `--no-pin-claude` |
| `Claude Code doesn't recognize the model ...` | the id is not an Anthropic one | informational |
| Claude Code connects to `api.anthropic.com` | its nonessential startup traffic | `export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` |

## The demo model

Launching with the stack's `usagestub` model (`--model openai/usagestub-mini` here, the same stub the demo preset uses)
returned HTTP 200 and the stub's fixed text (`OK`) for one `-p` prompt, metered at the stub's rate, with the request
staying inside the stack. It cannot reason, edit files or call tools, so an
interactive session is not meaningful. Register a real provider ([onboarding](onboarding.md#presets)) for real use.

## What was and was not verified

Verified, one run each unless noted:

- `tokamak launch claude --model <id> --no-pin-claude -- -p ... --max-turns 1` with the environment pair, against a stack
  whose provider forwards to a real Sonnet-class upstream: six launches (default settings, with the opt-outs above,
  and a variant with unreachable proxy variables). Each returned `ok`, each sent exactly one `/v1/messages`, and each
  was metered; 6 upstream model requests in all.
- The saved-credentials path (`auth-token` on an `8xxx` gateway port, then `launch`), and the
  `claude_disable_nonessential_traffic` opt-in.
- Network capture (`strace -e connect`) of five runs: inference and all Tokamak calls went to the gateway; the only other
  destination was Claude Code's `api.anthropic.com` startup traffic when the opt-out was not set, and the release host
  (self-update manifest, with a pre-fix CLI) when auto-update was enabled. With the opt-out and the fix, loopback only.
- The release `v0.1.99` binary: `status` (ignores the environment pair), `usage` and `--check`. Its full launch was not run.

Not verified: launching with no route to the release source or Anthropic (blocked network), an interactive Claude Code session, multi-turn tool use, `/model` picker contents, `--native`,
`tokamak auth` browser approval, `auth-token` on the default port, Codex, OpenCode, Pi and the other agents, macOS and
Windows, other Claude Code versions.
