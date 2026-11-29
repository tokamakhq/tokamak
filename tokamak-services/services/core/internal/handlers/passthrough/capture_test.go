package passthrough

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/handlers/capturehook"
	"tokamak/core/internal/infra/inference"
)

// captureRepo is the slice of capture.Repository the request path and the
// writer touch; it records what the writer staged.
type captureRepo struct {
	capture.Repository
	mode capture.Mode
	mu   sync.Mutex
	got  []capture.Built
}

func (r *captureRepo) GetSettings(context.Context, uint) (capture.Settings, error) {
	s := capture.DefaultSettings(5)
	s.Mode = r.mode
	return s, nil
}
func (r *captureRepo) GetDestination(context.Context, uint) (capture.Destination, error) {
	return capture.Destination{}, capture.ErrNotFound
}
func (r *captureRepo) OutboxBytes(context.Context) (int64, error)       { return 0, nil }
func (r *captureRepo) AddDropped(context.Context, map[uint]int64) error { return nil }
func (r *captureRepo) InsertOutbox(_ context.Context, b []capture.Built) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, b...)
	return nil
}

type orgFeature struct{ on bool }

func (f orgFeature) FeatureEnabled(context.Context, uint, string) (bool, error) { return f.on, nil }

func captureForward(t *testing.T, featureOn bool, mode capture.Mode, headers map[string]string, fwd *fakeForwarder) *captureRepo {
	t.Helper()
	repo := &captureRepo{mode: mode}
	svc := capture.NewService(capture.Config{Enabled: true, FlushInterval: 10 * time.Millisecond, MaxResponseBytes: 1 << 20},
		repo, orgFeature{on: featureOn}, nil, nil, zerolog.Nop())
	svc.Start()
	c, _ := newCtx(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`, true)
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 42, OrgID: 5}})
	capturehook.Middleware(svc)(c)
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})
	require.True(t, handled)
	require.NoError(t, err)
	svc.Stop()
	return repo
}

// A capturing organization's forward keeps a response head, and every forward
// becomes one staged record with the caller's tags.
func TestForward_CapturesWhenTheOrganizationRecords(t *testing.T) {
	fwd := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: true, PromptTokens: 3, CompletionTokens: 4,
		UpstreamStatus: 200, BodyHead: []byte(`{"type":"message","content":[{"type":"text","text":"hello"}]}`),
		ResponseHeader: http.Header{"Content-Type": {"application/json"}}}}
	repo := captureForward(t, true, capture.ModeFull, map[string]string{"X-Tokamak-Tag": "exp-42"}, fwd)
	require.Equal(t, 1<<20, fwd.gotCapture, "the forward keeps the capture budget's worth of response")
	require.Len(t, repo.got, 1)
	idx := repo.got[0].Index
	require.EqualValues(t, 5, idx.OrganizationID)
	require.Equal(t, "42", idx.UserID)
	require.Equal(t, []string{"exp-42"}, idx.Tags)
	require.Equal(t, capture.DialectAnthropicMessages, idx.Dialect)
	require.Equal(t, "hello", idx.PreviewText[len(idx.PreviewText)-5:])
	require.Equal(t, 3, idx.PromptTokens)
}

// An organization without the feature costs nothing: no buffer, no record.
func TestForward_CapturesNothingWhenOff(t *testing.T) {
	fwd := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: true}}
	repo := captureForward(t, false, capture.ModeFull, nil, fwd)
	require.Zero(t, fwd.gotCapture)
	require.Empty(t, repo.got)
}

// Metadata-only keeps no response bytes, and a member's opt-out is honoured.
func TestForward_MetadataOnlyAndOptOut(t *testing.T) {
	fwd := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: true, BodyHead: []byte("secret")}}
	repo := captureForward(t, true, capture.ModeMetadataOnly, nil, fwd)
	require.Zero(t, fwd.gotCapture)
	require.Len(t, repo.got, 1)
	require.True(t, repo.got[0].Index.ContentOmitted)

	fwd2 := &fakeForwarder{status: http.StatusOK, usage: &inference.PassthroughUsage{Found: true}}
	repo2 := captureForward(t, true, capture.ModeFull, map[string]string{"X-Tokamak-Capture": "off"}, fwd2)
	require.Empty(t, repo2.got)
}

// A transport failure is a record too (status 0, transport_error).
func TestForward_CapturesAFailedForward(t *testing.T) {
	fwd := &fakeForwarder{returnErr: context.DeadlineExceeded}
	repo := &captureRepo{mode: capture.ModeFull}
	svc := capture.NewService(capture.Config{Enabled: true, FlushInterval: 10 * time.Millisecond}, repo, orgFeature{on: true}, nil, nil, zerolog.Nop())
	svc.Start()
	c, _ := newCtx(`{"model":"m"}`, true)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 1, OrgID: 5}})
	capturehook.Middleware(svc)(c)
	_, _ = Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})
	svc.Stop()
	require.Len(t, repo.got, 1)
	require.Equal(t, "transport_error", repo.got[0].Index.ErrorClass)
	require.True(t, repo.got[0].Index.Partial)
}
