package auth

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/contract/utils/ptr"
	coredomain "tokamak/core/internal/domain"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/user"
	middleware "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

// toContractAppUser copies a domain user into the contract-level type
// that crosses the gateway → core boundary. The two structs are
// field-for-field aligned by design; the duplication is the explicit
// trade contract makes for module independence from the domain tree
// (contract cannot import internal/domain/user once it becomes its own
// Go module — plan §6.1).
func toContractAppUser(usr *user.User) *contract.AppUser {
	if usr == nil {
		return nil
	}
	return &contract.AppUser{
		ID:                usr.ID,
		AuthProvider:      usr.AuthProvider,
		Issuer:            usr.Issuer,
		Subject:           usr.Subject,
		Username:          usr.Username,
		Email:             usr.Email,
		Name:              usr.Name,
		Picture:           usr.Picture,
		LastLoginAt:       usr.LastLoginAt,
		CreatedAt:         usr.CreatedAt,
		UpdatedAt:         usr.UpdatedAt,
	}
}

// fromContractAppUser is the inverse of toContractAppUser. Gateway-side
// callers that need a *user.User (to invoke user.Service methods) read
// the contract value off the context and convert back. Fields stay
// identical, so the round-trip is lossless.
func fromContractAppUser(u *contract.AppUser) *user.User {
	if u == nil {
		return nil
	}
	return &user.User{
		ID:                u.ID,
		AuthProvider:      u.AuthProvider,
		Issuer:            u.Issuer,
		Subject:           u.Subject,
		Username:          u.Username,
		Email:             u.Email,
		Name:              u.Name,
		Picture:           u.Picture,
		LastLoginAt:       u.LastLoginAt,
		CreatedAt:         u.CreatedAt,
		UpdatedAt:         u.UpdatedAt,
	}
}

// GetUserFromContext returns the ensured application user from the request context.
//
// Internally the context stores a *contract.AppUser (the boundary type
// that core handlers read via contract.AppUserFromContext). Gateway
// callers that need a *user.User for domain-service calls get a fresh
// copy from fromContractAppUser; the conversion is field-for-field.
func GetUserFromContext(c *gin.Context) (*user.User, bool) {
	appUsr, ok := contract.AppUserFromContext(c)
	if !ok || appUsr == nil {
		return nil, false
	}
	return fromContractAppUser(appUsr), true
}

func (h *AuthHandler) ensureAppUser() gin.HandlerFunc {
	return func(c *gin.Context) {
		if h.userService == nil {
			c.Next()
			return
		}

		if _, ok := GetUserFromContext(c); ok {
			c.Next()
			return
		}

		// The user_load admission stage, recorded only for an
		// inference request; every exit below is either a refusal or c.Next.
		loadStart := time.Now()
		refused := func() {
			middleware.ObserveAdmissionStage(c, inferencemetrics.AdmissionUserLoad, inferencemetrics.OutcomeRejected, loadStart)
		}

		principal, ok := middleware.PrincipalFromContext(c)
		if !ok {
			responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "authentication required", "5e1d3524-929e-4c7a-9bb7-0a8b74fa6f10")
			refused()
			c.Abort()
			return
		}

		issuer := principal.Issuer
		if issuer == "" {
			issuer = principal.Credentials["issuer"]
		}

		if issuer == "" || principal.Subject == "" {
			responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "invalid user identity", "a6c6d3d0-5ca3-4235-9d54-8c4af3b04d62")
			refused()
			c.Abort()
			return
		}

		// With the legacy auth-compat surface gone, every authenticated
		// principal reaching core is delegation-keyed: our own JWTs
		// (issuer=tokamak) and gateway-minted delegated tokens
		// (issuer=tokamak-gateway, plan §5.4), whose sub claim IS the
		// database user ID. External-IdP tokens never reach core anymore —
		// the gateway exchanges them for a delegation JWT — so any other
		// issuer is rejected outright instead of minting users locally.
		if issuer != "tokamak" && issuer != "tokamak-gateway" {
			h.logger.Error().Str("issuer", issuer).Str("subject", principal.Subject).Msg("unsupported principal issuer reached core")
			responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "unsupported principal issuer", "9d4e2b71-6f3a-4c08-b5d2-1e8a7c0f4b63")
			refused()
			c.Abort()
			return
		}

		var usr *user.User
		var err error
		userIDRaw := numericUserIDSubject(principal)
		userID, parseErr := strconv.ParseUint(userIDRaw, 10, 64)
		if parseErr != nil {
			h.logger.Error().Err(parseErr).Str("subject", principal.Subject).Str("principal_id", principal.ID).Msg("invalid user ID in JWT principal")
			responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, fmt.Sprintf("invalid user ID: %s", userIDRaw), "b3a1e5f0-8c2d-4a1e-9f3b-7d6c8e9a0b1c")
			refused()
			c.Abort()
			return
		}

		usr, err = h.userService.GetByID(c.Request.Context(), uint(userID))
		if err != nil || usr == nil {
			// Self-heal: a gateway-minted delegation carries the
			// auth-service user id as its `sub` plus a vouched email
			// (tokamak.principal.email). A freshly-provisioned auth account
			// has no Core row yet, so FindByID misses. Mirror it into Core
			// under the same id so this and subsequent /v1 calls resolve.
			// We detect a delegation via the "gateway_delegation" auth
			// marker (the domain principal's Issuer is a fallback, not the
			// delegation issuer) and require a user email — Core's own
			// minted tokens and emailless service principals fall through
			// to the 401 below. issuer/subject are provisioning
			// placeholders; email is the meaningful field (see
			// user.Service.ProvisionByID).
			// An agent key arrives as its agent's backing
			// principal, which has no email by design. The gateway signs the
			// agent's id beside it; that, not an email, is what admits it. It
			// is mirrored WITHOUT the person-only post-upsert bootstrap
			// (personal org, team links by email, platform membership).
			if saID := delegatedServiceAccountID(c); saID != "" && principal.Credentials["auth_method"] == "gateway_delegation" && principal.Email == "" {
				provisioned, perr := h.userService.ProvisionServicePrincipalByID(c.Request.Context(), &user.User{
					ID:           uint(userID),
					AuthProvider: "service_account",
					Issuer:       issuer,
					Subject:      strconv.FormatUint(userID, 10),
					Name:         ptr.ToString(delegatedServiceAccountLabel(c, saID)),
				})
				if perr != nil {
					h.logger.Error().Err(perr).Uint64("user_id", userID).Str("service_account_id", saID).Msg("agent principal provisioning failed")
				} else {
					usr, err = provisioned, nil
				}
			}
			if usr == nil && principal.Credentials["auth_method"] == "gateway_delegation" && principal.Email != "" {
				nu := &user.User{
					ID:           uint(userID),
					AuthProvider: string(principal.AuthMethod),
					Issuer:       issuer,
					Subject:      strconv.FormatUint(userID, 10),
					Email:        ptr.ToString(principal.Email),
				}
				if principal.Name != "" {
					nu.Name = ptr.ToString(principal.Name)
				}
				if principal.Username != "" {
					nu.Username = ptr.ToString(principal.Username)
				}
				if provisioned, perr := h.userService.ProvisionByID(c.Request.Context(), nu); perr != nil {
					h.logger.Error().Err(perr).Uint64("user_id", userID).Str("email", principal.Email).Msg("self-heal provisioning failed for delegated user")
				} else {
					usr, err = provisioned, nil
				}
			}
			if usr == nil {
				h.logger.Error().Err(err).Uint64("user_id", userID).Msg("user not found for JWT sub claim")
				responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "user not found", "c4b2f6a1-9d3e-4b2f-a0c4-8e7d6f5a1b2c")
				refused()
				c.Abort()
				return
			}
		}

		// An agent's backing row carries the agent's current name: analytics
		// label its usage with users.name, and an agent can be renamed. A
		// failed rename is logged, never fatal: it is a label.
		if name := delegatedServiceAccountName(c); name != "" {
			if rerr := h.userService.SyncServicePrincipalName(c.Request.Context(), usr, name); rerr != nil {
				h.logger.Warn().Err(rerr).Uint64("user_id", userID).Msg("agent principal rename failed")
			}
		}

		c.Set(appUserContextKey, toContractAppUser(usr))

		// Plan §5.4: enrich the contract.AuthorizedRequest with the
		// resolved numeric users.id so downstream code (specifically
		// the gateway DelegationForwarder.MintForward) can sign tokens
		// whose `sub` claim is the canonical user ID rather than a
		// Keycloak UUID. Without this, mintToolCallAuth produced a
		// token whose subject failed strconv.ParseUint when the
		// inbound auth chain re-validated it on the loopback /v1/mcp
		// hop — the tool call answered "invalid user ID: <uuid>" on every
		// tool prompt.
		if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
			ar.Principal.ID = int64(usr.ID) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
			contract.SetAuthorizedRequest(c, ar)
		}

		// Attach the caller's auth-service permission snapshot so the
		// platform/org standing helpers work on every authenticated
		// request, not just route families that mount the RBAC
		// middlewares explicitly.
		if h.attachSnapshot != nil {
			h.attachSnapshot(c)
		}

		middleware.ObserveAdmissionStage(c, inferencemetrics.AdmissionUserLoad, inferencemetrics.OutcomeOK, loadStart)
		c.Next()
	}
}

func numericUserIDSubject(principal coredomain.Principal) string {
	if principal.Credentials["auth_method"] == "gateway_delegation" {
		if id := strings.TrimSpace(principal.ID); id != "" {
			return id
		}
	}
	return strings.TrimSpace(principal.Subject)
}

// delegatedServiceAccountID is the agent id (sa_…) the gateway signed onto an
// agent key's delegation, or "".
func delegatedServiceAccountID(c *gin.Context) string {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || ar.Principal.Type != contract.PrincipalAPIKey {
		return ""
	}
	return ar.Principal.ServiceAccountID
}

// delegatedServiceAccountName is the agent's display name the gateway signed
// beside its id, or "".
func delegatedServiceAccountName(c *gin.Context) string {
	if delegatedServiceAccountID(c) == "" {
		return ""
	}
	ar, _ := contract.AuthorizedRequestFromContext(c)
	return ar.Principal.ServiceAccountName
}

// delegatedServiceAccountLabel names a newly mirrored agent row: the agent's
// name, or its sa_… id from a gateway that does not sign the name yet.
func delegatedServiceAccountLabel(c *gin.Context, saID string) string {
	if name := delegatedServiceAccountName(c); name != "" {
		return name
	}
	return saID
}
