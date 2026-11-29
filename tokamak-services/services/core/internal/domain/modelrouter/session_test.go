package modelrouter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// conversation is a Chat Completions body of alternating user and assistant
// turns ending on the last user turn.
func conversation(turns ...string) []byte {
	body := `{"model":"tokamak/auto","messages":[`
	for i, t := range turns {
		if i > 0 {
			body += `{"role":"assistant","content":"…"},`
		}
		body += `{"role":"user","content":` + mustJSON(t) + `}`
		if i < len(turns)-1 {
			body += ","
		}
	}
	return []byte(body + `]}`)
}

// toolLoop is the same conversation one tool call later: no new human turn.
func toolLoop(turns ...string) []byte {
	body := string(conversation(turns...))
	body = body[:len(body)-2] + `,{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"run","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"exit status 1"}]}`
	return []byte(body)
}

func withCorrection(c *Classification, p float64) *Classification {
	if c.Extra == nil {
		c.Extra = map[string]ChoiceAnswer{}
	}
	c.Extra[CorrectionQuestionID] = ChoiceAnswer{Type: "noul", Noul: &p}
	return c
}

type turnRequest struct {
	body      []byte
	session   string
	user      uint
	estimated int
	cacheOnly bool
}

func routeTurn(t *testing.T, r *Router, tr turnRequest) *Decision {
	t.Helper()
	if tr.user == 0 {
		tr.user = 3
	}
	d, err := r.Route(context.Background(), Request{
		Subject: Subject{OrganizationID: 7, UserID: tr.user}, Dialect: DialectChat, Body: tr.body,
		Session: tr.session, EstimatedInputTokens: tr.estimated, CacheOnly: tr.cacheOnly,
	})
	require.NoError(t, err)
	require.NotNil(t, d)
	return d
}

const (
	ask   = "Write a Go function that parses an RFC 3339 timestamp from a query parameter."
	retry = "That didn't work, I still get the same error."
	again = "Still wrong: it panics on an empty value."
	next  = "Great, now add table-driven tests."
)

func TestRoute_TheCorrectionQuestionRidesOnFollowUpsOnly(t *testing.T) {
	p := validPolicy()
	p.EscalateOnCorrection = true
	cls := &fakeClassifier{answer: classified("fast", 0.9)}
	r, _ := newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)

	routeTurn(t, r, turnRequest{body: conversation(ask)})
	require.NotContains(t, cls.calls[0].Extra, CorrectionQuestionID, "a first turn has no earlier answer to correct")

	routeTurn(t, r, turnRequest{body: conversation(ask, retry)})
	q, ok := cls.calls[1].Extra[CorrectionQuestionID]
	require.True(t, ok, "a follow-up asks it, in the same call, even with no kinds of work")
	require.Equal(t, "noul", q.Type)
	require.Len(t, q.Criteria, 2)
	require.NotContains(t, cls.calls[1].Extra, TaskQuestionID)
}

func TestRoute_APolicyWithNeitherFollowUpSettingAsksNothingNew(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.9)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask)})
	d := routeTurn(t, r, turnRequest{body: conversation(ask, retry)})
	require.Nil(t, cls.calls[1].Extra, "the classify call is the one it made before 000118")
	require.Nil(t, d.CorrectionProbability)
	require.Equal(t, "mock/small", d.PreviousModel, "the previous route is still recorded")
}

func TestRoute_ACorrectionEscalatesAboveThePreviousTurnsTier(t *testing.T) {
	p := validPolicy()
	p.EscalateOnCorrection = true
	cls := &fakeClassifier{answer: classified("fast", 0.95)}
	r, _ := newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)

	d := routeTurn(t, r, turnRequest{body: conversation(ask)})
	require.Equal(t, "mock/small", d.Model)
	require.Empty(t, d.PreviousModel, "the session's first turn")

	// "That didn't work", classified fast again: it starts above fast.
	cls.answer = withCorrection(classified("fast", 0.9), 0.97)
	d = routeTurn(t, r, turnRequest{body: conversation(ask, retry)})
	require.True(t, d.Correction)
	require.InDelta(t, 0.97, *d.CorrectionProbability, 1e-9)
	require.Equal(t, "mock/small", d.PreviousModel)
	require.Equal(t, "fast", d.PreviousTier)
	require.Equal(t, 0, *d.PreviousTierRank)
	require.Equal(t, ReasonCorrectionEscalated, d.Reason)
	require.Equal(t, "fast", d.ClassifiedTier)
	require.Equal(t, "mock/medium", d.Model)

	// The same turn's tool loop: its previous turn is still the first, so it
	// does not escalate again off its own first request.
	d = routeTurn(t, r, turnRequest{body: toolLoop(ask, retry)})
	require.True(t, d.Cached)
	require.Equal(t, "mock/small", d.PreviousModel)
	require.Equal(t, "mock/medium", d.Model)

	// A second correction climbs from the turn that just failed.
	cls.answer = withCorrection(classified("fast", 0.9), 0.95)
	d = routeTurn(t, r, turnRequest{body: conversation(ask, retry, again)})
	require.Equal(t, "mock/medium", d.PreviousModel)
	require.Equal(t, "mock/large", d.Model)
	require.Equal(t, ReasonCorrectionEscalated, d.Reason)

	// A correction of the strongest tier's answer stays on the strongest.
	d = routeTurn(t, r, turnRequest{body: conversation(ask, retry, again, "no, still broken")})
	require.Equal(t, "mock/large", d.PreviousModel)
	require.Equal(t, "frontier", d.Tier)
	require.Equal(t, ReasonCorrectionEscalated, d.Reason)
}

func TestRoute_ACorrectionOnlyRaisesTheStart(t *testing.T) {
	p := validPolicy()
	p.EscalateOnCorrection = true
	cls := &fakeClassifier{answer: classified("fast", 0.95)}
	r, _ := newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask)})

	cls.answer = withCorrection(classified("frontier", 0.9), 0.97)
	d := routeTurn(t, r, turnRequest{body: conversation(ask, retry)})
	require.True(t, d.Correction)
	require.Equal(t, ReasonClassified, d.Reason, "the classifier already chose above the failed tier")
	require.Equal(t, "mock/large", d.Model)
}

func TestRoute_ACorrectionIsRecordedButNotActedOnWhenTheSwitchIsOff(t *testing.T) {
	// Stickiness on, escalation off: the question is asked (a correction must
	// not stick) but a correction does not move the start.
	p := validPolicy()
	p.StickyMinContextTokens = 20000
	cls := &fakeClassifier{answer: classified("fast", 0.95)}
	r, _ := newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask)})

	cls.answer = withCorrection(classified("fast", 0.9), 0.97)
	d := routeTurn(t, r, turnRequest{body: conversation(ask, retry)})
	require.True(t, d.Correction, "the report still counts it against the previous route")
	require.Equal(t, "mock/small", d.PreviousModel)
	require.Equal(t, ReasonClassified, d.Reason)
	require.Equal(t, "mock/small", d.Model)

	cls.answer = withCorrection(classified("balanced", 0.9), 0.08)
	d = routeTurn(t, r, turnRequest{body: conversation(ask, retry, next)})
	require.False(t, d.Correction)
	require.InDelta(t, 0.08, *d.CorrectionProbability, 1e-9)
}

func stickyPolicy() *Policy {
	p := validPolicy()
	p.StickyMinContextTokens = 20000
	return p
}

func TestRoute_ALongConversationStaysOnItsModel(t *testing.T) {
	cls := &fakeClassifier{answer: classified("frontier", 0.95)}
	r, _ := newTestRouter(stickyPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d := routeTurn(t, r, turnRequest{body: conversation(ask), estimated: 30000})
	require.Equal(t, "mock/large", d.Model)

	// A cheaper turn deep into the conversation keeps the model and its cache.
	cls.answer = classified("fast", 0.95)
	d = routeTurn(t, r, turnRequest{body: conversation(ask, next), estimated: 40000})
	require.True(t, d.Sticky)
	require.Equal(t, "mock/large", d.Model)
	require.Equal(t, "frontier", d.Tier)
	require.Equal(t, 2, d.TierRank)
	require.Equal(t, "fast", d.ClassifiedTier)
	require.Equal(t, ReasonClassified, d.Reason)
	require.Equal(t, "mock/large", d.BaselineModel)

	// Below the threshold the classifier's tier serves.
	d = routeTurn(t, r, turnRequest{body: conversation(ask, next, "and a benchmark"), estimated: 19999})
	require.False(t, d.Sticky)
	require.Equal(t, "mock/small", d.Model)
}

func TestRoute_StickyMarksOnlyTheDecisionsItChanged(t *testing.T) {
	cls := &fakeClassifier{answer: classified("frontier", 0.95)}
	r, _ := newTestRouter(stickyPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask), estimated: 30000})

	// Frontier again: the pick lands on mock/large by itself.
	d := routeTurn(t, r, turnRequest{body: conversation(ask, next), estimated: 30000})
	require.Equal(t, "mock/large", d.Model)
	require.False(t, d.Sticky, "the conversation stayed, but not because of stickiness")
}

func TestRoute_StickinessNeverHoldsBackAStrongerTier(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.95)}
	r, _ := newTestRouter(stickyPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask), estimated: 30000})

	cls.answer = classified("frontier", 0.95)
	d := routeTurn(t, r, turnRequest{body: conversation(ask, next), estimated: 30000})
	require.False(t, d.Sticky)
	require.Equal(t, "mock/large", d.Model)
}

func TestRoute_StickinessKeepsALateralModel(t *testing.T) {
	res := resolverWith("mock/small", "mock/medium", "mock/large-b")
	cls := &fakeClassifier{answer: classified("frontier", 0.95)}
	r, _ := newTestRouter(stickyPolicy(), cls, res, nil)
	d := routeTurn(t, r, turnRequest{body: conversation(ask), estimated: 30000})
	require.Equal(t, "mock/large-b", d.Model, "the tier's first model was unavailable")

	// mock/large is back and first in the tier; the conversation stays put.
	res.models["mock/large"] = res.models["mock/large-b"]
	d = routeTurn(t, r, turnRequest{body: conversation(ask, next), estimated: 30000})
	require.True(t, d.Sticky)
	require.Equal(t, "mock/large-b", d.Model)
}

func TestRoute_StickinessYieldsToACorrectionAndToAnUnservableModel(t *testing.T) {
	res := resolverWith("mock/small", "mock/medium", "mock/large")
	cls := &fakeClassifier{answer: classified("balanced", 0.95)}
	r, _ := newTestRouter(stickyPolicy(), cls, res, nil)
	routeTurn(t, r, turnRequest{body: conversation(ask), estimated: 30000})

	// The person said that model's answer was wrong: moving is the point.
	cls.answer = withCorrection(classified("fast", 0.9), 0.97)
	d := routeTurn(t, r, turnRequest{body: conversation(ask, retry), estimated: 30000})
	require.False(t, d.Sticky)
	require.Equal(t, "mock/small", d.Model)

	// The previous model can no longer serve: the ordinary pick.
	delete(res.models, "mock/small")
	cls.answer = classified("fast", 0.95)
	d = routeTurn(t, r, turnRequest{body: conversation(ask, retry, next), estimated: 30000})
	require.False(t, d.Sticky)
	require.Equal(t, "mock/medium", d.Model)
}

func TestRoute_SessionsAreTheCallersAndTheirConversations(t *testing.T) {
	cls := &fakeClassifier{answer: classified("frontier", 0.95)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask)})

	cls.answer = classified("fast", 0.95)
	d := routeTurn(t, r, turnRequest{body: conversation(ask, next), user: 4})
	require.Empty(t, d.PreviousModel, "another person who started the same way is another session")

	d = routeTurn(t, r, turnRequest{body: conversation("a different first question", next)})
	require.Empty(t, d.PreviousModel, "another conversation of the same person")

	// A client session id links turns whatever their text: an agent that
	// trims its history keeps its session.
	routeTurn(t, r, turnRequest{body: conversation("first"), session: "sess-1"})
	d = routeTurn(t, r, turnRequest{body: conversation("unrelated opening", next), session: "sess-1"})
	require.Equal(t, "mock/small", d.PreviousModel)
}

func TestRoute_ACallThatGeneratesNothingIsNoTurn(t *testing.T) {
	cls := &fakeClassifier{answer: classified("frontier", 0.95)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask)})

	// count_tokens for a turn that is never sent takes the fallback tier on a
	// cache miss; remembering it would blame the wrong model next turn.
	d := routeTurn(t, r, turnRequest{body: conversation(ask, next), cacheOnly: true})
	require.Equal(t, ReasonClassifierSkipped, d.Reason)

	cls.answer = classified("fast", 0.95)
	d = routeTurn(t, r, turnRequest{body: conversation(ask, next, "and docs")})
	require.Equal(t, "mock/large", d.PreviousModel)
}

func TestPreview_TakesThePreviousModelAndLeavesTheSessionAlone(t *testing.T) {
	p := validPolicy()
	p.EscalateOnCorrection = true
	cls := &fakeClassifier{answer: withCorrection(classified("fast", 0.9), 0.97)}
	r, _ := newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)

	d, err := r.Preview(context.Background(), p, Request{Subject: Subject{OrganizationID: 7, UserID: 3}, Dialect: DialectChat,
		Body: conversation(ask, retry), PreviousModel: "Mock/Small"})
	require.NoError(t, err)
	require.Equal(t, "mock/small", d.PreviousModel)
	require.Equal(t, ReasonCorrectionEscalated, d.Reason)
	require.Equal(t, "mock/medium", d.Model)

	d = routeTurn(t, r, turnRequest{body: conversation(ask, retry, again)})
	require.Empty(t, d.PreviousModel, "a preview is no turn of any session")
}

func TestRoute_APolicyEditMovesThePreviousModelsTier(t *testing.T) {
	p := stickyPolicy()
	cls := &fakeClassifier{answer: classified("fast", 0.95)}
	r, repo := newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	routeTurn(t, r, turnRequest{body: conversation(ask), estimated: 30000})

	// v2 moves mock/small up to balanced; a fast turn is now a downgrade from
	// it, so the conversation stays.
	edited := stickyPolicy()
	edited.Version = 2
	edited.Tiers[0].Models = []string{"mock/medium"}
	edited.Tiers[1].Models = []string{"mock/small"}
	repo.def = edited
	r.policies.effective.purge()
	d := routeTurn(t, r, turnRequest{body: conversation(ask, next), estimated: 30000})
	require.Equal(t, "balanced", d.PreviousTier)
	require.True(t, d.Sticky)
	require.Equal(t, "mock/small", d.Model)

	// Dropped from the policy: recorded as routed, and nothing to stick to.
	dropped := stickyPolicy()
	dropped.Version = 3
	dropped.Tiers[1].Models = []string{"mock/medium"}
	dropped.Tiers[0].Models = []string{"mock/medium"}
	repo.def = dropped
	r.policies.effective.purge()
	d = routeTurn(t, r, turnRequest{body: conversation(ask, next, "more"), estimated: 30000})
	require.Equal(t, "mock/small", d.PreviousModel)
	require.Equal(t, "balanced", d.PreviousTier)
	require.False(t, d.Sticky)
	require.Equal(t, "mock/medium", d.Model)
}

func TestRefOf_OneTurnAcrossItsToolLoop(t *testing.T) {
	s := Subject{OrganizationID: 7, UserID: 3}
	a := refOf(s, "", humanTurnsOf(DialectChat, conversation(ask, retry)))
	b := refOf(s, "", humanTurnsOf(DialectChat, toolLoop(ask, retry)))
	c := refOf(s, "", humanTurnsOf(DialectChat, conversation(ask, retry, retry)))
	require.Equal(t, a, b)
	require.Equal(t, a.key, c.key)
	require.NotEqual(t, a.turn, c.turn, "the same words again are a new turn")
	require.Equal(t, sessionRef{}, refOf(s, "", nil))
	require.NotEmpty(t, refOf(s, "sess", nil).key)
	require.Empty(t, refOf(s, "", []string{"hi", "that's wrong"}).key, "a greeting opens too many conversations to name one")
	require.NotEmpty(t, refOf(s, "sess", []string{"hi"}).key, "a client session id needs no distinctive first turn")
}
