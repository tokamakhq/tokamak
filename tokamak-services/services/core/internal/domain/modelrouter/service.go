package modelrouter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
)

// Repository stores routing policies: at most one platform default
// (OrganizationID nil) and one per organization.
type Repository interface {
	// Get returns the policy for an organization, or the platform default
	// when organizationID is nil; (nil, nil) when there is none.
	Get(ctx context.Context, organizationID *uint) (*Policy, error)
	List(ctx context.Context) ([]*Policy, error)
	// Upsert creates or replaces the row for p.OrganizationID, advancing its
	// version, and returns the stored policy.
	Upsert(ctx context.Context, p *Policy) (*Policy, error)
	// Delete removes an organization's override; false when there was none.
	Delete(ctx context.Context, organizationID uint) (bool, error)
}

// Catalog answers which provider kind serves a catalog id, so a policy can be
// checked before it is saved: the classifier must be a System One model, and
// no candidate may be one (Jev does not generate text).
type Catalog interface {
	// ProviderKind reports the kind of the provider that would serve the id,
	// and false when no provider model carries it.
	ProviderKind(ctx context.Context, modelPublicID string) (domainmodel.ProviderKind, bool, error)
}

// effectiveCacheTTL bounds how long a replica keeps serving a policy another
// replica changed. Writes on this replica purge immediately.
const effectiveCacheTTL = 15 * time.Second

// Service reads and writes routing policies.
type Service struct {
	repo      Repository
	catalog   Catalog
	effective *ttlCache[uint, *Policy]
}

// NewService builds the policy service. catalog may be nil, which skips the
// catalog checks (tests).
func NewService(repo Repository, catalog Catalog) *Service {
	return &Service{repo: repo, catalog: catalog, effective: newTTLCache[uint, *Policy](4096, effectiveCacheTTL, nil)}
}

// Effective returns the policy that governs an organization: its own row when
// it has one, otherwise the platform default; nil when neither exists.
// organizationID 0 (a principal with no organization) gets the default.
func (s *Service) Effective(ctx context.Context, organizationID uint) (*Policy, error) {
	if p, ok := s.effective.get(organizationID); ok {
		return p, nil
	}
	var p *Policy
	var err error
	if organizationID != 0 {
		id := organizationID
		if p, err = s.repo.Get(ctx, &id); err != nil {
			return nil, err
		}
	}
	if p == nil {
		if p, err = s.repo.Get(ctx, nil); err != nil {
			return nil, err
		}
	}
	s.effective.put(organizationID, p)
	return p, nil
}

// Get returns one stored row (nil organizationID = platform default), or nil.
func (s *Service) Get(ctx context.Context, organizationID *uint) (*Policy, error) {
	return s.repo.Get(ctx, organizationID)
}

// List returns every stored policy.
func (s *Service) List(ctx context.Context) ([]*Policy, error) {
	return s.repo.List(ctx)
}

// Save validates and stores a policy for p.OrganizationID (nil = platform
// default).
func (s *Service) Save(ctx context.Context, p *Policy) (*Policy, error) {
	if p == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"policy is required", nil, "5b1f0e6a-2c7d-4e83-9a41-7d0c3b8e2f10")
	}
	if err := s.Check(ctx, p); err != nil {
		return nil, err
	}
	saved, err := s.repo.Upsert(ctx, p)
	if err != nil {
		return nil, err
	}
	s.effective.purge()
	return saved, nil
}

// Delete removes an organization's override so the platform default governs
// it again.
func (s *Service) Delete(ctx context.Context, organizationID uint) error {
	removed, err := s.repo.Delete(ctx, organizationID)
	if err != nil {
		return err
	}
	s.effective.purge()
	if !removed {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
			"the organization has no routing policy of its own", nil, "5b1f0e6a-2c7d-4e83-9a41-7d0c3b8e2f11")
	}
	return nil
}

// Check normalizes a policy and validates it, including against the catalog.
// Previews run a draft through it too, so a draft that could not be saved is
// not previewed as if it worked.
func (s *Service) Check(ctx context.Context, p *Policy) error {
	p.Normalize()
	if err := p.Validate(); err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			err.Error(), err, "5b1f0e6a-2c7d-4e83-9a41-7d0c3b8e2f12")
	}
	if s.catalog == nil {
		return nil
	}
	kind, found, err := s.catalog.ProviderKind(ctx, p.ClassifierModel)
	if err != nil {
		return err
	}
	if !found {
		return validation(ctx, fmt.Sprintf("classifier_model %q is not in the catalog; register a Jev (TypeSafe) provider first", p.ClassifierModel))
	}
	if kind != domainmodel.ProviderJev {
		return validation(ctx, fmt.Sprintf("classifier_model %q is served by a %q provider; the classifier must be a Jev (TypeSafe) System One model", p.ClassifierModel, kind))
	}
	for _, t := range p.Tiers {
		for _, m := range t.Models {
			kind, found, err := s.catalog.ProviderKind(ctx, m)
			if err != nil {
				return err
			}
			if !found {
				return validation(ctx, fmt.Sprintf("tier %q: model %q is not in the catalog", t.Name, m))
			}
			if kind == domainmodel.ProviderJev {
				return validation(ctx, fmt.Sprintf("tier %q: %q is a System One classifier and cannot serve a generation", t.Name, m))
			}
		}
	}
	return nil
}

func validation(ctx context.Context, msg string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
		msg, errors.New(msg), "5b1f0e6a-2c7d-4e83-9a41-7d0c3b8e2f13")
}
