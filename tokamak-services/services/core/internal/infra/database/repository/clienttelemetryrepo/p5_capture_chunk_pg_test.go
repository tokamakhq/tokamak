package clienttelemetryrepo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tokamak/core/internal/domain/clienttelemetry"
)

// p5CaptureChunkEvents spans more than two 500-row capture statements while
// staying inside the service's 2,000-record export cap.
const p5CaptureChunkEvents = 1201

// TestP5CaptureLargeBatchPostgres pins the capture/pending result for one
// large accepted export, including a pre-existing capture conflict inside the
// batch and a full replay. It asserts outcomes only, so it holds for both the
// per-prompt and the batched capture paths; statement counts are logged.
func TestP5CaptureLargeBatchPostgres(t *testing.T) {
	if p5CaptureChunkEvents > clienttelemetry.MaxRecords {
		t.Fatal("chunk fixture exceeds the service export cap")
	}
	db := p5CaptureTestDB(t)
	scope := p5CaptureDefaultScope()
	service := p5CaptureService(db, p5CapturePolicy{p5CaptureOrgOne: true})
	sessions := []string{"chunk-a", "chunk-b", "chunk-c"}
	for i, session := range sessions {
		p5CaptureSeedSession(t, db, scope, session, int64(i+1))
	}
	batch := make([]clienttelemetry.Event, p5CaptureChunkEvents)
	for i := range batch {
		batch[i] = p5CaptureEvent(i, sessions[i%len(sessions)], true)
		batch[i].ID = fmt.Sprintf("p5-capture-chunk-%04d", i)
	}
	p5CaptureSeedPrompt(t, db, scope, batch[600], "Synthetic pre-existing chunk capture")

	probe := newP5CaptureWriteProbe(t, db)
	probe.start("")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	err := service.Ingest(ctx, scope, batch)
	cancel()
	stats := probe.stop()
	p5CaptureOK(t, err, "ingest large synthetic capture export")
	t.Logf("large batch statements: events=%d sessions=%d captures=%d pending=%d", stats.Events, stats.Sessions, stats.Captures, stats.Pending)

	p5CaptureAssertTotals(t, db, p5CaptureChunkEvents, int64(len(sessions)), p5CaptureChunkEvents)
	// 401/400/400 accepted prompts; the conflicting event 600 lands in chunk-a
	// and must not add pending work for the capture it did not store.
	p5CaptureAssertSession(t, db, scope, "chunk-a", 401, 401, 0, 1+400)
	p5CaptureAssertSession(t, db, scope, "chunk-b", 400, 400, 0, 2+400)
	p5CaptureAssertSession(t, db, scope, "chunk-c", 400, 400, 0, 3+400)
	if p5CaptureCount(t, db, "SELECT COUNT(*) FROM client_prompt_captures WHERE prompt = ?", "Synthetic pre-existing chunk capture") != 1 {
		t.Fatal("capture conflict overwrote the pre-existing capture")
	}

	before := p5CaptureSnapshot(t, db)
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Second)
	err = service.Ingest(ctx, scope, batch)
	cancel()
	p5CaptureOK(t, err, "replay large synthetic capture export")
	p5CaptureAssertSnapshot(t, db, before)
}
