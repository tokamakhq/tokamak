package capture

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestSelfRequestPinsTheCaller(t *testing.T) {
	req, err := selfRequest(ExportRequest{UserIDs: []string{"42"}}, 42)
	require.NoError(t, err)
	require.Equal(t, "42", req.SubjectUserID)
	require.Empty(t, req.UserIDs, "the subject replaces any user filter")
	require.Equal(t, FormatATIF, req.Format)

	_, err = selfRequest(ExportRequest{UserIDs: []string{"42", "7"}}, 42)
	require.ErrorIs(t, err, ErrInvalid, "another member's id is refused")

	_, err = selfRequest(ExportRequest{Annotations: true}, 42)
	require.ErrorIs(t, err, ErrInvalid, "annotations are an administrator's option")

	_, err = selfRequest(ExportRequest{Format: "csv"}, 42)
	require.ErrorIs(t, err, ErrInvalid)
}

type noMembershipRepo struct{ Repository }

func TestSelfRoutesFailClosedWithoutAMembershipCheck(t *testing.T) {
	svc := NewService(Config{Enabled: true}, noMembershipRepo{}, nil, nil, nil, zerolog.Nop())
	_, err := svc.CreateSelfExport(context.Background(), 9, 42, ExportRequest{})
	require.ErrorIs(t, err, ErrNotMember)
	_, err = svc.SelfExports(context.Background(), 9, 42)
	require.ErrorIs(t, err, ErrNotMember)
	_, err = svc.CreateSelfExport(context.Background(), 0, 42, ExportRequest{})
	require.ErrorIs(t, err, ErrNotMember)
}

func TestOwnSessionDropsLabelsOnlyFromSharedSessions(t *testing.T) {
	resolved, reward := true, 0.8
	folded := SessionRow{SessionKey: "s", UserID: "42", Title: "first prompt", RecordCount: 1,
		Labels: []string{"success"}, Resolved: &resolved, Reward: &reward}
	now := time.Now().UTC()
	recs := []Row{{CreatedAt: now, PromptTokens: 3}, {CreatedAt: now.Add(time.Second), PromptTokens: 4}}

	lagging := ownSession(folded, recs, "42", false)
	require.Equal(t, 2, lagging.RecordCount, "totals follow the live records when the fold lags")
	require.EqualValues(t, 7, lagging.PromptTokens)
	require.Equal(t, []string{"success"}, lagging.Labels, "a session wholly the member's keeps its labels")
	require.NotNil(t, lagging.Resolved)
	require.Equal(t, "first prompt", lagging.Title)

	shared := ownSession(folded, recs[:1], "42", true)
	require.Empty(t, shared.Labels, "another person's steps are judged too")
	require.Nil(t, shared.Resolved)
	require.Nil(t, shared.Reward)
	require.Empty(t, shared.Title)

	require.Equal(t, folded, ownSession(folded, recs[:1], "42", false))
}
