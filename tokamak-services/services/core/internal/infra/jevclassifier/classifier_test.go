package jevclassifier

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/infra/inference"
)

type fakeResolver struct {
	kind domainmodel.ProviderKind
	err  error
}

func (f fakeResolver) SelectProviderModelForModelPublicID(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	return &domainmodel.ProviderModel{ModelPublicID: "jev/jev-latest", ProviderOriginalModelID: "jev-latest"},
		&domainmodel.Provider{PublicID: "prov_jev", Kind: f.kind}, nil
}

func (f fakeResolver) SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.SelectProviderModelForModelPublicID(ctx, id)
}

type fakeForwarder struct {
	status int
	answer string
	delay  time.Duration
	got    inference.PassthroughRequest
}

func (f *fakeForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	f.got = req
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte(f.answer))
	return f.status, &inference.PassthroughUsage{}, nil
}

func tierRequest() modelrouter.ClassifyRequest {
	return modelrouter.ClassifyRequest{
		Model:    "jev/jev-latest",
		State:    modelrouter.State{Request: "hi", EarlierRequests: []string{"earlier"}},
		Question: modelrouter.TierQuestion(modelrouter.DefaultTiers()),
		Timeout:  time.Second,
	}
}

const answer = `{"model":"jev-1.13.0","answers":{"tier":{"type":"choice","choice":"fast",
	"probabilities":{"fast":0.97,"balanced":0.03,"frontier":0.0},"confidence":0.95}},
	"usage":{"input_tokens":512,"output_tokens":40}}`

func TestClassify_SendsOneSystemOneQuestionAndParsesTheAnswer(t *testing.T) {
	fwd := &fakeForwarder{status: http.StatusOK, answer: answer}
	c := New(fakeResolver{kind: domainmodel.ProviderJev}, fwd)
	cls, err := c.Classify(context.Background(), tierRequest())
	require.NoError(t, err)
	require.Equal(t, "fast", cls.Choice)
	require.InDelta(t, 0.95, cls.Confidence, 1e-9)
	require.Equal(t, "jev-1.13.0", cls.Version)
	require.Equal(t, 512, cls.InputTokens)

	require.Equal(t, "/systemone", fwd.got.Path)
	require.Equal(t, http.MethodPost, fwd.got.Method)
	require.Equal(t, "jev-latest", fwd.got.Model, "the provider's own id goes upstream")
	require.Positive(t, fwd.got.CapacityTokens)
	var body struct {
		State     modelrouter.State `json:"state"`
		Model     string            `json:"model"`
		Questions map[string]struct {
			Type     string            `json:"type"`
			Criteria map[string]string `json:"criteria"`
		} `json:"questions"`
	}
	require.NoError(t, json.Unmarshal(fwd.got.Body, &body))
	require.Equal(t, "jev-latest", body.Model)
	require.Equal(t, "hi", body.State.Request)
	require.Equal(t, []string{"earlier"}, body.State.EarlierRequests)
	require.Equal(t, "choice", body.Questions["tier"].Type)
	require.Len(t, body.Questions["tier"].Criteria, 3)
}

func TestClassify_Failures(t *testing.T) {
	ctx := context.Background()

	_, err := New(fakeResolver{kind: domainmodel.ProviderOpenAI}, &fakeForwarder{status: 200, answer: answer}).Classify(ctx, tierRequest())
	require.ErrorContains(t, err, "not jev", "only a System One provider may classify")

	_, err = New(fakeResolver{err: platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found", nil, "")},
		&fakeForwarder{}).Classify(ctx, tierRequest())
	require.ErrorContains(t, err, "model not found")

	_, err = New(fakeResolver{kind: domainmodel.ProviderJev}, &fakeForwarder{status: 429, answer: `{"detail":"rate limited"}`}).Classify(ctx, tierRequest())
	require.ErrorContains(t, err, "HTTP 429")

	_, err = New(fakeResolver{kind: domainmodel.ProviderJev}, &fakeForwarder{status: 200, answer: `{"answers":{}}`}).Classify(ctx, tierRequest())
	require.ErrorContains(t, err, "no tier choice")

	req := tierRequest()
	req.Timeout = 20 * time.Millisecond
	_, err = New(fakeResolver{kind: domainmodel.ProviderJev}, &fakeForwarder{status: 200, answer: answer, delay: 200 * time.Millisecond}).Classify(ctx, req)
	require.ErrorContains(t, err, "no answer within")
	// The router counts it as a timeout, not an ordinary failure.
	require.ErrorIs(t, err, modelrouter.ErrClassifierTimeout)
}

func TestCatalog_ProviderKind(t *testing.T) {
	ctx := context.Background()
	kind, found, err := NewCatalog(fakeResolver{kind: domainmodel.ProviderJev}).ProviderKind(ctx, "jev/jev-latest")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, domainmodel.ProviderJev, kind)

	_, found, err = NewCatalog(fakeResolver{err: platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found", nil, "")}).ProviderKind(ctx, "x/y")
	require.NoError(t, err)
	require.False(t, found)

	_, _, err = NewCatalog(fakeResolver{err: platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "db down", nil, "")}).ProviderKind(ctx, "x/y")
	require.Error(t, err, "a failed lookup is not an unknown model")
}

func TestClassify_AsksTheExtraQuestionsInTheSameCall(t *testing.T) {
	const both = `{"model":"jev-1.13.0","answers":{
		"tier":{"type":"choice","choice":"frontier","probabilities":{"frontier":0.9},"confidence":0.9},
		"task":{"type":"choice","choice":"coding","probabilities":{"coding":0.97},"confidence":0.96}},
		"usage":{"input_tokens":780,"output_tokens":60}}`
	fwd := &fakeForwarder{status: http.StatusOK, answer: both}
	req := tierRequest()
	req.Extra = map[string]modelrouter.ChoiceQuestion{modelrouter.TaskQuestionID: modelrouter.TaskQuestion(modelrouter.DefaultTasks())}
	cls, err := New(fakeResolver{kind: domainmodel.ProviderJev}, fwd).Classify(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "frontier", cls.Choice)
	require.Equal(t, "coding", cls.Extra[modelrouter.TaskQuestionID].Choice)
	require.InDelta(t, 0.96, cls.Extra[modelrouter.TaskQuestionID].Confidence, 1e-9)

	var body struct {
		Questions map[string]struct {
			Instructions string          `json:"instructions"`
			Criteria     json.RawMessage `json:"criteria"`
		} `json:"questions"`
	}
	require.NoError(t, json.Unmarshal(fwd.got.Body, &body))
	require.Len(t, body.Questions, 2)
	require.Contains(t, body.Questions["task"].Instructions, "not the subject they mention")
	require.True(t, strings.HasPrefix(string(body.Questions["task"].Criteria), `{"chat":`), "the kinds keep their order: %s", body.Questions["task"].Criteria)

	// An answer without the extra question still routes on the tier.
	fwd.answer = answer
	cls, err = New(fakeResolver{kind: domainmodel.ProviderJev}, fwd).Classify(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "fast", cls.Choice)
	require.Nil(t, cls.Extra)
}

func TestClassify_ReadsTheCorrectionNoul(t *testing.T) {
	const three = `{"model":"jev-1.13.0","answers":{
		"tier":{"type":"choice","choice":"fast","probabilities":{"fast":0.8},"confidence":0.7},
		"task":{"type":"choice","choice":"debugging","probabilities":{"debugging":0.9},"confidence":0.88},
		"correction":{"type":"noul","noul":0.97}},
		"usage":{"input_tokens":950,"output_tokens":70}}`
	fwd := &fakeForwarder{status: http.StatusOK, answer: three}
	req := tierRequest()
	req.Extra = map[string]modelrouter.ChoiceQuestion{
		modelrouter.TaskQuestionID:       modelrouter.TaskQuestion(modelrouter.DefaultTasks()),
		modelrouter.CorrectionQuestionID: modelrouter.CorrectionQuestion(),
	}
	cls, err := New(fakeResolver{kind: domainmodel.ProviderJev}, fwd).Classify(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, cls.Extra[modelrouter.CorrectionQuestionID].Noul)
	require.InDelta(t, 0.97, *cls.Extra[modelrouter.CorrectionQuestionID].Noul, 1e-9)

	var body struct {
		Questions map[string]struct {
			Type     string          `json:"type"`
			Criteria json.RawMessage `json:"criteria"`
		} `json:"questions"`
	}
	require.NoError(t, json.Unmarshal(fwd.got.Body, &body))
	require.Len(t, body.Questions, 3)
	require.Equal(t, "noul", body.Questions["correction"].Type)
	require.True(t, strings.HasPrefix(string(body.Questions["correction"].Criteria), `{"true":`), "%s", body.Questions["correction"].Criteria)
}
