// Package runtime owns the wire-injected Core Application and the
// tokamak-core bootstrap loop. Gateway, Auth and Billing have
// service-local bootstraps outside the Core module.
package runtime

import (
	"gorm.io/gorm"

	"tokamak/core/internal/bootstrap/httpserver"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingoutbox"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/usagereport"

	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/gateway/delegation"
	"tokamak/core/internal/infra/crontab"
	"tokamak/core/internal/infra/jobs"
)

// Mode selects which service runtime Core is acting as. The Core module now
// supports only ModeCore; non-Core services use their own modules.
type Mode string

const (
	// ModeCore listens on CORE_HTTP_PORT (default 8090), runs core-side jobs,
	// and accepts gateway-minted delegation tokens on private routes.
	ModeCore Mode = "core"
)

// CoreApp captures everything the eventual tokamak-core binary owns:
// every business-logic job, every domain registration the core engine
// resolves at boot, and the long-running workers that survive the
// gateway → core split untouched. Plan §4.7.
type CoreApp struct {
	ArchiveService  *archive.Service
	APIKeyReaperJob *jobs.APIKeyReaperJob
}

// Application is the wire-injected bag of Core jobs, registrations, HTTP
// server, and crontab. Some gateway-era fields remain until the Wire provider
// graph is narrowed, but non-Core binaries no longer consume this struct.
type Application struct {
	OutcomeService *outcome.Service
	HTTPServer     *httpserver.HTTPServer
	Crontab        *crontab.Crontab
	// DelegationMinter is retained only while the generated Wire graph still
	// includes the old gateway provider set. The independent gateway module owns
	// live delegation minting.
	DelegationMinter       *delegation.Minter
	ArchiveService         *archive.Service
	APIKeyReaperJob        *jobs.APIKeyReaperJob
	ResponseRouteReaperJob *jobs.ResponseRouteReaperJob
	// BudgetAlertJob drains the notification outbox budget thresholds fill.
	BudgetAlertJob *jobs.BudgetAlertJob
	// Data capture: the Stage 1 writer (CaptureService), Stage 2 uploader
	// and the retention sweep (domain/capture).
	CaptureService   *capture.Service
	CaptureUploader  *capture.Uploader
	CaptureRetention *capture.Retention
	// Session manifests and training-data exports.
	CaptureManifester *capture.Manifester
	CaptureExporter   *capture.Exporter
	UsageReportJob    *usagereport.Job
	// GuardrailService writes guardrail match events and sweeps retention.
	GuardrailService *guardrail.Service
	// InsightsSummaryJob is nil only when the summary service is absent; which
	// model each organization is summarised with is decided inside the sweep.
	InsightsSummaryJob *jobs.InsightsSummaryJob
	// InsightsLinkJob joins metered requests to client sessions.
	InsightsLinkJob          *jobs.InsightsLinkJob
	AuthSyncDispatcherJob    *jobs.AuthSyncDispatcherJob
	OrgProvisioningDriverJob *jobs.OrgProvisioningDriverJob
	OrgDomainRecheckJob      *jobs.OrgDomainRecheckJob

	// Billing (plan C0). Both jobs are inert while the activation mode is
	// DISABLED: the reaper finds no attempts because none are written, and the
	// lifecycle dispatcher's gate refuses delivery.
	BillingAdmissionReaperJob     *jobs.BillingAdmissionReaperJob
	BillingLifecycleDispatcherJob *jobs.BillingLifecycleDispatcherJob

	// BillingCoordinator and BillingOutbox are held here so C1 can reach them
	// when it wires admission into the four inference handlers, and so the whole
	// graph is exercised at boot today — an unreferenced provider is one Wire
	// prunes, and a pruned coordinator is one nobody discovers is misconfigured
	// until the PR that needs it.
	BillingCoordinator *billingadmission.Coordinator
	BillingOutbox      *billingoutbox.Service

	// Billing (plan C2). The three settlement loops. All three are inert while
	// nothing settles: the dispatcher's gate refuses delivery under a DISABLED
	// ceiling, the finalizer finds no post-dispatch attempts because none are
	// written, and the reconciler is behind its own flag.
	BillingChargeDispatcherJob     *jobs.BillingChargeDispatcherJob
	BillingSettlementFinalizerJob  *jobs.BillingSettlementFinalizerJob
	BillingSettlementReconcilerJob *jobs.BillingSettlementReconcilerJob

	// BillingSettlementOps is held here for the same reason BillingCoordinator is:
	// it is the audited operator surface (redrive, park, requeue) and the PR that
	// mounts it as a route mounted under /admin/billing/settlements behind RequireAdmin, but an unreferenced provider is one Wire
	// prunes — and a pruned ops verb is one nobody discovers is misconfigured until
	// the day an operator needs to redrive a dead-lettered charge.
	BillingSettlementOps *billingsettle.Ops

	// UsageTrackingService is exposed so run.go can size and start the usage
	// batch writer as a core-owned job (Start/Stop satisfy runJob's
	// startable).
	UsageTrackingService *usagetracking.Service
	// UsageJournalDB is the write pool the shared usage journal
	// claims and acknowledges on; its transactions are the ones the token
	// usage and usage-limit repositories join.
	UsageJournalDB *gorm.DB
	// UsagePartitionJob maintains token_usage's monthly partitions and
	// applies the USAGE_RETENTION_DAYS window (analytics A8).
	UsagePartitionJob *jobs.UsagePartitionJob
	// ClaudePoolRekeyJob re-encrypts pooled credentials that are not under the
	// current key (legacy rows from the schema, or after a rotation).
	// Inert while TOKAMAK_CLAUDE_POOL_ENABLED is false.
	ClaudePoolRekeyJob *jobs.ClaudePoolRekeyJob
	// BYOKMaintenanceJob re-seals organizations' provider keys under the
	// current encryption key and re-checks them daily.
	BYOKMaintenanceJob       *jobs.BYOKMaintenanceJob
	ServicePrincipalNamesJob *jobs.ServicePrincipalNamesJob
}
