package runtime

import "testing"

// The inference series core owns are on the scraped registry. A
// collector that is defined but not registered here is a metric nobody sees.
func TestInferenceSeriesAreOnTheScrapedRegistry(t *testing.T) {
	families, err := promRegistry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	have := map[string]bool{}
	for _, fam := range families {
		have[fam.GetName()] = true
	}
	// The histogram has no children until the first park, so it is not
	// listed by Gather yet; its registration is covered by MustRegister not
	// panicking at init.
	for _, name := range []string{
		"tokamak_inference_stream_end_total",
		"tokamak_inference_reject_total",
		"tokamak_upstream_conn_reused_total",
		// Request-stage timing and job freshness: pre-created.
		"tokamak_inference_admission_stage_seconds",
		"tokamak_inference_upstream_headers_seconds",
		"tokamak_inference_upstream_first_byte_seconds",
		"tokamak_inference_upstream_first_content_seconds",
		"tokamak_core_job_last_run_timestamp_seconds",
		"tokamak_core_job_last_success_timestamp_seconds",
		"tokamak_core_job_last_run_duration_seconds",
	} {
		if !have[name] {
			t.Fatalf("%s is not exposed on core's /metrics registry", name)
		}
	}
}
