package httpapi

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/clisession"
)

// The CLI browser-approval login flow. Create and token are public (the CLI
// holds no credential yet); lookup and approve require the browser user's
// bearer. All four ride the gateway's unauthenticated /auth/* pass-through.
//
//	POST /auth/cli/sessions          {code_challenge, client_name?}
//	GET  /auth/cli/sessions/lookup   ?user_code=XXXX-XXXX          (auth)
//	POST /auth/cli/sessions/approve  {user_code, approve}          (auth)
//	POST /auth/cli/sessions/token    {session_id, code_verifier}

type createCLISessionRequest struct {
	InstallationID string `json:"installation_id,omitempty"`
	OrganizationID int64  `json:"organization_id,omitempty"`
	DefaultTeamID  int64  `json:"default_team_id,omitempty"`
	CodeChallenge  string `json:"code_challenge"`
	ClientName     string `json:"client_name,omitempty"`
}

type approveCLISessionRequest struct {
	OrganizationID int64  `json:"organization_id,omitempty"`
	DefaultTeamID  int64  `json:"default_team_id,omitempty"`
	ReplaceKeyID   string `json:"replace_key_id,omitempty"`
	UserCode       string `json:"user_code"`
	Approve        *bool  `json:"approve"`
}

type claimCLISessionRequest struct {
	SessionID    string `json:"session_id"`
	CodeVerifier string `json:"code_verifier"`
}

const maxCLIClientNameLength = 128

var (
	uuidPattern         = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	codeVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	userCodePattern     = regexp.MustCompile(`^[0-9A-Z]{8}$`)

	// cliSessionCreateLimiter bounds unauthenticated session creation per
	// client IP. Per-replica state is acceptable: the limit exists to stop
	// dumb floods, not to be a precise global quota. ClientIP honors
	// X-Forwarded-For, which an attacker hitting the service can vary — so
	// the per-IP bucket is best-effort and cliSessionGlobalLimiter is the
	// backstop no header game can evade.
	// 30/min also keeps a deployment whose proxy strips XFF (everyone then
	// shares one bucket) usable for a whole team.
	cliSessionCreateLimiter = newRateLimiter(30, time.Minute)
	// cliSessionGlobalLimiter caps total creates per replica per minute.
	// Interactive logins are rare; 120/min is far above any legitimate burst
	// while bounding what a spoofed-XFF flood can insert into the table.
	cliSessionGlobalLimiter = newRateLimiter(120, time.Minute)
)

func handleCLILoginRoutes(c *gin.Context, authz *authorizer, svc *application.CLILoginService) bool {
	if svc == nil {
		return false
	}
	method, path := c.Request.Method, c.Request.URL.Path
	switch {
	case method == http.MethodPost && (path == "/auth/cli/api-keys" || path == "/api/auth/cli/api-keys"):
		handleCreateCLIKey(c, authz, svc)
		return true
	case method == http.MethodPost && (path == "/auth/cli/sessions" || path == "/api/auth/cli/sessions"):
		handleCreateCLISession(c, svc)
		return true
	case method == http.MethodGet && (path == "/auth/cli/sessions/lookup" || path == "/api/auth/cli/sessions/lookup"):
		handleLookupCLISession(c, authz, svc)
		return true
	case method == http.MethodPost && (path == "/auth/cli/sessions/approve" || path == "/api/auth/cli/sessions/approve"):
		handleApproveCLISession(c, authz, svc)
		return true
	case method == http.MethodPost && (path == "/auth/cli/sessions/token" || path == "/api/auth/cli/sessions/token"):
		handleClaimCLISession(c, svc)
		return true
	}
	return false
}

func handleCreateCLISession(c *gin.Context, svc *application.CLILoginService) {
	if !cliSessionCreateLimiter.allow(c.ClientIP()) || !cliSessionGlobalLimiter.allow("global") {
		c.Header("Retry-After", "60")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many login attempts, retry later"})
		return
	}
	var req createCLISessionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if !application.ValidCodeChallenge(req.CodeChallenge) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code_challenge must be a base64url S256 challenge"})
		return
	}
	clientName := strings.TrimSpace(req.ClientName)
	if runes := []rune(clientName); len(runes) > maxCLIClientNameLength {
		// Truncate on a rune boundary: a byte slice can split a multi-byte
		// character and Postgres rejects invalid UTF-8 on insert.
		clientName = string(runes[:maxCLIClientNameLength])
	}
	created, err := svc.Create(c.Request.Context(), req.CodeChallenge, clientName, application.CLICreateOptions{InstallationID: req.InstallationID, OrganizationID: req.OrganizationID, DefaultTeamID: req.DefaultTeamID})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create login session"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"session_id": created.ID,
		"user_code":  clisession.FormatUserCode(created.UserCode),
		"expires_in": int(time.Until(created.ExpiresAt).Seconds()),
		"interval":   svc.PollInterval(),
	})
}

func handleLookupCLISession(c *gin.Context, authz *authorizer, svc *application.CLILoginService) {
	if _, ok := currentUser(c, authz); !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	userCode := clisession.NormalizeUserCode(c.Query("user_code"))
	if !userCodePattern.MatchString(userCode) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_code is required"})
		return
	}
	sess, ok, err := svc.Lookup(c.Request.Context(), userCode)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to look up login session"})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "login code not found or expired"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"user_code":       clisession.FormatUserCode(sess.UserCode),
		"client_name":     sess.ClientName,
		"installation_id": sess.InstallationID,
		"organization_id": sess.OrganizationID,
		"default_team_id": sess.DefaultTeamID,
		"status":          sess.Status,
		"created_at":      sess.CreatedAt,
		"expires_at":      sess.ExpiresAt,
	})
}

func handleApproveCLISession(c *gin.Context, authz *authorizer, svc *application.CLILoginService) {
	if authz == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "account login required"})
		return
	}
	login, valid, loginErr := authz.storeIdentity(c.Request.Context(), c.Request.Header)
	if loginErr != nil || !valid || (login.AuthMethod != "jwt" && login.AuthMethod != "oidc") {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "account login required"})
		return
	}
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	var req approveCLISessionRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Approve == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_code and approve are required"})
		return
	}
	userCode := clisession.NormalizeUserCode(req.UserCode)
	if !userCodePattern.MatchString(userCode) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_code is required"})
		return
	}
	err := svc.Decide(c.Request.Context(), user, userCode, *req.Approve, clisession.Approval{OrganizationID: req.OrganizationID, DefaultTeamID: req.DefaultTeamID, ReplaceKeyID: req.ReplaceKeyID})
	switch {
	case errors.Is(err, clisession.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "login code not found or expired"})
	case errors.Is(err, clisession.ErrNotPending):
		c.JSON(http.StatusConflict, gin.H{"error": "login request already settled"})
	case err != nil:
		writeAPIKeyError(c, err)
	default:
		status := clisession.StatusDenied
		if *req.Approve {
			status = clisession.StatusApproved
		}
		c.JSON(http.StatusOK, gin.H{"status": status})
	}
}

func handleClaimCLISession(c *gin.Context, svc *application.CLILoginService) {
	var req claimCLISessionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if !uuidPattern.MatchString(req.SessionID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session_id is required"})
		return
	}
	if !codeVerifierPattern.MatchString(req.CodeVerifier) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code_verifier is required"})
		return
	}
	claim, err := svc.Claim(c.Request.Context(), req.SessionID, req.CodeVerifier)
	switch {
	case errors.Is(err, application.ErrCLILoginExpired):
		c.JSON(http.StatusOK, gin.H{"status": "expired"})
	case errors.Is(err, clisession.ErrVerifierMismatch):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "code verifier does not match"})
	case err != nil:
		writeAPIKeyError(c, err)
	case claim.Status == clisession.StatusApproved:
		c.JSON(http.StatusOK, gin.H{
			"status": clisession.StatusApproved,
			// No binding deadline is surfaced here: a CLI-minted key is always
			// freshly bound (or freshly pending), never grandfathered, so the
			// field would be dead weight on this response.
			"api_key": apiKeyResponseFromKey(claim.Key.Key, claim.Key.Secret, nil),
			"user": gin.H{
				"id":    strconv.FormatInt(claim.User.ID, 10),
				"email": claim.User.Email,
				"name":  claim.User.Name,
			},
		})
	case claim.Status == clisession.StatusPending:
		c.JSON(http.StatusOK, gin.H{"status": clisession.StatusPending, "interval": svc.PollInterval()})
	default:
		c.JSON(http.StatusOK, gin.H{"status": claim.Status})
	}
}

// rateLimiter is a coarse fixed-window per-key counter. Windows reset lazily
// on access; stale keys are pruned when the map grows past a soft cap so a
// slow scan across many IPs cannot grow it unbounded.
type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	seen   map[string]*rateWindow
}

type rateWindow struct {
	start time.Time
	count int
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, seen: make(map[string]*rateWindow)}
}

func (l *rateLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seen) > 10000 {
		for k, w := range l.seen {
			if now.Sub(w.start) > l.window {
				delete(l.seen, k)
			}
		}
	}
	w, ok := l.seen[key]
	if !ok || now.Sub(w.start) > l.window {
		l.seen[key] = &rateWindow{start: now, count: 1}
		return true
	}
	if w.count >= l.limit {
		return false
	}
	w.count++
	return true
}
