package outcome

import (
	"context"
	"fmt"
)

type Verification struct {
	ExpectedRevision int64  `json:"expected_revision"`
	Status           string `json:"status"`
	RubricVersion    string `json:"rubric_version"`
	Reason           string `json:"reason"`
}
type Verifier interface {
	Verify(context.Context, Actor, int64, Verification) (Outcome, error)
}

// Verify is called only after org.outcomes.verify authorization at the route.
func (s *Service) Verify(ctx context.Context, a Actor, id int64, v Verification) (Outcome, error) {
	if id <= 0 || v.ExpectedRevision < 1 || len(v.RubricVersion) == 0 || len(v.RubricVersion) > 128 || len(v.Reason) == 0 || len(v.Reason) > 512 {
		return Outcome{}, validation(ctx, "verification requires expected revision, rubric and reason", "b8aa52ae-b077-4148-a64d-3390807552d5")
	}
	switch v.Status {
	case "accepted", "rejected", "pending", "reverted":
	default:
		return Outcome{}, validation(ctx, "invalid acceptance status", "bc30e54e-c756-4fe7-a699-de95e4282020")
	}
	repo, ok := s.repo.(Verifier)
	if !ok {
		return Outcome{}, fmt.Errorf("outcome verification repository is unavailable")
	}
	return repo.Verify(ctx, a, id, v)
}
