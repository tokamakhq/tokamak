package domainmapping

import (
	"context"
	"fmt"
	"strings"

	"tokamak/contract/utils/platformerrors"
)

// Repository defines the persistence interface for domain mappings.
type Repository interface {
	Create(ctx context.Context, m *DomainMapping) (*DomainMapping, error)
	Delete(ctx context.Context, id uint) error
	List(ctx context.Context) ([]*DomainMapping, error)
	FindBySourceDomain(ctx context.Context, sourceDomain string) (*DomainMapping, error)
	FindMappedDomains(ctx context.Context, domain string) ([]string, error)
}

// Service provides domain operations for domain mappings.
type Service struct {
	repo Repository
}

// NewService creates a new domain mapping Service.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// Create validates and persists a new domain mapping.
// Both domains are normalized to lowercase. Duplicate source domains and circular
// mappings (A→B when B→A already exists) are rejected.
func (s *Service) Create(ctx context.Context, sourceDomain, targetDomain string, createdByUserID uint) (*DomainMapping, error) {
	sourceDomain = strings.ToLower(strings.TrimSpace(sourceDomain))
	targetDomain = strings.ToLower(strings.TrimSpace(targetDomain))

	if err := validateDomain(sourceDomain); err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"invalid source domain: "+err.Error(),
			nil,
			"a1b2c3d4-0001-4000-8000-000000000001")
	}
	if err := validateDomain(targetDomain); err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"invalid target domain: "+err.Error(),
			nil,
			"a1b2c3d4-0001-4000-8000-000000000002")
	}

	if sourceDomain == targetDomain {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"source and target domains must be different",
			nil,
			"a1b2c3d4-0001-4000-8000-000000000003")
	}

	// Check for duplicate source domain.
	if _, err := s.repo.FindBySourceDomain(ctx, sourceDomain); err == nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeConflict,
			fmt.Sprintf("a mapping for source domain %q already exists", sourceDomain),
			nil,
			"a1b2c3d4-0001-4000-8000-000000000004")
	}

	// Check for circular mapping: reject B→A if A→B already exists.
	if existing, err := s.repo.FindBySourceDomain(ctx, targetDomain); err == nil {
		if existing.TargetDomain == sourceDomain {
			return nil, platformerrors.NewError(ctx,
				platformerrors.LayerDomain,
				platformerrors.ErrorTypeValidation,
				fmt.Sprintf("circular mapping detected: %s → %s already exists", targetDomain, sourceDomain),
				nil,
				"a1b2c3d4-0001-4000-8000-000000000005")
		}
	}

	m := &DomainMapping{
		SourceDomain:    sourceDomain,
		TargetDomain:    targetDomain,
		CreatedByUserID: createdByUserID,
	}
	return s.repo.Create(ctx, m)
}

// Delete removes a domain mapping by ID.
func (s *Service) Delete(ctx context.Context, id uint) error {
	return s.repo.Delete(ctx, id)
}

// List returns all domain mappings.
func (s *Service) List(ctx context.Context) ([]*DomainMapping, error) {
	return s.repo.List(ctx)
}

// FindMappedDomains returns all domains mapped to/from the given domain.
func (s *Service) FindMappedDomains(ctx context.Context, domain string) ([]string, error) {
	return s.repo.FindMappedDomains(ctx, strings.ToLower(strings.TrimSpace(domain)))
}

// validateDomain checks that a domain is non-empty, contains no @, and has a dot.
func validateDomain(domain string) error {
	if domain == "" {
		return fmt.Errorf("domain must not be empty")
	}
	if strings.Contains(domain, "@") {
		return fmt.Errorf("domain must not contain @")
	}
	if !strings.Contains(domain, ".") {
		return fmt.Errorf("domain must contain a dot")
	}
	if strings.ContainsAny(domain, " \t\r\n") {
		return fmt.Errorf("domain must not contain whitespace")
	}
	return nil
}
