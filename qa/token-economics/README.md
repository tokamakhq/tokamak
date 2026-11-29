# Grounded-summary pilot

Run `python -X utf8 qa/token-economics/pilot.py` from the repository root for the dry-run
protocol. Run `python -X utf8 -m unittest discover -s qa/token-economics` for local harness tests.

Before spending on inference, declare an experiment at `/settings/economics` using
`summary-baseline-v1` and `summary-candidate-v1`, a known cost basis and a latency SLO.
Both run definitions use `grounded-summary-json-v1`. Keep a signed-off protocol recording
the model, prompt intervention, case revision, randomization, tolerance and SLO. This
fixture harness uses alternating order to reduce ordering bias; it does not establish
independent real-world sampling. Extend its synthetic documents with representative,
reviewed cases before making a product claim. Freeze the holdout before development.

Set `TOKAMAK_PILOT_ORIGIN` to your test HTTPS origin and `TOKAMAK_PILOT_API_KEY` to a
bound reporting/inference key. Then run:

```sh
python -X utf8 qa/token-economics/pilot.py --run --model MODEL --split dev --output pilot-dev.json
python -X utf8 qa/token-economics/pilot.py --run --model MODEL --split holdout --output pilot-holdout.json
```

The harness sends real requests only with `--run`. It records run/outcome IDs, rubric
results and latency, never credentials or provider response bodies. HTTP success is
not rubric acceptance. An independent verifier must review the recorded rubric results
and call the outcome verification endpoint with the current revision. Transport failures
remain recorded as failed runs; keep every attempt in the cohort cost numerator.

The two arms intentionally start with the same prompt and model: an A/A control must
not manufacture a savings claim. Introduce a predeclared candidate change before an A/B
pilot. The small template dataset is not sufficient to establish a 2-point non-inferiority
bound; the server refuses promotion without enough evidence. No live pilot or savings
measurement is claimed by these local fixtures.
