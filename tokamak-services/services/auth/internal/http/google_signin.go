package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/infrastructure/oidc"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

const googleFlowCookie = "tokamak_google_flow"
const googleFlowTTL = 5 * time.Minute

var (
	googleStatePattern     = regexp.MustCompile(`^[a-zA-Z0-9._~-]{32}$`)
	googleChallengePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{43}$`)
	googleVerifierPattern  = regexp.MustCompile(`^[a-zA-Z0-9._~-]{43,128}$`)
	googleStartLimiter     = newRateLimiter(30, time.Minute)
)

type googleSignIn struct {
	provider   googleIdentityProvider
	signingKey [32]byte
}

type googleIdentityProvider interface {
	AuthorizationURL(redirect, state, nonce, challenge string) string
	Exchange(ctx context.Context, redirect, code, verifier, nonce string) (identity.ExternalIdentity, error)
}

func newGoogleSignIn(cfg Config, deps authProxyDeps) (*googleSignIn, error) {
	if cfg.GoogleClientID == "" && cfg.GoogleClientSecret == "" && cfg.GoogleWorkspaceDomain == "" {
		return nil, nil
	}
	if cfg.PasswordDirectory != "local" || deps.passwordSvc == nil || deps.store == nil || deps.tokenSvc == nil || len(cfg.BrowserOrigins) == 0 {
		return nil, errors.New("direct Google sign-in requires local password auth, the auth database, and browser origins")
	}
	provider, err := oidc.NewGoogle(cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.GoogleWorkspaceDomain)
	if err != nil {
		return nil, err
	}
	signingKey := sha256.Sum256([]byte("tokamak-direct-google-flow\x00" + cfg.JWTSecret + "\x00" +
		cfg.GoogleClientID + "\x00" + cfg.GoogleWorkspaceDomain))
	return &googleSignIn{provider: provider, signingKey: signingKey}, nil
}

type googleFlow struct {
	jwt.RegisteredClaims
	Purpose   string `json:"purpose"`
	Origin    string `json:"origin"`
	State     string `json:"state,omitempty"`
	Nonce     string `json:"nonce,omitempty"`
	Challenge string `json:"challenge,omitempty"`
	Email     string `json:"email,omitempty"`
}

func (g *googleSignIn) setFlow(c *gin.Context, flow googleFlow) error {
	flow.Origin = c.GetHeader("Origin")
	flow.ExpiresAt = jwt.NewNumericDate(time.Now().Add(googleFlowTTL))
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, flow).SignedString(g.signingKey[:])
	if err != nil {
		return err
	}
	setGoogleCookie(c, raw, int(googleFlowTTL.Seconds()))
	return nil
}

func setGoogleCookie(c *gin.Context, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{ //nolint:gosec // G124: HttpOnly, SameSite and the request-derived Secure policy are all set
		Name: googleFlowCookie, Value: value, MaxAge: maxAge,
		Path: "/auth/google", HttpOnly: true, Secure: cookiePolicy(c).Secure(), SameSite: http.SameSiteLaxMode,
	})
}

func (g *googleSignIn) readFlow(c *gin.Context, purpose string) (googleFlow, bool) {
	raw, err := c.Cookie(googleFlowCookie)
	if err != nil {
		return googleFlow{}, false
	}
	var flow googleFlow
	parsed, err := jwt.ParseWithClaims(raw, &flow, func(*jwt.Token) (any, error) {
		return g.signingKey[:], nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	return flow, err == nil && parsed.Valid && flow.Purpose == purpose && flow.Origin == c.GetHeader("Origin")
}

func handleGoogleRoutes(c *gin.Context, deps authProxyDeps) bool {
	path := c.Request.URL.Path
	if !strings.HasPrefix(path, "/auth/google/") {
		return false
	}
	credentialCacheHeaders(c)
	g := deps.google
	if g == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Google sign-in is disabled."})
		return true
	}
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", http.MethodPost)
		c.Status(http.StatusMethodNotAllowed)
		return true
	}
	if !sessionOriginAllowed(c, true) {
		return true
	}
	switch path {
	case "/auth/google/start":
		g.start(c)
	case "/auth/google/token":
		g.exchange(c, deps)
	case "/auth/google/link":
		g.link(c, deps)
	default:
		c.Status(http.StatusNotFound)
	}
	return true
}

func (g *googleSignIn) start(c *gin.Context) {
	if !googleStartLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	var req struct {
		State     string `json:"state"`
		Challenge string `json:"code_challenge"`
	}
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !googleStatePattern.MatchString(req.State) || !googleChallengePattern.MatchString(req.Challenge) {
		writePasswordError(c, http.StatusBadRequest, "invalid_request", "Invalid sign-in request.")
		return
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		googleUnavailable(c)
		return
	}
	nonce := base64.RawURLEncoding.EncodeToString(random[:])
	if err := g.setFlow(c, googleFlow{Purpose: "authorize", State: req.State, Nonce: nonce, Challenge: req.Challenge}); err != nil {
		googleUnavailable(c)
		return
	}
	c.JSON(http.StatusOK, gin.H{"authorization_url": g.provider.AuthorizationURL(
		c.GetHeader("Origin")+"/auth/callback", req.State, nonce, req.Challenge)})
}

func (g *googleSignIn) exchange(c *gin.Context, deps authProxyDeps) {
	var req struct {
		Code     string `json:"code"`
		State    string `json:"state"`
		Verifier string `json:"code_verifier"`
	}
	if !bindPasswordRequest(c, &req) {
		return
	}
	flow, ok := g.readFlow(c, "authorize")
	digest := sha256.Sum256([]byte(req.Verifier))
	if !ok || req.State != flow.State || req.Code == "" || !googleVerifierPattern.MatchString(req.Verifier) ||
		base64.RawURLEncoding.EncodeToString(digest[:]) != flow.Challenge {
		googleDenied(c)
		return
	}
	ctx := c.Request.Context()
	credential, err := g.provider.Exchange(ctx, flow.Origin+"/auth/callback", req.Code, req.Verifier, flow.Nonce)
	if err != nil {
		setGoogleCookie(c, "", -1)
		googleDenied(c)
		return
	}
	user, err := deps.store.GoogleUser(ctx, credential)
	if errors.Is(err, authpostgres.ErrGoogleLinkRequired) {
		// Replace the authorization cookie with exactly one link cookie.
		// A deletion and replacement for the same name on one response can
		// leave the browser without proof after it follows the callback.
		err = g.setFlow(c, googleFlow{Purpose: "link", Email: credential.Email,
			RegisteredClaims: jwt.RegisteredClaims{Subject: credential.Subject}})
		if err != nil {
			googleUnavailable(c)
			return
		}
		c.JSON(http.StatusConflict, gin.H{"code": "google_link_required", "email": credential.Email})
		return
	}
	setGoogleCookie(c, "", -1)
	switch {
	case errors.Is(err, authpostgres.ErrGoogleAccount):
		googleDenied(c)
	case err != nil:
		googleUnavailable(c)
	default:
		session, err := deps.tokenSvc.IssueSession(ctx, user)
		if err != nil {
			googleUnavailable(c)
			return
		}
		c.JSON(http.StatusOK, session)
	}
}

func (g *googleSignIn) link(c *gin.Context, deps authProxyDeps) {
	flow, ok := g.readFlow(c, "link")
	if !ok || flow.Subject == "" || flow.Email == "" {
		writePasswordError(c, http.StatusUnauthorized, "google_link_expired", "This Google sign-in has expired. Start Google sign-in again.")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !passwordLoginIPLimiter.allow(c.ClientIP()) || !passwordLoginEmailLimiter.allow(flow.Email) {
		rateLimited(c)
		return
	}
	ctx := c.Request.Context()
	session, err := deps.passwordSvc.Login(ctx, flow.Email, req.Password, c.ClientIP())
	if err != nil {
		writePasswordServiceError(c, err)
		return
	}
	caller, authorized, err := deps.store.IdentityFromBearer(ctx, session.AccessToken)
	id, invalidID := strconv.ParseInt(caller.ID, 10, 64)
	if err == nil && authorized && invalidID == nil && id > 0 {
		err = deps.store.LinkGoogleUser(ctx, identity.ExternalIdentity{Subject: flow.Subject, Email: flow.Email}, id)
		if err == nil {
			setGoogleCookie(c, "", -1)
			writeTokenSet(c, http.StatusOK, session, "")
			return
		}
	}
	_ = deps.tokenSvc.Logout(ctx, session.RefreshToken)
	googleDenied(c)
}

func googleDenied(c *gin.Context) {
	writePasswordError(c, http.StatusUnauthorized, "google_signin_denied", "Google sign-in could not be verified. Use an eligible work account and try again.")
}

func googleUnavailable(c *gin.Context) {
	writePasswordError(c, http.StatusServiceUnavailable, "google_signin_unavailable", "Google sign-in is temporarily unavailable.")
}
