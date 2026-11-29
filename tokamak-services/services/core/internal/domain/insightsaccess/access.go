package insightsaccess

import (
	"context"
	"errors"
	"net/mail"
	"strconv"

	grantaccess "tokamak/contract/insightsaccess"
	"tokamak/core/internal/domain/tokenusage"
)

var (
	ErrForbidden = errors.New("scope_forbidden")
	ErrEmail     = errors.New("email_mismatch")
	ErrNotFound  = errors.New("member_not_found")
	ErrInvalid   = errors.New("invalid_scope")
	ErrFeature   = errors.New("insights_disabled")
)

type Actor struct {
	UserID uint
	Email  string
	Grant  *grantaccess.Grant
}

type Target struct {
	UserEmail string
	// UserEmailGiven reports that the caller supplied UserEmail, even blank.
	UserEmailGiven bool
	OrganizationID int64
	Scope          string
	MemberEmail    string
}

type Members interface {
	MemberByEmail(context.Context, uint, string) (uint, error)
}

type Resolver struct{ members Members }

func NewResolver(members Members) *Resolver { return &Resolver{members: members} }

func (r *Resolver) Resolve(ctx context.Context, actor Actor, target Target, category string) (tokenusage.AnalyticsScope, error) {
	if actor.UserID == 0 || actor.Grant == nil || actor.Grant.ID == "" || actor.Grant.OrganizationID <= 0 {
		return tokenusage.AnalyticsScope{}, ErrForbidden
	}
	if actor.Grant.Service() {
		// An agent has no email and no "self": its reads are the
		// organization or one member, within its token's scopes.
		if target.UserEmail != "" || target.Scope == "self" {
			return tokenusage.AnalyticsScope{}, ErrInvalid
		}
		if target.Scope == "" && category == "" {
			if target.OrganizationID != 0 && target.OrganizationID != actor.Grant.OrganizationID {
				return tokenusage.AnalyticsScope{}, ErrForbidden
			}
			organizationID := uint(actor.Grant.OrganizationID)
			return tokenusage.AnalyticsScope{OrganizationID: &organizationID}, nil
		}
		if target.Scope == "" {
			target.Scope = "organization"
		}
	} else {
		email := grantaccess.NormalizeEmail(target.UserEmail)
		if email == "" && target.UserEmailGiven && !actor.Grant.Delegated() {
			// A person's OAuth grant: a supplied blank email is an
			// assertion that names nobody, not an omission.
			return tokenusage.AnalyticsScope{}, ErrEmail
		}
		if email == "" {
			// A delegated token's caller vouched for the member in the
			// request header, and a person's OAuth grant names its own
			// account: the model need not repeat the email. One it does
			// pass must still be the caller's.
			email = grantaccess.NormalizeEmail(actor.Email)
		}
		parsed, err := mail.ParseAddress(email)
		if err != nil || parsed.Address != email || len(email) > 254 || email != grantaccess.NormalizeEmail(actor.Email) {
			return tokenusage.AnalyticsScope{}, ErrEmail
		}
	}
	if target.OrganizationID != 0 && target.OrganizationID != actor.Grant.OrganizationID {
		return tokenusage.AnalyticsScope{}, ErrForbidden
	}
	if category != "" && !actor.Grant.Allows(category) {
		return tokenusage.AnalyticsScope{}, ErrForbidden
	}
	organizationID := uint(actor.Grant.OrganizationID)
	scope := tokenusage.AnalyticsScope{OrganizationID: &organizationID}
	switch target.Scope {
	case "", "self":
		if target.MemberEmail != "" {
			return scope, ErrInvalid
		}
		scope.UserID = strconv.FormatUint(uint64(actor.UserID), 10)
	case "organization", "member":
		if !actor.Grant.CanReadOrganization(category != grantaccess.UsageRead) {
			return scope, ErrForbidden
		}
		if target.Scope == "organization" {
			if target.MemberEmail != "" {
				return scope, ErrInvalid
			}
			return scope, nil
		}
		memberEmail := grantaccess.NormalizeEmail(target.MemberEmail)
		member, parseErr := mail.ParseAddress(memberEmail)
		if parseErr != nil || member.Address != memberEmail || len(memberEmail) > 254 {
			return scope, ErrInvalid
		}
		userID, err := r.members.MemberByEmail(ctx, organizationID, memberEmail)
		if err != nil {
			return scope, err
		}
		if userID == 0 {
			return scope, ErrNotFound
		}
		scope.UserID = strconv.FormatUint(uint64(userID), 10)
	default:
		return scope, ErrInvalid
	}
	return scope, nil
}
