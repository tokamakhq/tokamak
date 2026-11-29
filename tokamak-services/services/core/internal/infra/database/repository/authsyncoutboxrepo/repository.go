// Package authsyncoutboxrepo implements the authsync.Outbox interface for
// PostgreSQL. Enqueue joins the caller's ambient transaction (via
// transaction.Database), making the outbox write atomic with the business
// write that produced the event.
package authsyncoutboxrepo

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// authSyncDispatchLockID keys the Postgres advisory lock that serializes
// outbox dispatch across core replicas. Arbitrary but stable: it must never
// collide with another advisory lock key used against the same database.
const authSyncDispatchLockID int64 = 0x746B_6173_796E // "tkasyn"

type PostgresRepository struct {
	db *transaction.Database
}

var _ authsync.Outbox = (*PostgresRepository)(nil)

func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) getDB(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx)
}

func (r *PostgresRepository) Enqueue(ctx context.Context, kind authsync.EventKind, payload any) error {
	_, err := r.EnqueueID(ctx, kind, payload)
	return err
}

// EnqueueID is Enqueue returning the new row's id, so a caller can await
// that one fact after its transaction commits.
func (r *PostgresRepository) EnqueueID(ctx context.Context, kind authsync.EventKind, payload any) (uint, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to marshal auth sync payload",
			err,
			"a7c4e9d2-1f38-4b6a-9c05-83d12e7f4a90")
	}
	row := dbschema.AuthSyncOutbox{
		Kind:          string(kind),
		Payload:       datatypes.JSON(raw),
		NextAttemptAt: time.Now(),
	}
	if err := r.getDB(ctx).Create(&row).Error; err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to enqueue auth sync event",
			err,
			"d31b8f6e-92a4-47c0-8e5d-fb60c2a91e47")
	}
	return row.ID, nil
}

// FactState reports whether one fact has left the queue and, if auth refused
// it, the recorded refusal (last_error on a dispatched row). A row awaiting a
// retry is not dispatched; its last_error is a transient failure.
func (r *PostgresRepository) FactState(ctx context.Context, id uint) (dispatched bool, lastError string, err error) {
	var row struct {
		Dispatched bool
		LastError  string
	}
	res := r.getDB(ctx).WithContext(ctx).Raw(`
SELECT dispatched_at IS NOT NULL AS dispatched, COALESCE(last_error, '') AS last_error
FROM auth_sync_outbox WHERE id = ?`, id).Scan(&row)
	if res.Error != nil {
		return false, "", platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error,
			"failed to read the delivery state of an outbox fact", "722bc0f4-4363-490b-80cc-71514a998f90")
	}
	if res.RowsAffected == 0 {
		// Pruned after delivery: a fact only leaves the table once dispatched.
		return true, "", nil
	}
	return row.Dispatched, row.LastError, nil
}

// MemberFactStates reports, per user, the state of the LATEST membership fact
// (org.member.upsert / org.member.remove) for the org when it is not
// applied: "pending" (not delivered yet) or "rejected" (auth refused it).
// Latest by id is application order (the dispatcher's head-of-line rule), so
// an older refused fact superseded by a delivered one is not reported.
func (r *PostgresRepository) MemberFactStates(ctx context.Context, orgID uint, userIDs []uint) (map[uint]string, error) {
	out := map[uint]string{}
	if orgID == 0 || len(userIDs) == 0 {
		return out, nil
	}
	ids := make([]string, len(userIDs))
	for i, id := range userIDs {
		ids[i] = strconv.FormatUint(uint64(id), 10)
	}
	var rows []struct {
		UserID    string
		Pending   bool
		LastError string
	}
	if err := r.getDB(ctx).WithContext(ctx).Raw(`
SELECT DISTINCT ON (payload->>'user_id')
       payload->>'user_id' AS user_id,
       dispatched_at IS NULL AS pending,
       COALESCE(last_error, '') AS last_error
FROM auth_sync_outbox
WHERE kind IN ?
  AND payload->>'org_id' = ?
  AND payload->>'user_id' IN ?
ORDER BY payload->>'user_id', id DESC`,
		[]string{string(authsync.KindOrgMemberUpsert), string(authsync.KindOrgMemberRemove)},
		strconv.FormatUint(uint64(orgID), 10), ids).Scan(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to read member sync states", "2d7f9b35-6ca8-4e4e-9f13-8b5e0d2c7f46")
	}
	for _, row := range rows {
		id, err := strconv.ParseUint(row.UserID, 10, 64)
		if err != nil {
			continue
		}
		switch {
		case row.Pending:
			out[uint(id)] = "pending"
		case row.LastError != "":
			out[uint(id)] = "rejected"
		}
	}
	return out, nil
}

// LatestMemberStateFact returns the id of the newest membership STATE fact
// (an org.member.upsert carrying "disabled") for the member whose state is
// the given one, 0 when there is none. A People disable/enable that changes
// nothing awaits this fact, so a retry answers from what auth did with the
// write it repeats instead of reporting applied.
//
// Only the current enrollment counts: a fact at or
// before the member's most recent removal fact belongs to an earlier
// membership, so a refused enable before a remove and re-add never answers
// the re-added member's repeat.
func (r *PostgresRepository) LatestMemberStateFact(ctx context.Context, orgID, userID uint, disabled bool) (uint, error) {
	var ids []uint
	org, user := strconv.FormatUint(uint64(orgID), 10), strconv.FormatUint(uint64(userID), 10)
	if err := r.getDB(ctx).WithContext(ctx).Raw(`
SELECT id FROM auth_sync_outbox
WHERE kind = ?
  AND payload->>'org_id' = ?
  AND payload->>'user_id' = ?
  AND payload->>'disabled' = ?
  AND id > COALESCE((
    SELECT max(id) FROM auth_sync_outbox
    WHERE kind = ? AND payload->>'org_id' = ? AND payload->>'user_id' = ?), 0)
ORDER BY id DESC
LIMIT 1`,
		string(authsync.KindOrgMemberUpsert), org, user, strconv.FormatBool(disabled),
		string(authsync.KindOrgMemberRemove), org, user).Scan(&ids).Error; err != nil {
		return 0, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to read the latest member state fact", "4b0e8c61-2f7d-4a39-b5e2-9d16c3a07f58")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return ids[0], nil
}

// OrgTeamIDs returns the ids of every team of the organization (archived and
// soft-deleted included: auth only fills a missing organization id on their
// grants), in the caller's transaction. Sent with each membership STATE fact.
func (r *PostgresRepository) OrgTeamIDs(ctx context.Context, orgID uint) ([]uint, error) {
	var ids []uint
	if err := r.getDB(ctx).WithContext(ctx).Raw(`
SELECT id FROM teams WHERE organization_id = ? ORDER BY id`, orgID).Scan(&ids).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to read the organization's teams", "6e2b9d14-7c58-4f3a-a0d1-5b8e2c9f7a36")
	}
	return ids, nil
}

func (r *PostgresRepository) ListPending(ctx context.Context, limit int) ([]authsync.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	// SKIP LOCKED keeps a second dispatcher (only reachable if the advisory
	// lock were ever bypassed) from reading rows a concurrent transaction is
	// already delivering. Outside a transaction the row locks are released at
	// statement end, so the clause is harmless for ad-hoc callers.
	//
	// NOTE the absence of a `next_attempt_at <= now()` predicate. Backed-off
	// rows are returned on purpose so the dispatcher can STOP at them rather
	// than skip them; filtering here is what previously let a later event
	// overtake an earlier one across cycles. See Dispatcher.drainLocked's
	// head-of-line rule — that is where due-ness is enforced.
	var rows []dbschema.AuthSyncOutbox
	err := r.getDB(ctx).
		Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("dispatched_at IS NULL").
		Order("id ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to list pending auth sync events",
			err,
			"0e8a5c13-7d96-4b2f-a1c4-59e3d8b7f602")
	}
	events := make([]authsync.Event, 0, len(rows))
	for i := range rows {
		events = append(events, rows[i].EtoD())
	}
	return events, nil
}

func (r *PostgresRepository) MarkDispatched(ctx context.Context, id uint, lastError string) error {
	err := r.getDB(ctx).
		Model(&dbschema.AuthSyncOutbox{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"dispatched_at": time.Now(),
			"last_error":    lastError,
		}).Error
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to mark auth sync event dispatched",
			err,
			"6f2d4a81-3c5e-49b7-90a6-e17b8d4c2f35")
	}
	return nil
}

// WithDispatchLock implements authsync.Outbox. It opens a transaction, takes
// the dispatch advisory lock (transaction-scoped, so it can never leak on a
// crashed or returned connection), and runs fn with the transaction bound to
// the context — ListPending's FOR UPDATE and the Mark* updates all join it.
// When another replica holds the lock the call returns (false, nil) without
// running fn.
func (r *PostgresRepository) WithDispatchLock(ctx context.Context, fn func(ctx context.Context) error) (bool, error) {
	acquired := false
	err := r.db.WithinTransaction(ctx, func(txCtx context.Context) error {
		var ok bool
		if err := r.getDB(txCtx).
			Raw("SELECT pg_try_advisory_xact_lock(?)", authSyncDispatchLockID).
			Scan(&ok).Error; err != nil {
			return platformerrors.NewError(txCtx,
				platformerrors.LayerRepository,
				platformerrors.ErrorTypeInternal,
				"failed to acquire auth sync dispatch lock",
				err,
				"4c1f9e6a-2b7d-4583-9a04-d6e58f12c7b9")
		}
		if !ok {
			return nil
		}
		acquired = true
		return fn(txCtx)
	})
	if err != nil {
		return acquired, err
	}
	return acquired, nil
}

func (r *PostgresRepository) MarkRetry(ctx context.Context, id uint, lastError string, nextAttemptAt time.Time) error {
	err := r.getDB(ctx).
		Model(&dbschema.AuthSyncOutbox{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"attempts":        gorm.Expr("attempts + 1"),
			"next_attempt_at": nextAttemptAt,
			"last_error":      lastError,
		}).Error
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to schedule auth sync retry",
			err,
			"9b5e7f20-48d1-4c6a-b3e9-02a7c5d18f64")
	}
	return nil
}

// SyncStateFor reports the delivery state of the org-identity events for an
// organization. It implements orgprovisioning.SyncProbe.
//
// This is how core establishes the auth half of PP-3's read-back without
// querying auth's tables: auth writes the mirror row, the membership and the
// org/owner RBAC grant in ONE transaction per event, so an event that has left
// this table SUCCESSFULLY has been materialized on the other side.
//
// "Successfully" is why there are two counts rather than one. An event auth
// permanently refused is also gone from the pending set — the dispatcher marks
// it dispatched and records the refusal in last_error — so a pending-only probe
// would report a passed read-back for an org auth never accepted. That is the
// "absence of an error" reasoning PP-3 explicitly forbids.
//
// Only the two kinds that carry the org's identity to auth are considered. A
// pending org.archived does not mean the mirror is missing, and blocking a
// handshake on an unrelated fact would stall it indefinitely.
//
// The id is matched against both payload spellings because the two kinds
// disagree: OrgUpsertPayload calls it "id", OrgMemberUpsertPayload "org_id".
// This is a JSONB read on a table that is small by construction (rows drain
// within seconds) and only runs while a provisioning intent is in flight, so
// no index is added for it.
//
// # Why `rejected` looks only at the LATEST row of each kind
//
// `rejected` answers "is the CURRENT attempt refused", not "was anything ever
// refused". Aggregating the whole history was a real defect: one permanently
// rejected row made `rejected` true FOREVER for that org, so
// Driver.handleProvisionedCore failed the intent on every cycle even after a
// later corrective event for the same org had been accepted. That is a
// permanent block on the PP-6 operator-retry path this driver exists to serve —
// the operator fixes the cause, retries, and gets FAILED(auth_permanent) again
// from a row that no longer describes reality.
//
// The scope is the newest row PER FACT, where a "fact" is (kind, subject of the
// kind) — NOT per kind. Three deliberate choices:
//
//   - Per kind, not newest overall. The two kinds carry different facts (the
//     org identity and the owner membership). A corrective org.upsert must not
//     mask a still-rejected org.member.upsert, so each is judged on its own
//     latest row and either one being refused still blocks.
//   - ...and within org.member.upsert, per USER as well. `kind` alone is not the
//     identity of a membership fact: an org has ONE identity snapshot but MANY
//     possible membership rows. Partitioning membership only by kind would let
//     an `org.member.upsert` for a DIFFERENT user — an ordinary admin adding
//     someone — become "the latest membership row" and mask the rejected owner
//     grant, reporting an org as clean whose owner auth never accepted. So the
//     partition carries payload->>'user_id', which is absent on org.upsert
//     (COALESCE'd to ”) and therefore leaves that kind as a single partition.
//   - Newest row, not "rows newer than the intent". The obvious alternative —
//     only count rows enqueued after the current intent started — does not
//     work here and would cost an API change to find out: a PP-6 operator retry
//     REVIVES THE SAME auth intent row back to REQUESTED rather than creating a
//     new one, so the intent's creation time does not move and the stale
//     rejected row would still be inside the window. It would also need
//     orgprovisioning.Intent to carry a created_at it does not have (see
//     driver.go) and would put a clock into a repository probe.
//
// Ordering is by `id`, and that is APPLICATION order and not merely enqueue
// order, which is what makes "latest" meaningful. Dispatcher.drainLocked
// enforces a head-of-line rule: it STOPS at the first event that is not yet due
// rather than skipping past it, so a backed-off older row can never be overtaken
// by a newer one. Without that rule `id DESC` would only be enqueue order and a
// stale row could land after the correction it was superseded by.
//
// `pending` is deliberately NOT scoped: it stays "ANY undispatched identity row
// for this org". A pending row means the backlog for this org is not drained,
// whatever its rank, and being conservative there only ever holds the intent at
// PROVISIONED_CORE for another cycle — the safe direction.
//
// WHAT THIS STILL DOES NOT ESTABLISH, restated here because narrowing `rejected`
// makes it easier to forget: this is a DELIVERY probe. Two latest-successful
// rows prove the events left the outbox accepted, not that auth's rows carry the
// expected public_id, slug, owner user and owner role. An org with NO identity
// rows at all reads as (false, false) here for the same reason. That shortfall
// is not introduced by this scoping — it is the documented limit of SyncProbe
// (see orgprovisioning.SyncProbe, which names it and points at auth's own
// activation read-back as the backstop) — and the driver only calls this at
// PROVISIONED_CORE, which is reachable only after EnsurePersonalOrg has enqueued
// both kinds.
func (r *PostgresRepository) SyncStateFor(ctx context.Context, orgID uint) (pending bool, rejected bool, err error) {
	if orgID == 0 {
		return false, false, nil
	}
	identityKinds := []string{string(authsync.KindOrgUpsert), string(authsync.KindOrgMemberUpsert)}
	orgKey := strconv.FormatUint(uint64(orgID), 10)

	var counts struct {
		Pending  int64
		Rejected int64
	}
	// One statement, two counts. `rejected` is the half that matters most and
	// the one an earlier version missed entirely: a permanently-refused event
	// is marked DISPATCHED with last_error set, so counting only undispatched
	// rows reported "nothing pending" for an org auth had refused outright —
	// and the driver read that as a passed read-back.
	//
	// NOTE that a row awaiting a RETRY is not "rejected": MarkRetry writes
	// last_error while leaving dispatched_at NULL, so it is counted as pending
	// by the first filter and excluded from the second by the dispatched_at
	// test. Only MarkDispatched-with-an-error is a refusal, and a later success
	// clears last_error (the dispatcher passes "" on the success path).
	ranked := r.getDB(ctx).
		Model(&dbschema.AuthSyncOutbox{}).
		Select("dispatched_at, last_error, row_number() OVER (PARTITION BY kind, COALESCE(payload->>'user_id', '') ORDER BY id DESC) AS attempt_rank").
		Where("kind IN ?", identityKinds).
		Where("COALESCE(payload->>'id', payload->>'org_id') = ?", orgKey)

	err = r.getDB(ctx).
		Table("(?) AS attempts", ranked).
		Select(`
COUNT(*) FILTER (WHERE dispatched_at IS NULL) AS pending,
COUNT(*) FILTER (WHERE attempt_rank = 1 AND dispatched_at IS NOT NULL AND last_error <> '') AS rejected`).
		Scan(&counts).Error
	if err != nil {
		return false, false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to probe auth sync state for organization",
			err,
			"c05a91f4-7b26-4d83-a1e0-58f39c7b4d2a")
	}
	return counts.Pending > 0, counts.Rejected > 0, nil
}
