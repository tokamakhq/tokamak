package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/domain/billing"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// SubjectResolver maps a verified gateway identity onto a billing subject.
//
// # Why this is not simply "read a claim"
//
// The canonical carrier is the `tokamak.billing.subject_id` claim of A0 PB-7,
// which A2a/A2b add to the delegation JWT and the gateway minter. B2 stacks on
// B1 + A0 and does NOT include those branches, so the claim is not on
// pkgdelegation.Claims here. Two options were available and both were rejected:
//
//   - adding the field to pkgdelegation.Claims in this PR would collide with
//     A2b, which already adds exactly that field to exactly that struct;
//   - reading the numeric `tokamak.principal.organization_id` claim as the
//     subject is forbidden outright. BS-3: billing MUST NOT store, index, join
//     on, or accept as a wire parameter either numeric org id, because the value
//     is ambiguous between two independently-sequenced tables. PB-8 says the
//     same from the other direction: the numeric claim addresses an RBAC scope,
//     not a payer.
//
// So the resolver reads the subject claim directly out of the ALREADY-VERIFIED
// token payload. That works the moment A2b starts minting it, and becomes a
// one-line swap to `claims.TokamakBillingSubjectID` when that branch lands.
//
// There is NO second path. An earlier version fell back to the BS-12 alias
// resolver on `core_org_numeric_id`, on the reasoning that an alias is the
// sanctioned way to turn an inbound reference into a subject. That was wrong:
// PB-8 forbids the numeric claim in ANY billing decision and reading a wallet is
// one, and an alias resolving an external reference is not a licence to launder
// an identifier the contract forbids as a payer.
//
// So when the claim is absent the answer is 503 `principal_provisioning` — not a
// guess and not a 402. A0 PP-2 fixes that status for a principal whose
// provisioning is incomplete, and AZ-31 forbids conflating it with "buy more
// credits".
type SubjectResolver struct {
	Store billing.Store
}

// billingSubjectClaim is the claim name A0 PB-7 fixes.
const billingSubjectClaim = "tokamak.billing.subject_id"

// Resolve returns the billing subject for the current request.
func (r *SubjectResolver) Resolve(c *gin.Context) (string, error) {
	// The VERIFIED identity is required FIRST, before anything reads the token.
	//
	// subjectFromToken decodes the payload without checking a signature, which is
	// only sound because AcceptGatewayJWT already verified this exact token on
	// this request. That precondition is now asserted rather than inferred from
	// route ordering: without it, mounting GetCredits without the verifier would
	// make this resolver accept a subject from any three-part bearer string.
	if claimsFrom(c) == nil {
		return "", billing.ErrUnavailable("no verified delegation identity on this request")
	}
	if subject := subjectFromToken(c); subject != "" {
		// Validated EXACTLY, with no normalisation. BS-2 makes the subject an
		// opaque, case-sensitive string, so trimming whitespace off a signed claim
		// would mean validating one string and billing another.
		if err := billing.ValidateSubjectID(subject); err != nil {
			return "", billing.ErrInvalidRequest("the delegation token's billing subject is malformed: " + err.Error())
		}
		return subject, nil
	}

	// No canonical claim, no payer. There is deliberately NO fallback to the
	// numeric organization claim.
	//
	// An earlier version resolved it through the BS-12 `core_org_numeric_id`
	// alias, reasoning that an alias is the sanctioned way to turn an inbound
	// reference into a subject. That was wrong. PB-8 says the numeric claim MUST
	// NOT be consumed by ANY billing decision, and reading a wallet is one; BS-3's
	// reason is concrete rather than formal — the value is ambiguous between two
	// independently-sequenced tables, so a divergence between them silently
	// selects a different PAYER and nothing in the schema would detect it. An
	// alias may resolve an external reference; it cannot launder an identifier the
	// contract forbids as a payer.
	//
	// The honest answer is that the binding is missing, which is exactly what PP-2
	// fixes at 503 + Retry-After — never 402, because this is a platform-side gap
	// and not a credit problem (AZ-31).
	return "", &billing.ProtocolError{
		Code:   billing.CodePrincipalProvisioning,
		Status: 503,
		Message: "no billing subject is bound to this principal: the delegation token carries no " +
			billingSubjectClaim + " claim (A0 PB-3/PB-8/PP-2)",
		Rule:      "PP-2",
		Retryable: true,
	}
}

func claimsFrom(c *gin.Context) *pkgdelegation.Claims {
	v, ok := c.Get("delegation.claims")
	if !ok {
		return nil
	}
	claims, ok := v.(*pkgdelegation.Claims)
	if !ok {
		return nil
	}
	return claims
}

// subjectFromToken reads the `tokamak.billing.subject_id` claim out of the JWT
// payload.
//
// It decodes WITHOUT verifying, which is safe here and only here: the
// AcceptGatewayJWT middleware has already verified this exact token's signature,
// issuer, audience, purpose, TTL and revocation on this same request, and it
// aborts before any handler runs when verification fails. The decode below can
// therefore only ever see a payload the verifier accepted.
//
// It exists as a shim, and it is deliberately small: when A2b lands, this
// function is deleted and its one caller reads claims.TokamakBillingSubjectID.
func subjectFromToken(c *gin.Context) string {
	raw, ok := bearerToken(c.Request.Header.Get("Authorization"))
	if !ok {
		return ""
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	subject, _ := claims[billingSubjectClaim].(string)
	// Returned VERBATIM. BS-2 treats the subject as opaque, so normalising it
	// here would mean validating one string and billing another.
	return subject
}

// ProvisionForSubject is the get-or-create entry point an operator or a future
// lifecycle consumer calls. Kept on the resolver so wallet provisioning has one
// home regardless of which source triggered it.
func (r *SubjectResolver) ProvisionForSubject(ctx context.Context, subjectID string) (billing.Wallet, bool, error) {
	return r.Store.ProvisionWallet(ctx, subjectID)
}
