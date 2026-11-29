"""Grounded-summary pilot. No SDK/harness response caching; no paid calls without --run."""
import argparse, json, os, time, urllib.request, uuid
from pathlib import Path

def cases():
    # Separate immutable development and holdout case IDs; use --split holdout once.
    return [{"id": f"summary-v1-{i:02d}", "split": "dev" if i < 40 else "holdout",
             "document": f"Record {i}. The shipment contains {i+3} blue crates. It arrives on day {i%28+1}. Red crates are not included.",
             "expected": {"crates": i+3, "day": i%28+1, "color": "blue"}} for i in range(50)]

def accepted(text, expected):
    try: return json.loads(text) == expected
    except (ValueError, TypeError): return False

def post(origin, token, path, body, run_id=None):
    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
    if run_id: headers["X-Tokamak-Run-Id"] = run_id
    request = urllib.request.Request(origin.rstrip("/") + path, json.dumps(body).encode(), headers, method="POST")
    # Do not follow redirects with a credential.
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *args, **kwargs): return None
    with urllib.request.build_opener(NoRedirect).open(request, timeout=120) as response:
        return json.load(response)

def run_case(origin, token, model, workload, case, cohort):
    external = f"pilot:{cohort}:{case['id']}:{uuid.uuid4()}"
    run = post(origin, token, "/v1/workload-runs", {"external_id":external,"workload":workload,"acceptance":"grounded-summary-json-v1"})
    start = time.monotonic(); passed = False; state = "failed"; error = None
    try:
        result = post(origin, token, "/v1/chat/completions", {"model":model,"messages":[{"role":"user","content":"From this record return ONLY a JSON object with crates (integer), day (integer), color (string). No additional keys. Record: " + case["document"]}],"temperature":0}, run["id"])
        passed = accepted(result["choices"][0]["message"]["content"], case["expected"])
        state = "completed"
    except Exception as exc:
        # Never include raw responses, credentials, or provider bodies in artifacts.
        error = type(exc).__name__
    finally:
        post(origin, token, f"/v1/workload-runs/{run['id']}/end", {"state":state})
    report = post(origin, token, "/v1/outcomes", {"kind":"task_completed","source":"pilot","external_id":external,"run_ids":[run["id"]],"workload_class":workload,"metrics":{"rubric_pass":1 if passed else 0}})
    return {"case_id":case["id"],"split":case["split"],"cohort":cohort,"run_id":run["id"],"outcome_id":report["data"]["id"],"rubric_pass":passed,"duration_ms":round((time.monotonic()-start)*1000),"error_class":error,"acceptance":"reported; independent verification required"}

def main():
    p=argparse.ArgumentParser();p.add_argument("--run",action="store_true");p.add_argument("--split",choices=["dev","holdout"],default="dev");p.add_argument("--model");p.add_argument("--baseline",default="summary-baseline-v1");p.add_argument("--candidate",default="summary-candidate-v1");p.add_argument("--output",default="qa/token-economics/pilot-results.json");a=p.parse_args()
    data=[c for c in cases() if c["split"]==a.split]
    if not a.run:
        print(json.dumps({"protocol":"grounded-summary-json-v1","cases":len(data),"split":a.split,"cache":False,"quality_tolerance_pp":2,"cost_improvement_percent":10,"minimum_outcomes_per_cohort":30,"note":"Dry run: no inference calls or savings claim. Declare the experiment and latency SLO before running."},indent=2));return
    origin=os.environ["TOKAMAK_PILOT_ORIGIN"];token=os.environ["TOKAMAK_PILOT_API_KEY"]
    if not origin.startswith("https://") or not a.model: p.error("HTTPS origin and --model are required")
    results=[]
    for i,case in enumerate(data):
        cohorts=[("baseline",a.baseline),("candidate",a.candidate)]
        if i%2:cohorts.reverse()
        for cohort,workload in cohorts:
            results.append(run_case(origin,token,a.model,workload,case,cohort))
            Path(a.output).write_text(json.dumps({"protocol":"grounded-summary-json-v1","results":results},indent=2),encoding="utf-8")
    print(f"Saved {len(results)} reported outcomes. Independent verification and server comparison gates are still required.")
if __name__=="__main__":main()
