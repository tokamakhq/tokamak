# Local performance manifest and comparator

These tools are the approved P1 measurement/comparator slice. They are offline
wrappers around already-collected **local usage-stub** samples; they do not start
a workload, call HTTP, connect to Postgres, read `.env`/secret files, invoke a
provider, or execute a command supplied in JSON.

## Safety contract

- Only `execution.mode=local_stub`, `execution.upstream=usagestub` and literal
  loopback `http://` endpoints with explicit ports are accepted. Deployed,
  public, DNS, TLS, credential-bearing, query-bearing and arbitrary-path URLs
  are rejected.
- The process refuses inherited nonempty provider, credential, proxy and secret
  environment settings. Keep credentials out of the shell as well as artifacts.
- A complete manifest records the source commit/branch and SHA-256 content
  hashes for every tracked working file (including HEAD/index/working dirty
  state) and every nonignored untracked file. It records hashes only, never
  source contents. Sensitive paths, customer records, restored SQL and database
  dumps are rejected. Stop writers before capture; the inventory is taken twice
  and must be identical.
- Workload metadata is explicit and compared as a whole: fixture profile/counts,
  UTC window, scope, planner/settings, cache/reset, feature flags, resources,
  runtime/build, sample plan/warmups/order and complete cohort/timing metadata.
  Missing or incompatible fields fail closed. Baseline and candidate source
  identities may differ intentionally and are reported, not treated as a
  workload mismatch.
- `null` means unobserved. It is never converted to zero, dropped from counts,
  or treated as a successful sample. Explicit zero usage/latency remains zero.

## Commands

From the repository root, with a clean process environment suitable for a
loopback-only stub (the commands below use dummy data only):

```sh
RUN_DIR=todos/plans/performance/517/example-run
python3 scripts/performance/manifest.py validate "$RUN_DIR/before.manifest.json"
python3 scripts/performance/compare.py "$RUN_DIR/before.manifest.json" "$RUN_DIR/after.manifest.json"
python3 scripts/performance/calibration.py "$RUN_DIR/before.manifest.json" --output "$RUN_DIR/thresholds.json"
python3 scripts/performance/compare.py "$RUN_DIR/before.manifest.json" "$RUN_DIR/after.manifest.json" --thresholds "$RUN_DIR/thresholds.json"
```

`example.manifest.json` is intentionally not committed: manifests are evidence
and should be written to an ignored run directory. To create one from an
already-collected local measurement input (not a command or workload spec):

```sh
python3 scripts/performance/manifest.py create \
  --repo . --input measurement-input.json \
  --run-group-id dummy-local-run \
  --output todos/plans/performance/517/example.manifest.json
```

The output path must not already exist. The input schema is intentionally strict;
see `manifest.py` and the offline tests for the exact fields. Use synthetic or
sanitized-local fixtures only; never put credentials, customer data, raw SQL or
restored dumps in an input or manifest.

## Interpretation

The comparator emits diagnostic per-run medians separately from stable p95/p99.
A stable-tail observation requires, per cohort, at least 10,000 observed samples
in each of 3 independently identified runs, no unobserved samples, the expected
outcome for every sample, and no forced planner diagnostic. Warmups are declared
and excluded from samples. Fewer samples remain useful diagnostic evidence but
return qualification `diagnostic_only` and exit code 2; no regression gate is
silently inferred.

A calibrated gate is optional and has no defaults. `calibration.py` derives a
workload-bound empirical noise floor from three or more independent repeated
baseline runs with at least 10,000 samples per cohort/run. The comparator then
requires both absolute and relative deterioration to exceed the recorded floor
for the selected median, p95 and p99 metric. This is a calibrated local noise
comparison, not a product SLO, capacity claim, statistical-significance claim,
or deployment verification. Source changes are reported; calibration is bound
to the baseline source identity.

Exit codes from `compare.py` are `0` for a qualified comparison within the
recorded floor, `1` for a qualified regression, and `2` for diagnostic-only,
insufficient, incompatible or invalid evidence. Without thresholds, even a
stable-tail observation is deliberately not gated.

## Native usage stub

`tokamak-services/tests/cmd/usagestub` is a deterministic, credential-free
upstream. It preserves the existing Chat Completions model/usage/error/SSE
behavior and adds native local-only cases:

- `/v1/messages` and `/v1/responses`, JSON and their native named SSE events;
- `/v1/images/generations` and `/v1/images/edits`, JSON plus bounded multipart
  edits with synthetic base64 data;
- exact configured synthetic input/output/cache/creation/reasoning/image counts;
- `usagestub-delay`, `usagestub-idle`, `usagestub-terminate`,
  `usagestub-error` and `usagestub-zero` deterministic cases;
- request cancellation, bounded body/headers/timeouts and no credential loading.

The stub does not invent a Chat `[DONE]` marker for native dialects, does not
manufacture final usage after a terminated stream, and emits explicit zero
usage rather than omitting it. Image streaming and Responses persistence are
outside this minimal slice and fail explicitly rather than pretending to be
native behavior. The default process binds loopback; the existing isolated dev
container may pass `-addr :9876`.

Run the offline checks serially from the repository root:

```sh
python3 -m unittest discover -s scripts/performance -p 'test_*.py' -v
GOWORK=off GOMAXPROCS=2 GOFLAGS=-p=1 go -C tokamak-services/tests test -count=1 ./cmd/usagestub
GOWORK=off GOMAXPROCS=2 GOFLAGS=-p=1 go -C tokamak-services/tests build -o /tmp/tokamak-usagestub ./cmd/usagestub
```

These unit checks do not establish a paid inference/settlement execution, HTTP
latency, browser performance or deployed scrape coverage. A real comparison
requires collected evidence and compatible metadata; the dummy input is not
measurement evidence.
