# Configuration files

Runtime configuration is environment variables named `TOKAMAK_<SERVICE>_<SETTING>`; the contract, the generated catalog and the validation commands are in [docs/reference/configuration-contract.md](../docs/reference/configuration-contract.md) and [docs/reference/generated-environment.md](../docs/reference/generated-environment.md).

## Quick start

```bash
make setup        # from tokamak-services/: copies config/env.dev.example to .env
                  # and generates the local billing/provider secrets it needs
```

From the repository root, `make tokamak-setup` does the same and `make tokamak-up-dev` brings the stack up.

## What is in this directory

| Path | Purpose |
|---|---|
| `env.dev.example` | Local development template; `make setup` copies it to `.env` (gitignored). Uses throwaway fixtures such as `POSTGRES_PASSWORD=jan_password`, never for a shared deployment. |
| `env.prod.example` | Production template; replace every placeholder with a managed secret. |
| `secrets.env.example` | Every secret a deployment needs, documented. |
| `generated/*.env.example` | Per-service example environments, generated from the service config readers. |
| `schema/` | JSON schemas for the legacy structured configuration. |
| `defaults.yaml` | Legacy structured defaults; not the source of runtime values. |
| `policy.json` | Reviewed configuration exceptions for the catalog check. |
| `retired-keys.json` | Retired override keys that startup deletes from stored settings. |
| `claude-native-prices.json` | Verified Claude list prices used by native model discovery ([claude-native-models](../docs/reference/claude-native-models.md)). |

Per-service examples also live beside each service: `services/<service>/.env.example`. The shared `.env.shared.example` holds only Compose interpolation inputs; do not inject it into a service wholesale.

## Rules

- Never commit `.env` or any real secret. Add new variables to the dev example with a documented way to obtain them.
- Add a new core setting through the service config reader, then regenerate the catalog: `python3 scripts/configuration/catalog.py` from the repository root (CI checks for drift, and boot refuses unknown `TOKAMAK_CORE_*` names). Add a pass-through in `infra/docker/tokamak/services-core.yml` and update [docs/reference/env.md](../docs/reference/env.md).
- Shell environment variables override `.env`; clear stale `POSTGRES_*` / `DB_*` variables when a service cannot connect.
- Secrets that must stay stable across restarts (`APIKEY_SECRET`, `MODEL_PROVIDER_SECRET`, `AUTHZ_DELEGATION_PRIVATE_KEY`): rotating them invalidates API keys, stored provider credentials or gateway-signed tokens. See [docs/deployment.md](../docs/deployment.md).
