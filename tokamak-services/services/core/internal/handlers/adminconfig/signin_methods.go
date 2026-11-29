package adminconfig

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/signinsettings"
	"tokamak/core/internal/middleware"
)

// A TYPED surface over how people sign in.
//
// Sign-in is split across two services, and this page is where an operator
// stops needing to know that:
//
//   - Google and Microsoft are Keycloak identity providers. Whether they are
//     ENABLED is the realm's business; what core owns is whether their
//     buttons are DRAWN, which is the hot LOGIN_METHODS setting.
//   - Email and password, sign-in by emailed code and self sign-up are served
//     by tokamak-auth, which keeps its own overrides next to its own data and
//     enforces them on every request.
//
// A save writes whichever halves it touches. The env switches stay the
// defaults and the deployment's configuration stays the ceiling: a method
// whose Keycloak client, SMTP or signing secret is missing is reported as not
// available and cannot be turned on from here. Secrets never pass through.
//
// The one rule this surface adds is that a save may not leave nobody able to
// sign in. It cannot know whether a provider button is backed by a working
// realm, so "at least one method on" is the strongest guard it can honestly
// give; the page says so.

const loginMethodsKey = "LOGIN_METHODS"

// signInConfigStore is the part of the platform settings service this surface
// uses; the interface lets tests drive it without a database.
type signInConfigStore interface {
	GetEntry(ctx context.Context, key string) (*adminconfig.AdminConfigEntry, error)
	UpdateEntry(ctx context.Context, key, value, updatedBy string) (*adminconfig.AdminConfigEntry, error)
	ResetEntry(ctx context.Context, key string) (*adminconfig.AdminConfigEntry, error)
}

type signInMethodDTO struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Kind is "identity_provider" (a Keycloak-brokered button) or "tokamak"
	// (served by tokamak-auth).
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
	// Available reports whether the switch can be turned on here. A Tokamak
	// method the deployment cannot serve is not available; Reason says what
	// is missing.
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// Source is "console" when an admin override is in force, "env" when the
	// deployment's own setting is.
	Source         string `json:"source"`
	DefaultEnabled bool   `json:"default_enabled"`
	Note           string `json:"note,omitempty"`
}

type signInMethodsResponse struct {
	Methods    []signInMethodDTO `json:"methods"`
	SelfSignup signInMethodDTO   `json:"self_signup"`
	// AuthReachable is false when the auth service did not answer; the
	// Tokamak methods are then shown as unavailable rather than guessed.
	AuthReachable bool `json:"auth_reachable"`
	// Hot reports whether a save applies without a restart, read from the
	// registry rather than asserted.
	Hot bool `json:"hot"`
}

// signInView is everything the response and the planner need.
type signInView struct {
	google, microsoft               bool
	defaultGoogle, defaultMicrosoft bool
	idpOverridden                   bool
	auth                            signinsettings.State
	authOK                          bool
}

const idpNote = "Enabled with the identity provider itself. This only shows or hides the button."

func (v signInView) response(hot bool) signInMethodsResponse {
	source := func(key string) string {
		if _, ok := v.auth.Overrides[key]; ok {
			return "console"
		}
		return "env"
	}
	idpSource := "env"
	if v.idpOverridden {
		idpSource = "console"
	}
	tokamak := func(id, label, key string, enabled, def bool) signInMethodDTO {
		dto := signInMethodDTO{ID: id, Label: label, Kind: "tokamak", Enabled: v.authOK && enabled, DefaultEnabled: def, Source: source(key)}
		dto.Available = v.authOK && v.auth.Capable.Get(key)
		switch {
		case !v.authOK:
			dto.Reason = "The auth service did not answer."
			dto.Source = "env"
		case !dto.Available:
			dto.Reason = v.auth.NotConfigured[key]
		}
		return dto
	}
	resp := signInMethodsResponse{
		Methods: []signInMethodDTO{
			{ID: "google", Label: "Google", Kind: "identity_provider", Enabled: v.google, Available: true, Source: idpSource, DefaultEnabled: v.defaultGoogle, Note: idpNote},
			{ID: "microsoft", Label: "Microsoft", Kind: "identity_provider", Enabled: v.microsoft, Available: true, Source: idpSource, DefaultEnabled: v.defaultMicrosoft, Note: idpNote},
			tokamak("password", "Email and password", "password", v.auth.Effective.Password, v.auth.Defaults.Password),
			tokamak("email_code", "Emailed sign-in code", "email_code", v.auth.Effective.EmailCode, v.auth.Defaults.EmailCode),
		},
		SelfSignup:    tokamak("self_signup", "Let new people create an account", "self_signup", v.auth.Effective.SelfSignup, v.auth.Defaults.SelfSignup),
		AuthReachable: v.authOK,
		Hot:           hot,
	}
	return resp
}

// signInChange is a partial update: a nil field is left alone.
type signInChange struct {
	Google     *bool `json:"google"`
	Microsoft  *bool `json:"microsoft"`
	Password   *bool `json:"password"`
	EmailCode  *bool `json:"email_code"`
	SelfSignup *bool `json:"self_signup"`
}

func (c signInChange) none() bool {
	return c.Google == nil && c.Microsoft == nil && c.Password == nil && c.EmailCode == nil && c.SelfSignup == nil
}

// signInRefusal is a save the planner will not make.
type signInRefusal struct {
	Status  int
	Code    string
	Message string
	Setting string
	Reason  string
}

func (r *signInRefusal) Error() string { return r.Code + ": " + r.Message }

// signInPlan is what a save will write.
type signInPlan struct {
	// IdpChanged and IdpValue are the new LOGIN_METHODS value, when it moves.
	IdpChanged bool
	IdpValue   string
	// Auth holds the Tokamak switches whose value actually changes.
	Auth map[string]bool
}

func pick(change *bool, current bool) bool {
	if change != nil {
		return *change
	}
	return current
}

// planSignInChange decides what a save writes, or why it will not.
func planSignInChange(v signInView, ch signInChange) (signInPlan, *signInRefusal) {
	if ch.none() {
		return signInPlan{}, &signInRefusal{Status: http.StatusBadRequest, Code: "invalid_request", Message: "Nothing to change."}
	}
	tokamak := []struct {
		key     string
		change  *bool
		current bool
	}{
		{"password", ch.Password, v.auth.Effective.Password},
		{"email_code", ch.EmailCode, v.auth.Effective.EmailCode},
		{"self_signup", ch.SelfSignup, v.auth.Effective.SelfSignup},
	}
	plan := signInPlan{Auth: map[string]bool{}}
	for _, t := range tokamak {
		if t.change == nil {
			continue
		}
		if !v.authOK {
			return signInPlan{}, &signInRefusal{Status: http.StatusBadGateway, Code: "auth_unavailable",
				Message: "The auth service did not answer, so email sign-in settings cannot be changed right now.", Setting: t.key}
		}
		// Turning a method off is always allowed. Turning one on needs the
		// deployment to be able to serve it.
		if *t.change && !v.auth.Capable.Get(t.key) {
			return signInPlan{}, &signInRefusal{Status: http.StatusConflict, Code: "not_configured",
				Message: "This sign-in method is not configured on this deployment.", Setting: t.key, Reason: v.auth.NotConfigured[t.key]}
		}
		if *t.change != t.current {
			plan.Auth[t.key] = *t.change
		}
	}

	google, microsoft := pick(ch.Google, v.google), pick(ch.Microsoft, v.microsoft)
	password := v.authOK && pick(ch.Password, v.auth.Effective.Password)
	code := v.authOK && pick(ch.EmailCode, v.auth.Effective.EmailCode)
	if !google && !microsoft && !password && !code {
		return signInPlan{}, &signInRefusal{Status: http.StatusConflict, Code: "no_sign_in_method",
			Message: "At least one sign-in method must stay on, or nobody could sign in."}
	}

	if google != v.google || microsoft != v.microsoft {
		plan.IdpChanged = true
		plan.IdpValue = loginMethodsValue(google, microsoft)
	}
	return plan, nil
}

// loginMethodsValue renders the provider buttons as a LOGIN_METHODS value.
func loginMethodsValue(google, microsoft bool) string {
	switch {
	case google && microsoft:
		return "google,microsoft"
	case google:
		return "google"
	case microsoft:
		return "microsoft"
	}
	return config.LoginMethodsNone
}

// providerButtons reads which buttons a LOGIN_METHODS value draws.
func providerButtons(value string) (google, microsoft bool) {
	methods, err := config.ParseLoginMethods(value)
	if err != nil {
		return true, false
	}
	return buttonsOf(methods)
}

// buttonsOf reads which buttons a resolved LOGIN_METHODS list draws. A nil
// list is the unset default, Google.
func buttonsOf(methods []string) (google, microsoft bool) {
	if methods == nil {
		return true, false
	}
	for _, m := range methods {
		switch m {
		case "google":
			google = true
		case "microsoft":
			microsoft = true
		}
	}
	return google, microsoft
}

func (h *Handler) signInView(c *gin.Context) (signInView, error) {
	ctx := c.Request.Context()
	var v signInView
	// The buttons in force are what /v1/auth-config serves: the runtime
	// snapshot. The stored row is NOT that value. A setting that was never
	// overridden may have no row at all, which means "the environment
	// decides", so the row is consulted only to learn whether an override
	// exists.
	v.google, v.microsoft = buttonsOf(h.loginMethods())
	if entry, err := h.configStore.GetEntry(ctx, loginMethodsKey); err == nil && entry != nil && entry.Source == adminconfig.SourceAdmin {
		v.idpOverridden = true
	}
	baseline := h.cfg
	if p := config.Pristine(); p != nil {
		baseline = p
	}
	if baseline != nil {
		v.defaultGoogle, v.defaultMicrosoft = buttonsOf(baseline.LoginMethods)
	}
	if h.signIn != nil {
		if state, err := h.signIn.Get(ctx); err == nil {
			v.auth, v.authOK = state, true
		} else {
			h.logger.Warn().Err(err).Msg("sign-in methods: auth service did not answer")
		}
	}
	return v, nil
}

// loginMethods is the provider list in force: the live snapshot when one is
// published, otherwise the boot configuration.
func (h *Handler) loginMethods() []string {
	if rt := config.Runtime(); rt != nil && rt.LoginMethods != nil {
		return rt.LoginMethods
	}
	if h.cfg != nil {
		return h.cfg.LoginMethods
	}
	return nil
}

func signInHot() bool {
	return adminconfig.RegistryMap[loginMethodsKey].Reload == adminconfig.ReloadHot
}

// GetSignInMethods returns every sign-in method with its state.
func (h *Handler) GetSignInMethods(c *gin.Context) {
	v, err := h.signInView(c)
	if err != nil {
		h.respondError(c, err, "failed to read the sign-in methods")
		return
	}
	c.JSON(http.StatusOK, v.response(signInHot()))
}

// UpdateSignInMethods changes some of the switches; the rest are left alone.
func (h *Handler) UpdateSignInMethods(c *gin.Context) {
	var ch signInChange
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ch); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body", "code": "invalid_request"})
		return
	}
	v, err := h.signInView(c)
	if err != nil {
		h.respondError(c, err, "failed to read the sign-in methods")
		return
	}
	plan, refusal := planSignInChange(v, ch)
	if refusal != nil {
		h.logSignInAudit(c, "update_sign_in_methods", nil, refusal, refusal.Status)
		writeSignInRefusal(c, refusal)
		return
	}

	ctx := c.Request.Context()
	by := h.updatedBy(c)
	changed := map[string]bool{}
	previous := copyOverrides(v.auth.Overrides)
	// The auth half first: it is the one that can refuse for configuration
	// reasons, and nothing has been written yet if it does.
	if len(plan.Auth) > 0 {
		if _, err := h.signIn.Put(ctx, plan.Auth, by); err != nil {
			refusal := authRefusal(err)
			h.logSignInAudit(c, "update_sign_in_methods", nil, refusal, refusal.Status)
			writeSignInRefusal(c, refusal)
			return
		}
		for k, val := range plan.Auth {
			changed[k] = val
		}
	}
	if plan.IdpChanged {
		if _, err := h.configStore.UpdateEntry(ctx, loginMethodsKey, plan.IdpValue, by); err != nil {
			// The auth half is already applied. Put it back, so a failed save
			// never leaves a mixed configuration (for example password off
			// while the provider list is unchanged, which could lock people
			// out).
			if rbErr := h.restoreAuthOverrides(ctx, previous, mapKeys(plan.Auth), by); rbErr != nil {
				h.logger.Error().Err(rbErr).Msg("sign-in methods: could not roll back the email switches after a failed save")
				h.logSignInAudit(c, "update_sign_in_methods", changed, err, http.StatusInternalServerError)
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "The save failed part-way and the email switches could not be put back. Reload the page to see what is in force.",
					"code":  "partial_save",
				})
				return
			}
			h.logSignInAudit(c, "update_sign_in_methods", nil, err, errorStatus(err))
			h.respondError(c, err, "failed to update the sign-in buttons")
			return
		}
		google, microsoft := providerButtons(plan.IdpValue)
		changed["google"], changed["microsoft"] = google, microsoft
	}
	h.logSignInAudit(c, "update_sign_in_methods", changed, nil, http.StatusOK)

	v, err = h.signInView(c)
	if err != nil {
		h.respondError(c, err, "failed to read the sign-in methods")
		return
	}
	c.JSON(http.StatusOK, v.response(signInHot()))
}

// ResetSignInMethods removes every console override, so each switch returns to
// the deployment's own setting.
func (h *Handler) ResetSignInMethods(c *gin.Context) {
	ctx := c.Request.Context()
	by := h.updatedBy(c)
	var previous map[string]bool
	if h.signIn != nil {
		// Remember what is overridden so a failure below can put it back.
		// Not being able to read it is not a reason to refuse: the reset
		// below fails first if the auth service is really unreachable.
		if state, err := h.signIn.Get(ctx); err == nil {
			previous = copyOverrides(state.Overrides)
		}
		// Auth first, and stop if it refuses: nothing has changed yet, so
		// the answer is simply "not reset".
		if _, err := h.signIn.Reset(ctx); err != nil {
			refusal := authRefusal(err)
			h.logSignInAudit(c, "reset_sign_in_methods", nil, refusal, refusal.Status)
			writeSignInRefusal(c, refusal)
			return
		}
	}
	if _, idpErr := h.configStore.ResetEntry(ctx, loginMethodsKey); idpErr != nil {
		if rbErr := h.restoreAuthOverrides(ctx, previous, mapKeys(previous), by); rbErr != nil {
			h.logger.Error().Err(rbErr).Msg("sign-in methods: could not restore the email switches after a failed reset")
			h.logSignInAudit(c, "reset_sign_in_methods", nil, idpErr, http.StatusInternalServerError)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "The reset failed part-way and the email switches could not be put back. Reload the page to see what is in force.",
				"code":  "partial_save",
			})
			return
		}
		h.logSignInAudit(c, "reset_sign_in_methods", nil, idpErr, errorStatus(idpErr))
		h.respondError(c, idpErr, "failed to reset the sign-in buttons")
		return
	}
	h.logSignInAudit(c, "reset_sign_in_methods", nil, nil, http.StatusOK)
	v, err := h.signInView(c)
	if err != nil {
		h.respondError(c, err, "failed to read the sign-in methods")
		return
	}
	c.JSON(http.StatusOK, v.response(signInHot()))
}

// restoreAuthOverrides puts the named switches back to what they were: those
// that had an override get it back, those that had none lose the one just
// written.
func (h *Handler) restoreAuthOverrides(ctx context.Context, previous map[string]bool, keys []string, by string) error {
	if h.signIn == nil || len(keys) == 0 {
		return nil
	}
	puts := map[string]bool{}
	var clears []string
	for _, k := range keys {
		if val, ok := previous[k]; ok {
			puts[k] = val
		} else {
			clears = append(clears, k)
		}
	}
	if len(puts) > 0 {
		if _, err := h.signIn.Put(ctx, puts, by); err != nil {
			return err
		}
	}
	if len(clears) > 0 {
		if _, err := h.signIn.Reset(ctx, clears...); err != nil {
			return err
		}
	}
	return nil
}

func mapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func copyOverrides(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// authRefusal turns an error from the auth service into the answer the
// console shows: the service's own refusals keep their code, and anything else
// is an unreachable service.
func authRefusal(err error) *signInRefusal {
	var se *signinsettings.Error
	if errors.As(err, &se) && (se.Status == http.StatusConflict || se.Status == http.StatusBadRequest) {
		return &signInRefusal{Status: se.Status, Code: se.Code, Message: se.Message, Reason: se.Reason}
	}
	return &signInRefusal{Status: http.StatusBadGateway, Code: "auth_unavailable",
		Message: "The auth service did not accept the change. Nothing was saved there."}
}

func writeSignInRefusal(c *gin.Context, r *signInRefusal) {
	body := gin.H{"error": r.Message, "code": r.Code}
	if r.Setting != "" {
		body["setting"] = r.Setting
	}
	if r.Reason != "" {
		body["reason"] = r.Reason
	}
	c.JSON(r.Status, body)
}

// logSignInAudit records which switches changed and their new on/off value.
// The values are booleans, so unlike a free-text setting there is nothing in
// them that could be a pasted secret.
func (h *Handler) logSignInAudit(c *gin.Context, action string, changed map[string]bool, err error, status int) {
	if h.audit == nil {
		return
	}
	var payload any
	if len(changed) > 0 {
		payload = changed
	}
	principal, _ := middlewares.PrincipalFromContext(c)
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{
		AdminUserID: principal.ID,
		AdminEmail:  principal.Email,
		Action:      action,
		Resource:    "platform_setting",
		ResourceID:  "SIGN_IN_METHODS",
		Payload:     payload,
		StatusCode:  status,
		IPAddress:   c.ClientIP(),
		UserAgent:   c.Request.UserAgent(),
		Error:       err,
	})
}
