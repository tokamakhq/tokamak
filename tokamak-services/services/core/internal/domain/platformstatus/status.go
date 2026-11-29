// Package platformstatus answers "what does this deployment run, and does it
// run correctly?" for every optional feature and integration of Tokamak.
//
// It is a read-only view over evidence other parts of core already collect:
// the environment reports every service publishes (adminconfig), a handful of
// live probes and catalog counts. Evaluate is a pure function of that
// evidence, so a status can be explained from its inputs and tested without a
// network. Nothing here is authorization, admission or billing evidence.
package platformstatus

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/domain/adminconfig"
)

// Status is a feature's (or the deployment's) overall state.
type Status string

const (
	StatusOperational   Status = "operational"   // enabled, configured, every check passes
	StatusDegraded      Status = "degraded"      // works, with a warning worth reading
	StatusUnknown       Status = "unknown"       // evidence is missing (no fresh report, probe skipped)
	StatusMisconfigured Status = "misconfigured" // enabled but a required setting is missing or wrong
	StatusFailing       Status = "failing"       // configured, but a live check fails
	StatusDisabled      Status = "disabled"      // switched off in this deployment
)

// severity orders statuses for "worst of": disabled never wins.
var severity = map[Status]int{
	StatusDisabled: 0, StatusOperational: 1, StatusUnknown: 2,
	StatusDegraded: 3, StatusMisconfigured: 4, StatusFailing: 5,
}

// Worst returns the most severe of the given statuses (operational for none).
func Worst(statuses ...Status) Status {
	worst := StatusOperational
	for _, status := range statuses {
		if status != StatusDisabled && severity[status] > severity[worst] {
			worst = status
		}
	}
	return worst
}

// Tri is a yes/no answer that may not be known.
type Tri string

const (
	Yes     Tri = "yes"
	No      Tri = "no"
	Unknown Tri = "unknown"
)

// Level is one check's outcome.
type Level string

const (
	LevelOK      Level = "ok"
	LevelInfo    Level = "info"
	LevelWarn    Level = "warn"
	LevelUnknown Level = "unknown"
	LevelFail    Level = "fail"
)

// CheckKind separates "is it configured" from "does it work".
type CheckKind string

const (
	KindConfig CheckKind = "config" // a setting is present / valid
	KindLive   CheckKind = "live"   // a probe, a peer comparison or stored state
)

// Check is one piece of evidence behind a feature's status.
type Check struct {
	Name   string    `json:"name"`
	Kind   CheckKind `json:"kind"`
	Level  Level     `json:"level"`
	Detail string    `json:"detail,omitempty"`
}

// Feature is one row of the status page.
type Feature struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Group       string   `json:"group"`
	Description string   `json:"description"`
	Services    []string `json:"services"`
	Enabled     Tri      `json:"enabled"`
	Configured  Tri      `json:"configured"`
	Correct     Tri      `json:"correct"`
	Status      Status   `json:"status"`
	Summary     string   `json:"summary"`
	Checks      []Check  `json:"checks"`
	// Settings are the runtime setting names the feature reads, so the
	// console can link to them in the environment view.
	Settings []string `json:"settings"`
}

// Probe is the result of one live call made while collecting.
type Probe struct {
	// Skipped means the probe had no target (e.g. no URL configured).
	Skipped   bool   `json:"skipped"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
}

// Probe names the collector fills.
const (
	ProbeCoreDatabase = "core.database"
	ProbeAuthReady    = "auth.readyz"
	ProbeBillingReady = "billing.readyz"
	ProbeGatewayJWKS  = "gateway.jwks"
	ProbeOIDCJWKS     = "oidc.jwks"
)

// CatalogCounts summarises the routable catalog.
type CatalogCounts struct {
	ActiveProviders      int64 `json:"active_providers"`
	Providers            int64 `json:"providers"`
	ActiveProviderModels int64 `json:"active_provider_models"`
}

// SignIn mirrors the auth service's sign-in switches (signinsettings.State).
type SignIn struct {
	Effective     map[string]bool
	Capable       map[string]bool
	NotConfigured map[string]string
}

// Inputs is all the evidence Evaluate reads.
type Inputs struct {
	Environment string
	Now         time.Time
	// Reports are the observed environment reports of every service.
	Reports []adminconfig.ObservedReport
	// Pairs are adminconfig's cross-service secret comparisons, by name.
	Pairs  map[string]string
	Probes map[string]Probe
	// ReportsError is set when the stored reports could not be read at all,
	// so "no report" means the read failed, not that services are silent.
	ReportsError string
	// Catalog, SignIn and OpenBreakers are nil when they could not be read.
	Catalog      *CatalogCounts
	SignIn       *SignIn
	OpenBreakers *int64
}

// ServiceStatus summarises one service binary.
type ServiceStatus struct {
	Service string `json:"service"`
	Status  Status `json:"status"`
	// Pods reported in the last few minutes; StalePods have gone quiet
	// (restarted away, scaled down or unable to report).
	Pods          int        `json:"pods"`
	StalePods     int        `json:"stale_pods"`
	ImageVersions []string   `json:"image_versions"`
	Profile       string     `json:"profile"`
	LastReportAt  *time.Time `json:"last_report_at,omitempty"`
	Probe         *Probe     `json:"probe,omitempty"`
	Detail        string     `json:"detail"`
}

// Snapshot is the full platform-admin view.
type Snapshot struct {
	Environment string          `json:"environment"`
	GeneratedAt time.Time       `json:"generated_at"`
	Status      Status          `json:"status"`
	Counts      map[Status]int  `json:"counts"`
	Services    []ServiceStatus `json:"services"`
	Features    []Feature       `json:"features"`
	// Coverage repeats adminconfig's caveat: only pods that reported in the
	// last hour are evidence; other replicas are not observed.
	Coverage string `json:"coverage"`
	// Notices are collection problems that make the whole snapshot weaker.
	Notices []string `json:"notices"`
}

// reportFreshness is how recent a report must be to count as "this pod is
// up". Every service reports about once a minute, so three minutes tolerates
// two missed rounds; adminconfig marks a report stale only after an hour,
// which is right for configuration evidence but too lax for liveness (a pod
// replaced by a restart would keep counting).
const reportFreshness = 3 * time.Minute

// Services in display order.
var Services = []string{"gateway", "core", "auth", "billing"}

// row is one setting as a service's fresh pods report it.
type row struct {
	state     string
	value     string
	hasValue  bool
	sensitive bool
}

// serviceView folds a service's fresh pod reports into one lookup. The most
// recent pod's settings win. Versions and setting drift come only from live
// pods (or the most recent one when none is live): a pod a rolling deploy
// replaced keeps a non-stale report for an hour, and counting it would show
// drift after every deploy.
type serviceView struct {
	name     string
	pods     int
	stale    int
	live     int
	versions []string
	profile  string
	last     *time.Time
	rows     map[string]row
	mixed    []string
}

func buildViews(in *Inputs) map[string]*serviceView {
	views := map[string]*serviceView{}
	reports := append([]adminconfig.ObservedReport(nil), in.Reports...)
	sort.SliceStable(reports, func(i, j int) bool { return reports[i].ObservedAt.After(reports[j].ObservedAt) })
	for _, observed := range reports {
		report := observed.Report
		view := views[report.Service]
		if view == nil {
			view = &serviceView{name: report.Service, rows: map[string]row{}}
			views[report.Service] = view
		}
		if observed.Stale {
			view.stale++
			continue
		}
		view.pods++
		live := in.Now.Sub(observed.ObservedAt) <= reportFreshness
		if live {
			view.live++
		}
		first := view.pods == 1
		// Reports are newest first, so a quiet first pod means none is live.
		evidence := live || first
		if view.last == nil {
			at := observed.ObservedAt
			view.last = &at
			view.profile = report.Profile
		}
		if version := strings.TrimSpace(report.ImageVersion); evidence && version != "" && !contains(view.versions, version) {
			view.versions = append(view.versions, version)
		}
		if !evidence {
			continue
		}
		for _, reported := range report.Rows {
			next := row{state: reported.State, sensitive: reported.Sensitive}
			if reported.Value != nil {
				next.value, next.hasValue = *reported.Value, true
			}
			if first {
				view.rows[reported.Name] = next
				continue
			}
			if previous, ok := view.rows[reported.Name]; ok && (previous.value != next.value || previous.state != next.state) &&
				!contains(view.mixed, reported.Name) {
				view.mixed = append(view.mixed, reported.Name)
			}
		}
	}
	for _, view := range views {
		sort.Strings(view.versions)
		sort.Strings(view.mixed)
	}
	return views
}

// isSet reports whether a setting carries a usable value.
func (r row) isSet() bool {
	switch r.state {
	case "set", "default", "old-name":
		return r.sensitive || strings.TrimSpace(r.value) != ""
	}
	return false
}

func parseBool(value string) (bool, bool) {
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	return parsed, err == nil
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
