package passthrough

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
)

func TestTranscriptionGateRequest_AnUnreadableDurationIsUnboundable(t *testing.T) {
	classification := billingroute.MustLookupProducer(billingroute.ProducerAudioTranscription)
	req := transcriptionGateRequest(Admission{AudioSeconds: 7}, classification)
	require.Equal(t, billingceiling.DialectTranscription, req.Dialect)
	require.EqualValues(t, 7, req.Units.AudioInputSeconds)
	require.Empty(t, req.UnboundableReason)

	req = transcriptionGateRequest(Admission{AudioSeconds: 1, AudioUnbounded: "no duration"}, classification)
	require.Equal(t, "no duration", req.UnboundableReason)
}
