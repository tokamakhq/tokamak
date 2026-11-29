package adminconfig

import (
	"context"
	"errors"
	"time"
	"tokamak/contract/configenv"
)

type ObservedReport struct {
	Report     configenv.Report `json:"report"`
	ObservedAt time.Time        `json:"observed_at"`
	Stale      bool             `json:"stale"`
}
type EnvironmentRepository interface {
	SaveEnvironmentReport(context.Context, configenv.Report) error
	ListEnvironmentReports(context.Context, string) ([]ObservedReport, error)
}
type PairCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}
type EnvironmentView struct {
	Reports  []ObservedReport `json:"reports"`
	Checks   []PairCheck      `json:"checks"`
	Coverage string           `json:"coverage"`
}

func (service *Service) SaveEnvironmentReport(ctx context.Context, report configenv.Report, owner, band string) error {
	if err := configenv.ValidateReport(&report, owner, band); err != nil {
		return err
	}
	repository, ok := service.repo.(EnvironmentRepository)
	if !ok {
		return errors.New("environment report storage unavailable")
	}
	return repository.SaveEnvironmentReport(ctx, report)
}
func (service *Service) Environment(ctx context.Context, band string) (EnvironmentView, error) {
	view := EnvironmentView{Reports: []ObservedReport{}, Checks: []PairCheck{}, Coverage: "observed-pods-only"}
	repository, ok := service.repo.(EnvironmentRepository)
	if !ok {
		return view, errors.New("environment report storage unavailable")
	}
	reports, err := repository.ListEnvironmentReports(ctx, band)
	if err != nil {
		return view, err
	}
	for _, report := range reports {
		if err := configenv.ValidateReport(&report.Report, report.Report.Service, band); err != nil {
			continue
		}
		report.Stale = time.Since(report.ObservedAt) > time.Hour
		view.Reports = append(view.Reports, report)
	}
	for _, pair := range []struct{ name, sender, receiver string }{
		{"Billing service token", "TOKAMAK_CORE_BILLING_SERVICE_TOKEN", "TOKAMAK_BILLING_INTERNAL_TOKENS"},
		{"Billing operations token", "TOKAMAK_CORE_BILLING_OPS_TOKEN", "TOKAMAK_BILLING_OPS_TOKENS"},
	} {
		view.Checks = append(view.Checks, PairCheck{Name: pair.name, Status: pairStatus(view.Reports, pair.sender, pair.receiver, false)})
	}
	for _, pair := range []struct{ name, current, previous string }{
		{"Provider encryption rotation", "TOKAMAK_CORE_MODEL_PROVIDER_SECRET", "TOKAMAK_CORE_MODEL_PROVIDER_SECRET_PREVIOUS"},
		{"Claude Pool encryption rotation", "TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY", "TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_PREVIOUS"},
		{"Gateway signing rotation", "TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY", "TOKAMAK_GATEWAY_AUTHZ_DELEGATION_NEXT_PRIVATE_KEY"},
	} {
		view.Checks = append(view.Checks, PairCheck{Name: pair.name, Status: pairStatus(view.Reports, pair.current, pair.previous, true)})
	}
	return view, nil
}
func pairStatus(reports []ObservedReport, sender, receiver string, mustDiffer bool) string {
	var senders, receivers [][]string
	for _, observed := range reports {
		if observed.Stale {
			continue
		}
		for _, row := range observed.Report.Rows {
			if row.Name == sender && len(row.Fingerprints) > 0 {
				senders = append(senders, row.Fingerprints)
			}
			if row.Name == receiver && len(row.Fingerprints) > 0 {
				receivers = append(receivers, row.Fingerprints)
			}
		}
	}
	if len(senders) == 0 || len(receivers) == 0 {
		return "unknown"
	}
	for _, sending := range senders {
		for _, accepting := range receivers {
			match := false
			for _, first := range sending {
				for _, second := range accepting {
					match = match || first == second
				}
			}
			if match == mustDiffer {
				return "mismatch"
			}
		}
	}
	return "matches-observed-pods"
}

func ApplyPeerReports(entries []AdminConfigEntry, reports []ObservedReport) {
	for index := range entries {
		entry := &entries[index]
		if entry.Service == "core" || entry.Editable {
			continue
		}
		values := map[string]bool{}
		for _, observed := range reports {
			if observed.Stale || observed.Report.Service != entry.Service {
				continue
			}
			for _, row := range observed.Report.Rows {
				if row.Name == entry.RuntimeName && row.Value != nil && !row.Sensitive {
					values[*row.Value] = true
				}
			}
		}
		entry.Status = ConfigStatus("unobserved")
		if len(values) > 1 {
			entry.Status = ConfigStatus("mixed")
		} else if len(values) == 1 {
			for value := range values {
				entry.ConfigValue, entry.AppliedValue, entry.EnvValue = value, value, value
			}
			entry.Status = ConfigStatus("reported")
		}
	}
}
