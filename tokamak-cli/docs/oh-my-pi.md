# Oh My Pi through Tokamak

Plan: merge a Tokamak provider into Oh My Pi's model registry, select it for
primary and background model roles, and preserve the existing agent home.

Install [Oh My Pi](https://omp.sh) and put its `omp` executable on PATH.
Run `tokamak launch oh-my-pi --model <catalog-id>`. Native arguments after `--`
remain available, including resume, RPC, thinking and `--profile`.

The launcher follows the current [models contract](https://github.com/can1357/oh-my-pi/blob/main/docs/models.md):
`models.yml`, then `models.yaml`, then the legacy `models.json`, in the active
agent directory. `OMP_PROFILE`/`PI_PROFILE`, `OMP_CONFIG_DIR`/`PI_CONFIG_DIR`, and
the default profile's `OMP_CODING_AGENT_DIR`/`PI_CODING_AGENT_DIR` are respected.
These are Oh My Pi's native legacy aliases. If a shell shares `PI_*` settings
with the separate Pi client, set the corresponding `OMP_*` variables explicitly
to select independent Oh My Pi paths; the canonical names take precedence.
Config directory names are relative to the user home, as required by the client;
absolute config-root values and parent-directory traversal are rejected. Use an absolute coding-agent directory
for the default profile instead. The launcher reads directory variables from active agent/profile and home
`.env` files, then pins the resolved values for the child. Directory variables
in a working-directory `.env` require a corresponding explicitly exported
`OMP_*` or `PI_*` variable; project files cannot silently redirect registry writes. Export directory variables explicitly when using
Bun-specific mode/local dotenv files. Unresolved directory-variable interpolation
in parsed dotenv files is rejected; export concrete paths before launching.

Provider `tokamak` uses authenticated Responses at the configured server's `/v1`.
The API key is the bare environment-variable name `TOKAMAK_API_KEY`, which the
client resolves from the child environment before treating it as a literal. Existing unrelated providers and model
metadata are retained. The selected model's API is pinned to Responses, and stale
routing/header overrides are cleared from its entry and the provider overrides.
A temporary settings overlay selects the Tokamak model for
all model roles, including background titles, planning and compaction helpers;
plugins, permissions and sessions remain in their original home. Native `--config`
files accumulate before the final Tokamak overlay; the client's last-value model
flags are injected before an end-of-options marker. Explicit plugin/provider or
remote-compaction configuration can still have independent routing behavior. No provider
search plugin or vendor-specific discovery endpoint is installed.

The same overlay turns off omp's startup update check (`startup.checkUpdate:
false`) and lists providers in `disabledProviders` so a Tokamak session does not
probe or list them at every start: the local servers omp probes without a key
(Ollama on `:11434`, llama.cpp on `127.0.0.1:8080`, which is also the local
Tokamak gateway's port, and LM Studio on `:1234`), the keyless discovery
endpoints (charm-hyper, commandcode, kilo, venice, zenmux, the two Alibaba plans
and Qwen Portal), and `anthropic`, `opencode-go` and `opencode-zen`. This hides
those providers, the built-in Anthropic provider included, in Tokamak-launched
sessions only; the user's own settings file is not touched. omp replaces an
array from a lower settings layer, so the `disabledProviders` list omp would
otherwise use is carried into the overlay first: the project's (`.omp/config.yml`
over `.omp/settings.json` in the working directory) when it sets one, else the
user's global one. A provider the user configured in the model registry stays
enabled. The list is a denylist checked against omp
18.1.21; recheck it when omp adds providers.

Traced locally with omp 18.1.21 against a mock server, one `omp -p` start on a
fresh home went from connections to `:11434`, `:1234`, `127.0.0.1:8080` and
seven third-party discovery hosts to none of those. One request to
`catalog.stencil.so` remains on every start, cold or warm: every provider on
omp's shared models.dev layer (27 built-in plus 6 catalog-only providers at
18.1.21) revalidates that catalog without a key, so removing it would mean
hiding nearly every built-in provider. That trade-off is not made here.

The first original registry is retained beside the file with `.tokamak-backup`
appended. Restore it with Oh My Pi closed. Invalid YAML/schema containers are
rejected before writes. The temporary overlay is removed after normal process exit; forced termination
can leave the private directory behind. Legacy JSON is parsed and written strictly
as JSON; the client may subsequently migrate it to YAML.

**Long prompt-cache retention (opt-in, off by default).** Set
`"omp_cache_retention_long": true` in `~/.tokamak/config.json` and the launch
sets `PI_CACHE_RETENTION=long` for the child and
`compat.supportsLongPromptCacheRetention: true` on the selected Tokamak model
entry. Both are needed: omp 18.1.21 sends `prompt_cache_retention: "24h"` on a
Responses request only when that compat flag is set, which it detects on its
own for `api.openai.com` and no other host, so the environment variable alone
changes nothing on the wire for the Tokamak provider. Opting out removes the
flag from the selected entry again and leaves its other `compat` keys alone.
Use it only with models whose upstream accepts `prompt_cache_retention`, and
check how that upstream prices retained caches first. `tokamak config show`
reports it. A fresh-credential `tokamak auth` rebuilds the config and turns the
opt-in off again.

The Tokamak server meters inference; the OTLP log export described below is
supplemental activity. Tools, reasoning, images and upstream-hosted features depend on model
support. Local tests cover YAML precedence, preservation, role selection,
credential indirection and invalid configuration; live inference remains untested.

With a telemetry identity, the launcher points omp's OTLP log exporter at the
user's telemetry endpoint over `http/protobuf` and sets
`OTEL_EXPORTER_OTLP_COMPRESSION=gzip`, clearing any inherited
`OTEL_EXPORTER_OTLP_LOGS_COMPRESSION` that would override it; the server's OTLP
ingest accepts `Content-Encoding: gzip`. A local omp 18.1.21 run against a mock
sent its `/v1/logs` export with `Content-Encoding: gzip` with the variable and
without the header otherwise.

Selected model-level routing overrides are cleared so stale base URLs or keys
cannot bypass Tokamak. Context windows and other model tuning remain intact.
