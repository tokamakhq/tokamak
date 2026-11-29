package billing

import (
	"context"
	"time"

	"tokamak/core/internal/domain/billingoutbox"
	"tokamak/core/internal/domain/organization"
)

// OrgLifecycleAdapter is the seam through which the organization service reports
// lifecycle facts to the billing outbox.
//
// It is an adapter rather than a direct dependency so the organization domain
// never imports billingoutbox: the org service should not know that a lifecycle
// fact becomes a jsonb payload with a monotone version, only that a fact
// happened. Everything about the wire shape stays on this side.
type OrgLifecycleAdapter struct {
	outbox *billingoutbox.Service
}

var _ organization.BillingLifecycleEmitter = (*OrgLifecycleAdapter)(nil)

// NewOrgLifecycleAdapter wraps the outbox emitter.
func NewOrgLifecycleAdapter(outbox *billingoutbox.Service) *OrgLifecycleAdapter {
	return &OrgLifecycleAdapter{outbox: outbox}
}

// OrgCreated emits A0 BS-16's org.created.
func (a *OrgLifecycleAdapter) OrgCreated(ctx context.Context, publicID string, createdAt time.Time, createdBy string, isPersonal bool) error {
	return a.emit(ctx, billingoutbox.OrgCreated(publicID, createdAt, createdBy, isPersonal))
}

// OrgRenamed emits org.renamed — display metadata only, never the key (BS-13).
func (a *OrgLifecycleAdapter) OrgRenamed(ctx context.Context, publicID, name, slug string) error {
	return a.emit(ctx, billingoutbox.OrgRenamed(publicID, name, slug))
}

// OrgArchived emits org.archived.
func (a *OrgLifecycleAdapter) OrgArchived(ctx context.Context, publicID string, archivedAt time.Time, actor string) error {
	return a.emit(ctx, billingoutbox.OrgArchived(publicID, archivedAt, actor))
}

// OrgUnarchived emits org.unarchived.
func (a *OrgLifecycleAdapter) OrgUnarchived(ctx context.Context, publicID, actor string) error {
	return a.emit(ctx, billingoutbox.OrgUnarchived(publicID, actor))
}

// emit appends the fact, returning the error so the caller's transaction rolls
// back.
//
// FAILING THE ORG WRITE ON AN OUTBOX FAILURE IS THE POINT, and it is worth being
// explicit about because the opposite instinct is strong: an org rename should
// not fail because a billing table is unhappy. But the alternative is worse. If
// the append is best-effort, a failure leaves core holding an org state billing
// will never learn — and there is no journal to recover it from, so the divergence
// is permanent and silent. A failed rename is visible, retryable, and costs a
// user one error message.
//
// The blast radius is bounded by what can actually fail here: an INSERT into a
// local table in a transaction that is already open. That is the same exposure
// the org write itself already has.
func (a *OrgLifecycleAdapter) emit(ctx context.Context, req billingoutbox.EmitRequest) error {
	if a == nil || a.outbox == nil {
		return nil
	}
	_, err := a.outbox.Emit(ctx, req)
	return err
}

// OrgLifecycleWiring is a marker that keeps the side-effecting wiring provider in
// the Wire graph.
//
// Wire prunes a provider whose result nobody consumes, and this provider's whole
// job is a side effect (calling SetBillingLifecycle on the org service). Without
// a consumed return value the emitter would be silently dropped and the outbox
// would stay empty forever — with nothing failing to say so. It mirrors the
// existing RBACMirrorWired marker, which exists for the same reason.
type OrgLifecycleWiring struct{}
