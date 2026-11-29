package platformstatus

import (
	"fmt"
	"strings"
	"time"
)

// definition is one feature's identity plus the rule that evaluates it. eval
// returns whether the feature is enabled and records its checks on the ctx.
type definition struct {
	id, name, group, description string
	services                     []string
	eval                         func(c *evalCtx) Tri
}

// evalCtx is the evidence one definition reads, plus what it found.
type evalCtx struct {
	in       *Inputs
	views    map[string]*serviceView
	checks   []Check
	settings []string
	summary  string
}

// view returns a service's fresh reports, or nil when no pod reported.
func (c *evalCtx) view(service string) *serviceView {
	if view := c.views[service]; view != nil && view.pods > 0 {
		return view
	}
	return nil
}

// lookup returns a setting; known is false when the service is unobserved.
// A setting absent from a fresh report (an older image) reads as unset.
func (c *evalCtx) lookup(service, name string) (row, bool) {
	if !contains(c.settings, name) {
		c.settings = append(c.settings, name)
	}
	view := c.view(service)
	if view == nil {
		return row{}, false
	}
	return view.rows[name], true
}

func (c *evalCtx) value(service, name string) (string, bool) {
	r, known := c.lookup(service, name)
	return strings.TrimSpace(r.value), known
}

// lower reads an enum setting the way its service parses it: trimmed and
// case-insensitive (auth's preview mode, billing's provider name and
// deployment band, the gateway's rate-limit mode, core's media backend).
func (c *evalCtx) lower(service, name string) (string, bool) {
	value, known := c.value(service, name)
	return strings.ToLower(value), known
}

// flag reads a boolean setting; unset or unparsable reads as false.
func (c *evalCtx) flag(service, name string) (bool, bool) {
	value, known := c.value(service, name)
	on, _ := parseBool(value)
	return on, known
}

func (c *evalCtx) set(service, name string) (bool, bool) {
	r, known := c.lookup(service, name)
	return r.isSet(), known
}

func (c *evalCtx) add(kind CheckKind, level Level, name, detail string) {
	c.checks = append(c.checks, Check{Name: name, Kind: kind, Level: level, Detail: detail})
}

// require records a config check that fails when the setting is unset.
func (c *evalCtx) require(service, name, label, why string) bool {
	return c.expect(service, name, label, why, LevelFail)
}

// want records a config check that only warns when the setting is unset.
func (c *evalCtx) want(service, name, label, why string) bool {
	return c.expect(service, name, label, why, LevelWarn)
}

func (c *evalCtx) expect(service, name, label, why string, missing Level) bool {
	present, known := c.set(service, name)
	switch {
	case !known:
		c.add(KindConfig, LevelUnknown, label, c.unobserved(service))
	case present:
		c.add(KindConfig, LevelOK, label, name+" is set ("+service+")")
	default:
		c.add(KindConfig, missing, label, name+" is not set ("+service+"): "+why)
	}
	return present
}

// probe records a live check from a collector probe.
func (c *evalCtx) probe(name, label string) {
	probe, ok := c.in.Probes[name]
	switch {
	case !ok || probe.Skipped:
		detail := "not probed"
		if probe.Detail != "" {
			detail = probe.Detail
		}
		c.add(KindLive, LevelUnknown, label, detail)
	case probe.OK:
		c.add(KindLive, LevelOK, label, fmt.Sprintf("answered in %d ms", probe.LatencyMS))
	default:
		c.add(KindLive, LevelFail, label, probe.Detail)
	}
}

// pair records one of adminconfig's secret comparisons. What "mismatch"
// means depends on the pair: a shared token pair mismatches when the sides
// differ, a rotation pair when the next/previous key equals the current one.
func (c *evalCtx) pair(name, label, mismatch string) {
	switch c.in.Pairs[name] {
	case "matches-observed-pods":
		c.add(KindLive, LevelOK, label, "fingerprints agree across observed pods")
	case "mismatch":
		c.add(KindLive, LevelFail, label, mismatch)
	default:
		c.add(KindLive, LevelUnknown, label, "not comparable: a side has not reported a fingerprint")
	}
}

// reporting records whether a service has reported recently.
func (c *evalCtx) reporting(service string) bool {
	view := c.view(service)
	switch {
	case view == nil:
		c.add(KindLive, LevelUnknown, service+" reporting", c.unobserved(service))
		return false
	case view.live == 0:
		c.add(KindLive, LevelWarn, service+" reporting", fmt.Sprintf("last report %s ago", c.in.Now.Sub(*view.last).Round(time.Second)))
	default:
		c.add(KindLive, LevelOK, service+" reporting", fmt.Sprintf("%d pod(s) reported recently", view.live))
	}
	return true
}

// unobserved explains why a service has no evidence.
func (c *evalCtx) unobserved(service string) string {
	if c.in.ReportsError != "" {
		return "environment reports could not be read: " + c.in.ReportsError
	}
	return "no " + service + " pod reported in the last hour"
}

// strict is true outside dev, where unsafe switches fail instead of warn.
func (c *evalCtx) strict() bool { return c.in.Environment == "stag" || c.in.Environment == "prod" }

func (c *evalCtx) prod() bool { return c.in.Environment == "prod" }

// unsafe records a check for a switch that must be off outside dev.
func (c *evalCtx) unsafe(service, name, label string) {
	on, known := c.flag(service, name)
	switch {
	case !known:
		c.add(KindConfig, LevelUnknown, label, service+" has not reported its configuration")
	case !on:
		c.add(KindConfig, LevelOK, label, "off")
	case c.strict():
		c.add(KindConfig, LevelFail, label, name+" is on in "+c.in.Environment)
	default:
		c.add(KindConfig, LevelWarn, label, name+" is on (acceptable only in dev)")
	}
}

// Evaluate turns the evidence into the status snapshot. It never fails: a
// missing input becomes an "unknown" check, not an error.
func Evaluate(in Inputs) Snapshot {
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	views := buildViews(&in)
	snapshot := Snapshot{
		Environment: in.Environment, GeneratedAt: in.Now,
		Counts: map[Status]int{}, Features: make([]Feature, 0, len(definitions)),
		Coverage: "observed-pods-only", Notices: []string{},
	}
	if in.ReportsError != "" {
		snapshot.Notices = append(snapshot.Notices, "Environment reports could not be read ("+in.ReportsError+"); settings-based checks read as unknown.")
	}
	statuses := []Status{}
	for _, def := range definitions {
		c := &evalCtx{in: &in, views: views}
		feature := Feature{
			ID: def.id, Name: def.name, Group: def.group, Description: def.description,
			Services: def.services, Enabled: def.eval(c), Checks: c.checks, Settings: c.settings, Summary: c.summary,
		}
		if feature.Checks == nil {
			feature.Checks = []Check{}
		}
		if feature.Settings == nil {
			feature.Settings = []string{}
		}
		finish(&feature)
		snapshot.Counts[feature.Status]++
		statuses = append(statuses, feature.Status)
		snapshot.Features = append(snapshot.Features, feature)
	}
	for _, service := range Services {
		status := serviceStatus(&in, views, service)
		statuses = append(statuses, status.Status)
		snapshot.Services = append(snapshot.Services, status)
	}
	snapshot.Status = Worst(statuses...)
	return snapshot
}

// finish derives configured / correct / status from the checks.
func finish(feature *Feature) {
	configured, correct, warned := Yes, Yes, false
	for _, check := range feature.Checks {
		target := &correct
		if check.Kind == KindConfig {
			target = &configured
		}
		switch check.Level {
		case LevelFail:
			*target = No
		case LevelUnknown:
			if *target == Yes {
				*target = Unknown
			}
		case LevelWarn:
			warned = true
		default:
			// values not listed above need no handling here
		}
	}
	if configured == No {
		correct = No
	}
	feature.Configured, feature.Correct = configured, correct
	switch {
	case feature.Enabled == Unknown:
		feature.Status = StatusUnknown
	case feature.Enabled == No:
		feature.Status = StatusDisabled
	case configured == No:
		feature.Status = StatusMisconfigured
	case correct == No:
		feature.Status = StatusFailing
	case warned:
		feature.Status = StatusDegraded
	case configured == Unknown || correct == Unknown:
		feature.Status = StatusUnknown
	default:
		feature.Status = StatusOperational
	}
	// A problem outranks the feature's own one-line description of itself.
	for _, level := range []Level{LevelFail, LevelWarn, LevelUnknown} {
		for _, check := range feature.Checks {
			if check.Level == level && feature.Enabled == Yes {
				feature.Summary = check.Name + ": " + check.Detail
				return
			}
		}
	}
	if feature.Summary != "" {
		return
	}
	switch feature.Status {
	case StatusOperational:
		feature.Summary = "Enabled and every check passes"
	case StatusDisabled:
		feature.Summary = "Switched off in this deployment"
	default:
		feature.Summary = "Not enough evidence to judge"
	}
}

// serviceProbes names the liveness probe shown on each service card.
var serviceProbes = map[string]string{
	"core": ProbeCoreDatabase, "auth": ProbeAuthReady,
	"billing": ProbeBillingReady, "gateway": ProbeGatewayJWKS,
}

func serviceStatus(in *Inputs, views map[string]*serviceView, service string) ServiceStatus {
	status := ServiceStatus{Service: service, ImageVersions: []string{}}
	view := views[service]
	if view != nil {
		status.Pods, status.StalePods = view.live, view.stale+view.pods-view.live
		status.Profile, status.LastReportAt = view.profile, view.last
		status.ImageVersions = append(status.ImageVersions, view.versions...)
	}
	probe, probed := in.Probes[serviceProbes[service]]
	if probed {
		copied := probe
		status.Probe = &copied
	}
	switch {
	case probed && !probe.Skipped && !probe.OK:
		status.Status, status.Detail = StatusFailing, "probe failed: "+probe.Detail
	case view == nil || view.pods == 0:
		if service == "billing" && (!probed || probe.Skipped) {
			status.Status, status.Detail = StatusDisabled, "not wired to core (no billing URL or service token)"
		} else if probed && probe.OK {
			status.Status, status.Detail = StatusUnknown, "answers its probe but has sent no report (core needs its service token to collect one)"
		} else if in.ReportsError != "" {
			status.Status, status.Detail = StatusUnknown, "environment reports could not be read"
		} else {
			status.Status, status.Detail = StatusUnknown, "no report in the last hour"
		}
	case view.live == 0:
		status.Status, status.Detail = StatusDegraded, "no report in the last 3 minutes"
	case len(view.versions) > 1:
		status.Status, status.Detail = StatusDegraded, "pods run different images: "+strings.Join(view.versions, ", ")
	case len(view.mixed) > 0:
		status.Status, status.Detail = StatusDegraded, fmt.Sprintf("pods disagree on %d setting(s): %s", len(view.mixed), strings.Join(view.mixed, ", "))
	default:
		status.Status, status.Detail = StatusOperational, fmt.Sprintf("%d pod(s) reported in the last 3 minutes", view.live)
	}
	return status
}

// PublicStatus is the unauthenticated summary behind GET /v1/status. It
// names components and their state only: no settings, versions, pods or
// check details, so it is safe to serve to anyone (e.g. a status site).
type PublicStatus struct {
	Status      string            `json:"status"`
	Environment string            `json:"environment"`
	GeneratedAt time.Time         `json:"generated_at"`
	Components  []PublicComponent `json:"components"`
}

// PublicComponent is one public line item.
type PublicComponent struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Public statuses, in the vocabulary status pages use.
const (
	PublicOperational   = "operational"
	PublicDegraded      = "degraded"
	PublicPartialOutage = "partial_outage"
	PublicMajorOutage   = "major_outage"
	PublicUnknown       = "unknown"
)

var publicSeverity = map[string]int{
	PublicOperational: 0, PublicUnknown: 1, PublicDegraded: 2, PublicPartialOutage: 3, PublicMajorOutage: 4,
}

// publicComponents maps each public line item to the services and features
// whose status it summarises. Only features on the request path belong here:
// an optional integration being misconfigured is not a public outage.
var publicComponents = []struct {
	id, name string
	// gate, when set, is a feature whose being disabled removes the
	// component: a deployment without billing has no billing to report.
	gate     string
	services []string
	features []string
}{
	{"api", "Model API", "", []string{"gateway", "core"}, []string{"gateway", "core-api", "model-catalog"}},
	{"auth", "Sign-in and API keys", "", []string{"auth"}, []string{"auth-service", "oidc"}},
	{"billing", "Billing", "billing-ledger", []string{"billing"}, []string{"billing-ledger", "payments"}},
}

// Public projects a snapshot onto the public component list. A component
// whose services and features are all disabled is omitted.
func Public(snapshot Snapshot) PublicStatus {
	result := PublicStatus{
		Status: PublicOperational, Environment: snapshot.Environment,
		GeneratedAt: snapshot.GeneratedAt, Components: []PublicComponent{},
	}
	services := map[string]Status{}
	for _, service := range snapshot.Services {
		services[service.Service] = service.Status
	}
	features := map[string]Status{}
	for _, feature := range snapshot.Features {
		features[feature.ID] = feature.Status
	}
	for _, component := range publicComponents {
		if status, ok := features[component.gate]; component.gate != "" && (!ok || status == StatusDisabled) {
			continue
		}
		statuses := []Status{}
		for _, id := range component.services {
			if status, ok := services[id]; ok && status != StatusDisabled {
				statuses = append(statuses, status)
			}
		}
		for _, id := range component.features {
			if status, ok := features[id]; ok && status != StatusDisabled {
				statuses = append(statuses, status)
			}
		}
		if len(statuses) == 0 {
			continue
		}
		public := publicStatus(Worst(statuses...))
		result.Components = append(result.Components, PublicComponent{ID: component.id, Name: component.name, Status: public})
		if publicSeverity[public] > publicSeverity[result.Status] {
			result.Status = public
		}
	}
	return result
}

func publicStatus(status Status) string {
	switch status {
	case StatusOperational:
		return PublicOperational
	case StatusDegraded:
		return PublicDegraded
	case StatusMisconfigured:
		return PublicPartialOutage
	case StatusFailing:
		return PublicMajorOutage
	default:
		// values not listed above need no handling here
	}
	return PublicUnknown
}
