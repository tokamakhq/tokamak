# Quick Start

Get the Tokamak API router running locally with Docker.

## Prerequisites

- Docker & Docker Compose
- Git
- 8 GB RAM minimum

## Setup

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak
make tokamak-quickstart
```

`tokamak-quickstart` runs `tokamak-setup` (creates `tokamak-services/.env` from `config/env.dev.example` and scaffolds `backups/` and `logs/`) followed by `tokamak-up`.

**On a fresh database, use `up-dev` instead** — it brings up infrastructure first, waits for core's `AUTO_MIGRATE` to create the schema, seeds the local dev service token so provider bootstrap can store keys, then starts the rest:

```bash
make tokamak-setup
make tokamak-up-dev
```

Every target above is a thin delegator from the repo-root `Makefile`. The underlying lifecycle targets live in `infra/docker/tokamak/Makefile`.

## Verify

```bash
make tokamak-health
```

## Services

| Service | URL / address | Published to the host? |
|---------|---------------|------------------------|
| Web UI | http://localhost:3001 | ✅ |
| Documentation | http://localhost:3000 | ✅ |
| **API gateway** (the only public listener) | http://localhost:8080 | ✅ |
| API docs (Swagger) | http://localhost:8080/swagger/ | ✅ |
| Gateway metrics | http://localhost:9092/metrics | ✅ |
| PostgreSQL | `localhost:5432` | ✅ |
| Redis | `localhost:6379` | ✅ |
| tokamak-core | `tokamak-core:8090`, metrics `:9091` | ❌ compose network only |
| tokamak-auth | `tokamak-auth:8092`, metrics `:9093` | ❌ compose network only |
| tokamak-billing | `tokamak-billing:8093`, metrics `:9094` | ❌ compose network only |

Core, auth and billing are deliberately unreachable from the host. Everything a client needs goes through the gateway on 8080.

Observability (Prometheus, Grafana, Jaeger, Pyroscope, OTel collector) starts separately:

```bash
make tokamak-monitoring
```

## First API Call

1. Get an API key from the web UI at http://localhost:3001 (account menu at the foot of the sidebar → **API keys**).

2. List the models your deployment exposes:

```bash
export TOKAMAK_API_KEY="sk_live_..."

curl -H "X-API-Key: $TOKAMAK_API_KEY" http://localhost:8080/v1/models
```

3. Make a chat completion request (OpenAI dialect):

```bash
curl -X POST http://localhost:8080/v1/chat/completions \
  -H "X-API-Key: $TOKAMAK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-3-5-sonnet",
    "messages": [{"role": "user", "content": "Hello!"}],
    "stream": true
  }'
```

`Authorization: Bearer sk_live_...` works everywhere `X-API-Key` does.

## Other Dialects

Anthropic Messages:

```bash
curl -X POST http://localhost:8080/v1/messages \
  -H "X-API-Key: $TOKAMAK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-3-5-sonnet",
    "max_tokens": 256,
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

OpenAI Responses:

```bash
curl -X POST http://localhost:8080/v1/responses \
  -H "X-API-Key: $TOKAMAK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "claude-3-5-sonnet", "input": "Hello!"}'
```

If the model asks for a tool, `/v1/responses` returns a `function_call` item **to you** — run the tool yourself and send the result back as a `function_call_output` item with `previous_response_id`. There is no server-side tool loop.

## Point a Coding Agent At It

```bash
tokamak auth login
tokamak launch claude      # or: codex | opencode | pi
```

`tokamak launch` configures the agent to use the gateway as its model endpoint. See `tokamak-cli/docs/launch-command.md`.

## Development

```bash
make -C tokamak-services build        # gateway + core + auth + billing
make -C tokamak-services test         # short unit tests, all modules
make -C tokamak-services lint         # go vet + Go lints + 5 shell lints
make -C tokamak-services fmt

make -C tokamak-services test-e2e-auth        # tests/e2e/auth
make -C tokamak-services test-e2e-delegation  # tests/e2e/delegation
make -C tokamak-services test-e2e-all         # auth + delegation + boundary + usage

cd tokamak-web && npx tsc -b          # TypeScript check
```

The e2e suites hit the gateway (`TEST_GATEWAY_URL`) and skip gracefully when the env knobs they need are unset.

### Useful lifecycle commands

```bash
make tokamak-logs                        # tail all container logs
make tokamak-reload                      # rebuild images and recreate containers
make tokamak-reload-api                  # rebuild just the services
make tokamak-stop                        # stop, keep containers
make tokamak-down                        # stop and remove containers, keep volumes
make tokamak-down-clean                  # stop and remove containers AND volumes

make -C infra/docker/tokamak db-console  # psql into the database
make -C infra/docker/tokamak db-reset    # drop and recreate
make -C infra/docker/tokamak db-backup   # dump
```

## Next Steps

- [architecture/overview.md](./architecture/overview.md) — how the four services fit together
- [reference/api.md](./reference/api.md) — the full HTTP surface
- [reference/env.md](./reference/env.md) — every environment variable
- [reference/models.md](./reference/models.md) — adding providers and models
- [../AGENTS.md](../AGENTS.md) — the rules for changing any of it
