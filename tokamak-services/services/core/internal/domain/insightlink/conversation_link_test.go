package insightlink

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/clientsessions"
)

// A derived conversation id is weaker than telemetry: a launched client whose
// telemetry carries no launch id (no request header slot) still joins its
// telemetry session by window. Only without one does the conversation build
// its own request-derived session, one per conversation, never a gap lump.
func TestConversationIdsYieldToTheTelemetryWindow(t *testing.T) {
	t0 := time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC)
	const org, user = uint(7), uint(3)
	conv := func(id int64, key, sessionID string) Request {
		return Request{ID: id, CreatedAt: t0.Add(time.Duration(id) * time.Minute), OrganizationID: org, UserID: user,
			APIKeyID: key, ClientName: "copilot", ClientSessionID: sessionID}
	}
	repo := &fakeRepo{byWindow: map[int64]string{1: "tel-window"}, sources: map[string]string{}}
	svc := NewService(repo, Config{}, zerolog.Nop())
	res, err := svc.Resolve(context.Background(), []Request{
		conv(1, "k", "conv:aaaa"),  // telemetry window exists: joins it
		conv(2, "k2", "conv:bbbb"), // no telemetry: its conversation's session
		conv(3, "k2", "conv:cccc"), // a parallel conversation: a separate session
		conv(4, "", "conv:dddd"),   // no key: still its conversation's session
	})
	if err != nil {
		t.Fatal(err)
	}
	links := map[int64]Link{}
	for _, l := range res.Links {
		links[l.RequestID] = l
	}
	if l := links[1]; l.Tier != TierWindow || l.SessionRowID != "tel-window" {
		t.Fatalf("request 1 = %+v, want the telemetry window", l)
	}
	for id, sessionID := range map[int64]string{2: "conv:bbbb", 3: "conv:cccc", 4: "conv:dddd"} {
		want := clientsessions.RowID(org, user, sessionID)
		if l := links[id]; l.Tier != TierSession || l.SessionRowID != want {
			t.Fatalf("request %d = %+v, want its conversation's session", id, l)
		}
	}
	if len(res.Sessions) != 3 {
		t.Fatalf("built %d sessions, want one per conversation without telemetry: %+v", len(res.Sessions), res.Sessions)
	}
}
