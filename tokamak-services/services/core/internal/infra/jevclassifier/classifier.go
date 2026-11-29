// Package jevclassifier answers domain/modelrouter's tier question with a
// TypeSafe Jev System One call (POST /systemone on a provider of kind `jev`).
//
// The call is the ordinary provider forward every /v1 dialect makes —
// endpoint selection, the provider's stored credential, capacity reservation
// and the 429 cooldown — into memory instead of a client connection, the same
// way the Insights summariser calls its model. It is not metered as a usage
// row: its cost (~500-700 input tokens at 42 µUSD/1K, output free) is recorded
// on the routed request's decision as classifier_input_tokens.
package jevclassifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/infra/inference"
)

// Resolver picks the provider row serving a catalog id.
type Resolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// Forwarder is the shared upstream call (inference.InferenceProvider).
type Forwarder interface {
	ForwardPassthrough(ctx context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error)
}

// maxAnswerBytes bounds the kept answer; a one-question System One answer is
// a few hundred bytes.
const maxAnswerBytes = 64 << 10

// Classifier implements modelrouter.Classifier.
type Classifier struct {
	resolver  Resolver
	forwarder Forwarder
}

var _ modelrouter.Classifier = (*Classifier)(nil)

// New wires the classifier.
func New(resolver Resolver, forwarder Forwarder) *Classifier {
	return &Classifier{resolver: resolver, forwarder: forwarder}
}

// Classify implements modelrouter.Classifier.
func (c *Classifier) Classify(ctx context.Context, req modelrouter.ClassifyRequest) (*modelrouter.Classification, error) {
	if c == nil || c.resolver == nil || c.forwarder == nil {
		return nil, errors.New("classifier routing is not available")
	}
	pm, provider, err := c.resolver.SelectProviderModelForModelPublicID(ctx, req.Model)
	if err != nil {
		return nil, fmt.Errorf("classifier %q: %w", req.Model, err)
	}
	if pm == nil || provider == nil {
		return nil, fmt.Errorf("classifier %q has no active provider", req.Model)
	}
	if provider.Kind != domainmodel.ProviderJev {
		return nil, fmt.Errorf("classifier %q is served by a %q provider, not jev", req.Model, provider.Kind)
	}
	upstream := strings.TrimSpace(pm.ProviderOriginalModelID)
	if upstream == "" {
		upstream = req.Model
	}
	questions := make(map[string]modelrouter.ChoiceQuestion, 1+len(req.Extra))
	for id, q := range req.Extra {
		questions[id] = q
	}
	questions[modelrouter.TierQuestionID] = req.Question
	body, err := json.Marshal(modelrouter.SystemOneRequest{
		State:     req.State,
		Model:     upstream,
		Questions: questions,
	})
	if err != nil {
		return nil, err
	}
	started := time.Now()
	status, raw, err := c.forward(ctx, inference.PassthroughRequest{
		Provider:       provider,
		Path:           domainmodel.JevSystemOnePath,
		Method:         http.MethodPost,
		Body:           body,
		Header:         http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}},
		Model:          upstream,
		CapacityTokens: trafficlimit.SystemOneTokenReservation(body),
	}, req.Timeout)
	latency := time.Since(started)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("classifier answered HTTP %d: %s", status, snippet(raw))
	}
	var resp modelrouter.SystemOneResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("classifier answer is not System One JSON: %w", err)
	}
	answer, ok := resp.Answers[modelrouter.TierQuestionID]
	if !ok || answer.Choice == "" {
		return nil, errors.New("classifier answer has no tier choice")
	}
	// The extra answers ride along: one that is missing is absent, never an
	// error — the tier answer alone still routes the request.
	var extra map[string]modelrouter.ChoiceAnswer
	for id := range req.Extra {
		if a, ok := resp.Answers[id]; ok {
			if extra == nil {
				extra = make(map[string]modelrouter.ChoiceAnswer, len(req.Extra))
			}
			extra[id] = a
		}
	}
	return &modelrouter.Classification{
		Choice:        answer.Choice,
		Confidence:    answer.Confidence,
		Probabilities: answer.Probabilities,
		Version:       resp.Model,
		InputTokens:   resp.Usage.InputTokens,
		Latency:       latency,
		Extra:         extra,
	}, nil
}

type forwardResult struct {
	status int
	err    error
}

// forward runs the passthrough into memory and bounds the wait. The forward's
// upstream context is detached from the caller's (so a disconnected client
// still has its usage scraped), so the bound is enforced here: past it the
// answer is abandoned and the request moves on to its fallback tier while the
// forward finishes on its own.
func (c *Classifier) forward(ctx context.Context, req inference.PassthroughRequest, timeout time.Duration) (int, []byte, error) {
	if timeout <= 0 {
		timeout = modelrouter.DefaultClassifierTimeout
	}
	w := newMemoryWriter()
	done := make(chan forwardResult, 1)
	go func() {
		status, _, err := c.forwarder.ForwardPassthrough(ctx, w, req)
		done <- forwardResult{status: status, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return 0, nil, res.err
		}
		return res.status, w.bytes(), nil
	case <-timer.C:
		return 0, nil, &modelrouter.ClassifierTimeoutError{Timeout: timeout}
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func snippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// memoryWriter is the http.ResponseWriter the forward writes into. It is
// written by the forward's goroutine and read only after that goroutine has
// reported done, so it needs no lock; an abandoned forward keeps writing into
// a buffer nobody reads.
type memoryWriter struct {
	header http.Header
	buf    bytes.Buffer
}

func newMemoryWriter() *memoryWriter { return &memoryWriter{header: http.Header{}} }

func (m *memoryWriter) Header() http.Header { return m.header }
func (m *memoryWriter) WriteHeader(int)     {}
func (m *memoryWriter) bytes() []byte       { return m.buf.Bytes() }
func (m *memoryWriter) Write(p []byte) (int, error) {
	if room := maxAnswerBytes - m.buf.Len(); room < len(p) {
		if room > 0 {
			m.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return m.buf.Write(p)
}

// Catalog implements modelrouter.Catalog over the same resolver, including
// inactive provider models: a policy may name a model an operator has
// paused, and routing skips it until it is active again.
type Catalog struct {
	resolver CatalogResolver
}

// CatalogResolver finds a catalog id's provider model whether or not it is
// active.
type CatalogResolver interface {
	SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

var _ modelrouter.Catalog = (*Catalog)(nil)

// NewCatalog wires the catalog check.
func NewCatalog(resolver CatalogResolver) *Catalog {
	return &Catalog{resolver: resolver}
}

// ProviderKind implements modelrouter.Catalog. The resolver answers an unknown
// id with a NOT_FOUND error, which is "not in the catalog"; any other error is
// a failed lookup and is returned as one.
func (c *Catalog) ProviderKind(ctx context.Context, modelPublicID string) (domainmodel.ProviderKind, bool, error) {
	pm, provider, err := c.resolver.SelectProviderModelForModelPublicIDIncludingInactive(ctx, modelPublicID)
	if err != nil {
		if platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if pm == nil || provider == nil {
		return "", false, nil
	}
	return provider.Kind, true, nil
}
