package environmentreports

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"tokamak/contract/configenv"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
)

const MaxReportBytes = 1 << 20

type Collector struct {
	Service *adminconfig.Service
	Config  *config.Config
	Client  *http.Client
}

func Start(ctx context.Context, service *adminconfig.Service, cfg *config.Config) {
	collector := &Collector{Service: service, Config: cfg, Client: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			collector.Collect(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (collector *Collector) Collect(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	report := configenv.CurrentReport()
	if report == nil || collector.Service == nil || collector.Config == nil {
		return
	}
	if entries, err := collector.Service.List(ctx); err == nil {
		overrides := map[string]string{}
		for _, entry := range entries {
			if entry.Service == "core" && entry.Source == adminconfig.SourceAdmin && !entry.PendingRestart {
				overrides[entry.RuntimeName] = entry.AppliedValue
			}
		}
		report.WithOverrides(overrides)
	}
	_ = collector.Service.SaveEnvironmentReport(ctx, *report, "core", report.Environment)
	for _, peer := range []struct{ service, endpoint, token string }{
		{"auth", strings.TrimRight(collector.Config.AuthServiceURL, "/") + "/api/auth/internal/environment-report", collector.Config.AuthServiceToken},
		{"billing", strings.TrimRight(collector.Config.BillingURL, "/") + "/internal/v1/environment-report", collector.Config.BillingServiceToken},
	} {
		if peer.token == "" || !strings.HasPrefix(peer.endpoint, "http") {
			continue
		}
		peerReport, err := collector.Fetch(ctx, peer.endpoint, peer.token)
		if err == nil {
			_ = collector.Service.SaveEnvironmentReport(ctx, *peerReport, peer.service, report.Environment)
		}
	}
}

func (collector *Collector) Fetch(ctx context.Context, endpoint, token string) (*configenv.Report, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid report endpoint")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := collector.Client.Do(request)
	if err != nil {
		return nil, errors.New("report endpoint unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("report endpoint did not return a report")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, MaxReportBytes+1))
	if err != nil || len(raw) > MaxReportBytes {
		return nil, errors.New("report response exceeds limit")
	}
	var report configenv.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, errors.New("invalid report response")
	}
	return &report, nil
}
