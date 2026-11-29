package requestprompthook

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/requestprompt"
	"tokamak/core/internal/handlers/usagemeta"
)

type orgsOn struct{ on bool }

func (o orgsOn) FeatureEnabled(context.Context, uint, string) (bool, error) { return o.on, nil }

type captureStore struct{ got chan []requestprompt.Capture }

func (s *captureStore) StagePrompts(_ context.Context, c []requestprompt.Capture) error {
	s.got <- c
	return nil
}

const body = `{"messages":[{"role":"user","content":"Fix ticket A"},{"role":"assistant","content":"ok"},{"role":"user","content":"and B"}]}`

func hookContext(svc *requestprompt.Service, principal *domain.Principal, raw string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(raw))
	c.Request.Header.Set("User-Agent", "dsh/1.4.0")
	c.Set("tokamak_raw_request_body", []byte(raw))
	if principal != nil {
		c.Set("principal", *principal)
	}
	Middleware(svc)(c)
	return c
}

func memberKey() *domain.Principal {
	return &domain.Principal{AuthMethod: domain.AuthMethodAPIKey, Credentials: map[string]string{"api_key_id": "k1"}}
}

func staged(t *testing.T, store *captureStore) []requestprompt.Capture {
	t.Helper()
	select {
	case got := <-store.got:
		return got
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

// A member's own key continuing a conversation stages the opening user
// message and the new person's turn, under the session row the reconciler
// builds for the derived id.
func TestObserveStagesFirstAndLatestTurns(t *testing.T) {
	store := &captureStore{got: make(chan []requestprompt.Capture, 1)}
	svc := requestprompt.NewService(store, orgsOn{on: true}, zerolog.Nop())
	c := hookContext(svc, memberKey(), body)
	Observe(c, 3, 9, []byte(body))
	got := staged(t, store)
	if len(got) != 2 || got[0].Prompt != "Fix ticket A" || got[1].Prompt != "and B" {
		t.Fatalf("staged %+v", got)
	}
	_, sessionID := usagemeta.ConversationFor(c)
	if want := clientsessions.RowID(3, 9, sessionID); got[0].SessionRowID != want || got[0].OrganizationID != 3 || got[0].UserID != 9 {
		t.Fatalf("capture scoped to %+v, want row %s", got[0], want)
	}
}

// The protected bytes are what is kept when a guardrail rewrote the body.
func TestObserveKeepsTheProtectedText(t *testing.T) {
	store := &captureStore{got: make(chan []requestprompt.Capture, 1)}
	svc := requestprompt.NewService(store, orgsOn{on: true}, zerolog.Nop())
	masked := strings.ReplaceAll(body, "ticket A", "ticket [REDACTED]")
	Observe(hookContext(svc, memberKey(), body), 3, 9, []byte(masked))
	got := staged(t, store)
	if len(got) == 0 || got[0].Prompt != "Fix ticket [REDACTED]" {
		t.Fatalf("staged %+v, want the masked text", got)
	}
}

func TestObserveStagesNothingOutsideItsScope(t *testing.T) {
	agent := &domain.Principal{AuthMethod: domain.AuthMethodAPIKey, Credentials: map[string]string{
		"api_key_id": "k1", "agent_id": "custom:0123456789abcdef", "agent_type": "custom", "agent_revision": "1"}}
	jwt := &domain.Principal{AuthMethod: domain.AuthMethod("jwt")}
	cases := map[string]struct {
		on        bool
		principal *domain.Principal
		raw       string
		org       uint
	}{
		"switch off":      {on: false, principal: memberKey(), raw: body, org: 3},
		"agent key":       {on: true, principal: agent, raw: body, org: 3},
		"not an API key":  {on: true, principal: jwt, raw: body, org: 3},
		"one-shot turn":   {on: true, principal: memberKey(), raw: `{"messages":[{"role":"user","content":"hi"}]}`, org: 3},
		"no organization": {on: true, principal: memberKey(), raw: body, org: 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &captureStore{got: make(chan []requestprompt.Capture, 1)}
			svc := requestprompt.NewService(store, orgsOn{on: tc.on}, zerolog.Nop())
			Observe(hookContext(svc, tc.principal, tc.raw), tc.org, 9, []byte(tc.raw))
			if got := staged(t, store); got != nil {
				t.Fatalf("staged %+v", got)
			}
		})
	}
}
