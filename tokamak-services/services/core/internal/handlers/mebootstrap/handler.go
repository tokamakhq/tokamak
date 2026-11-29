package mebootstrap

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/orgprovisioning"
	"tokamak/core/internal/domain/persondirectory"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/domain/userbootstrap"
	"tokamak/core/internal/responses"
)

type Handler struct {
	materializer *userbootstrap.Service
	users        *user.Service
	personalOrgs *orgprovisioning.BootstrapService
	// directory appends the login history the platform People page reads.
	// This endpoint is the one place every interactive session passes
	// through, whatever identity provider minted the token, which is why the
	// record is written here rather than in auth.
	directory *persondirectory.Service
}

func NewHandler(materializer *userbootstrap.Service, users *user.Service, personalOrgs *orgprovisioning.BootstrapService, directory *persondirectory.Service) *Handler {
	return &Handler{materializer: materializer, users: users, personalOrgs: personalOrgs, directory: directory}
}

// Bootstrap materializes first-login side effects for the authenticated user.
func (h *Handler) Bootstrap(c *gin.Context) {
	appUser, ok := contract.AppUserFromContext(c)
	ar, hasAuthorizedRequest := contract.AuthorizedRequestFromContext(c)
	if hasAuthorizedRequest && ar.Principal.Type != contract.PrincipalUser {
		responses.HandleNewError(c, platformerrors.ErrorTypeForbidden, "human session required", "c4db3b61-f225-4ead-89c8-46b2fb51a832")
		return
	}
	userID := uint(0)
	if hasAuthorizedRequest && ar.Principal.Type == contract.PrincipalUser && ar.Principal.ID > 0 {
		userID = uint(ar.Principal.ID)
	}
	if userID == 0 && ok && appUser != nil {
		userID = appUser.ID
	}
	if userID == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "authentication required", "4f8df9bf-8311-42f4-9c86-92d4ee10e5f8")
		return
	}
	eligible := hasAuthorizedRequest && ar.Principal.Type == contract.PrincipalUser && ar.Principal.EmailVerified && ar.Principal.OnboardingEligible
	onboardingEligible := eligible

	email, username := bootstrapIdentity(c, appUser)
	if hasAuthorizedRequest {
		email = ar.Principal.Email
		if username == "" {
			username = ar.Principal.Subject
		}
	}
	if h != nil && h.users != nil {
		persisted, err := h.ensureCoreUser(c, userID, email, username)
		if err != nil {
			responses.HandleError(c, err, "failed to provision bootstrap user")
			return
		}
		if persisted != nil {
			appUser = contractUser(persisted)
			contract.SetAppUser(c, appUser)
			_, username = bootstrapIdentity(c, appUser)
		}
	}

	result := userbootstrap.Result{UserID: userID}
	personalStatus := &orgprovisioning.PersonalOrgStatus{State: orgprovisioning.PersonalOrgUnavailable}
	if eligible && h != nil && h.personalOrgs != nil {
		status, err := h.personalOrgs.EnsurePersonalOrg(c.Request.Context(), userID)
		if errors.Is(err, orgprovisioning.ErrOnboardingIneligible) {
			eligible = false
			onboardingEligible = false
		} else if err != nil {
			log.Warn().Err(err).Uint("user_id", userID).
				Msg("[me/bootstrap] personal-org intent unavailable; domain enrollment proceeds")
		} else if status != nil {
			personalStatus = status
		}
	}
	if eligible && h != nil && h.materializer != nil {
		var err error
		result, err = h.materializer.Materialize(c.Request.Context(), userbootstrap.Input{
			UserID:             userID,
			Email:              email,
			Username:           username,
			EmailVerified:      ar.Principal.EmailVerified,
			OnboardingEligible: eligible,
		})
		if err != nil {
			responses.HandleError(c, err, "failed to bootstrap user")
			return
		}
		if result.OrgAutoEnrolled && personalStatus.State == orgprovisioning.PersonalOrgActive {
			personalStatus.State = orgprovisioning.PersonalOrgPending
		}
	}
	if h != nil && h.users != nil {
		_ = h.users.UpdateLastLogin(c.Request.Context(), userID)
	}
	// last_login_at above is an overwrite and keeps no history; this appends
	// one. De-duplicated inside a window by the service, because bootstrap
	// fires on every app load and one row per reload would turn "logins" into
	// a page-view counter. Best-effort on purpose: this is the login path,
	// and a directory write must never be why someone cannot sign in.
	if h != nil && h.directory != nil {
		provider := ""
		if appUser != nil {
			provider = appUser.AuthProvider
		}
		_, _ = h.directory.RecordLogin(c.Request.Context(), persondirectory.RecordLoginInput{
			UserID:     userID,
			Method:     persondirectory.MethodSession,
			Provider:   provider,
			ClientName: c.GetHeader("X-Client-Name"),
			IP:         c.ClientIP(),
			UserAgent:  c.Request.UserAgent(),
		})
	}

	body := gin.H{
		"ok":                  true,
		"user_id":             userID,
		"result":              result,
		"onboarding_eligible": onboardingEligible,
	}
	if onboardingEligible {
		body["personal_org"] = personalStatus
	}
	c.JSON(http.StatusOK, body)
}

func (h *Handler) ensureCoreUser(c *gin.Context, userID uint, email, username string) (*user.User, error) {
	if h == nil || h.users == nil || userID == 0 {
		return nil, nil
	}
	existing, err := h.users.GetByID(c.Request.Context(), userID)
	if err != nil || existing != nil {
		return existing, err
	}
	subject := strconv.FormatUint(uint64(userID), 10)
	nu := &user.User{
		ID:           userID,
		AuthProvider: "jwt",
		Issuer:       "tokamak",
		Subject:      subject,
	}
	if email != "" {
		nu.Email = stringPtr(email)
	}
	if username != "" {
		nu.Username = stringPtr(username)
	}
	return h.users.ProvisionByID(c.Request.Context(), nu)
}

func contractUser(u *user.User) *contract.AppUser {
	if u == nil {
		return nil
	}
	return &contract.AppUser{
		ID:           u.ID,
		AuthProvider: u.AuthProvider,
		Issuer:       u.Issuer,
		Subject:      u.Subject,
		Username:     u.Username,
		Email:        u.Email,
		Name:         u.Name,
		Picture:      u.Picture,
		LastLoginAt:  u.LastLoginAt,
		CreatedAt:    u.CreatedAt,
		UpdatedAt:    u.UpdatedAt,
	}
}

func stringPtr(v string) *string {
	return &v
}

func bootstrapIdentity(c *gin.Context, appUser *contract.AppUser) (string, string) {
	var email, username string
	if appUser != nil {
		if appUser.Email != nil {
			email = *appUser.Email
		}
		if appUser.Username != nil {
			username = *appUser.Username
		}
	}
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		if email == "" {
			email = ar.Principal.Email
		}
		if username == "" {
			username = ar.Principal.Subject
		}
	}
	return email, username
}
