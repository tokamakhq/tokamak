package ledger

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

func newUUID() string { return uuid.NewString() }

// mustJSON marshals a provenance map. It cannot fail for a map[string]any of
// scalars, and a panic here would be a programming error in a literal rather
// than a runtime condition.
func mustJSON(v map[string]any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("ledger: provenance is not serialisable: " + err.Error())
	}
	return b
}

// ApplyLifecycleEvent consumes one BS-16 fact.
//
// Three things happen in one transaction, and all three matter:
//
//  1. the event is recorded under its (kind, subject, event_id) key, so a
//     redelivery is a duplicate rather than a second application;
//  2. the BS-11 decision is taken with the RECORDED subject_version in hand, so
//     a delayed org.created or org.unarchived cannot resurrect a deleted or
//     merged-away projection — at-least-once delivery makes that redelivery a
//     certainty rather than a risk;
//  3. a REFUSAL is written down. BS-11 requires it: a silently-dropped
//     lifecycle event is indistinguishable from one that never arrived, and the
//     two need different operator responses.
func (s *Store) ApplyLifecycleEvent(ctx context.Context, ev billing.LifecycleEvent) (billing.LifecycleDecision, error) {
	if ev.EventID == "" {
		return billing.LifecycleDecision{}, billing.ErrInvalidRequest("a lifecycle event must carry an event_id (BS-16)")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.LifecycleDecision{}, billing.ErrInternal("begin lifecycle", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	// Serialise per subject so two events for one org cannot interleave their
	// read-decide-write.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		"tokamak_billing:subject", ev.SubjectID); err != nil {
		return billing.LifecycleDecision{}, billing.ErrInternal("take subject advisory lock", err)
	}

	var alreadySeen bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM billing_subject_events
               WHERE event_kind = $1 AND billing_subject_id = $2 AND event_id = $3)`,
		string(ev.Kind), ev.SubjectID, ev.EventID).Scan(&alreadySeen); err != nil {
		return billing.LifecycleDecision{}, billing.ErrInternal("check lifecycle idempotency", err)
	}

	current := billing.SubjectAbsent
	var recordedVersion int64
	err = tx.QueryRow(ctx,
		`SELECT state, subject_version FROM billing_subjects WHERE billing_subject_id = $1 FOR UPDATE`,
		ev.SubjectID).Scan(&current, &recordedVersion)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return billing.LifecycleDecision{}, billing.ErrInternal("read subject projection", err)
	}

	decision := billing.DecideLifecycle(current, recordedVersion, ev.Kind, ev.SubjectVersion, alreadySeen)

	if decision.Outcome == billing.LifecycleApplied {
		if err := s.applySubjectState(ctx, tx, ev, decision); err != nil {
			return billing.LifecycleDecision{}, err
		}
	}

	payload, merr := json.Marshal(orEmptyMap(ev.Payload))
	if merr != nil {
		return billing.LifecycleDecision{}, billing.ErrInternal("marshal lifecycle payload", merr)
	}
	var refusal any
	if decision.Outcome == billing.LifecycleRefused {
		refusal = decision.Reason
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO billing_subject_events
  (event_kind, billing_subject_id, event_id, subject_version, payload, outcome, refusal_reason)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (event_kind, billing_subject_id, event_id) DO NOTHING`,
		string(ev.Kind), ev.SubjectID, ev.EventID, ev.SubjectVersion, payload,
		string(decision.Outcome), refusal); err != nil {
		return billing.LifecycleDecision{}, translateCommitError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return billing.LifecycleDecision{}, translateCommitError(err)
	}
	committed = true
	return decision, nil
}

// applySubjectState writes the projection and the wallet-side consequences.
func (s *Store) applySubjectState(ctx context.Context, tx pgx.Tx, ev billing.LifecycleEvent, d billing.LifecycleDecision) error {
	tombstoned := d.NextState.IsTerminal()
	var mergedInto any
	if ev.Kind == billing.EventOrgMerged {
		mergedInto = ev.IntoSubjectID
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO billing_subjects
  (billing_subject_id, state, subject_version, is_personal,
   display_name, display_slug, merged_into_subject_id,
   tombstoned_at, tombstone_reason, tombstone_actor)
VALUES ($1, $2, $3, $4, nullif($5,''), nullif($6,''), $7,
        CASE WHEN $8 THEN now() ELSE NULL END,
        CASE WHEN $8 THEN $9 ELSE NULL END,
        CASE WHEN $8 THEN nullif($10,'') ELSE NULL END)
ON CONFLICT (billing_subject_id) DO UPDATE SET
  state = excluded.state,
  subject_version = excluded.subject_version,
  is_personal = billing_subjects.is_personal OR excluded.is_personal,
  display_name = coalesce(excluded.display_name, billing_subjects.display_name),
  display_slug = coalesce(excluded.display_slug, billing_subjects.display_slug),
  merged_into_subject_id = coalesce(excluded.merged_into_subject_id, billing_subjects.merged_into_subject_id),
  tombstoned_at = coalesce(billing_subjects.tombstoned_at, excluded.tombstoned_at),
  tombstone_reason = coalesce(billing_subjects.tombstone_reason, excluded.tombstone_reason),
  tombstone_actor = coalesce(billing_subjects.tombstone_actor, excluded.tombstone_actor),
  updated_at = now()`,
		ev.SubjectID, string(d.NextState), ev.SubjectVersion, ev.IsPersonal,
		ev.DisplayName, ev.DisplaySlug, mergedInto,
		tombstoned, string(ev.Kind), ev.Actor); err != nil {
		return translateCommitError(err)
	}

	switch ev.Kind {
	case billing.EventOrgCreated:
		// BS-16: provision the wallet in activation state DISABLED. PP-7: a
		// wallet MAY exist for a failed provisioning intent provided the core
		// org row exists — it sits DISABLED with a zero balance, which is the
		// same state every unenrolled org's wallet is in, so it is neither an
		// orphan nor a liability.
		if _, err := tx.Exec(ctx, `
INSERT INTO wallets (wallet_id, org_public_id, activation_state)
VALUES ($1, $2, 'DISABLED')
ON CONFLICT (org_public_id) DO NOTHING`, newUUID(), ev.SubjectID); err != nil {
			return translateCommitError(err)
		}
	case billing.EventOrgDeleted, billing.EventOrgMerged:
		// BS-8: the wallet is FROZEN and TOMBSTONED, never deleted and never
		// cascade-deleted. Deleting an org resolves to freeze + block new
		// admissions + route any residual balance through an audited manual
		// transfer or write-off — which is why the residual is left in place
		// here rather than zeroed.
		//
		// The wallet may legitimately not exist (BS-11b's delete-before-create
		// tombstone), so this is an UPDATE with no row count assertion.
		if _, err := tx.Exec(ctx, `
UPDATE wallets SET
  frozen_at = coalesce(frozen_at, now()),
  frozen_reason = coalesce(frozen_reason, $2),
  freeze_epoch = freeze_epoch + 1,
  tombstoned_at = coalesce(tombstoned_at, now()),
  tombstone_reason = coalesce(tombstone_reason, $2),
  tombstone_actor = coalesce(tombstone_actor, nullif($3,'')),
  version = version + 1,
  updated_at = now()
WHERE org_public_id = $1`, ev.SubjectID, string(ev.Kind), ev.Actor); err != nil {
			return translateCommitError(err)
		}
		// The LIFECYCLE HOLD, in the same transaction as the freeze it explains.
		//
		// Without it this freeze would be one no hold accounts for, and the first
		// dispute to close on that wallet would find an empty hold set and thaw a
		// DELETED org. A won chargeback does not un-delete an organisation, and the
		// only thing that stops it is the hold being there to be counted.
		//
		// INSERT ... SELECT from `wallets` rather than a bare INSERT, because the
		// wallet may legitimately not exist (BS-11b) and the composite FK would
		// refuse. The key is the subject id, so a delete followed by a merge does
		// not accumulate two holds for one lifecycle.
		if _, err := tx.Exec(ctx, `
INSERT INTO wallet_freeze_holds
  (wallet_id, org_public_id, hold_kind, hold_key, reason, actor, placed_at)
SELECT w.wallet_id, w.org_public_id, 'lifecycle', w.org_public_id, $2, nullif($3,''), now()
FROM wallets w
WHERE w.org_public_id = $1
ON CONFLICT (hold_kind, hold_key) WHERE released_at IS NULL DO NOTHING`,
			ev.SubjectID, string(ev.Kind), ev.Actor); err != nil {
			return translateCommitError(err)
		}
		if ev.Kind == billing.EventOrgMerged {
			// BS-9/BS-12: the merge records an ALIAS, it never rewrites a
			// financial row's billing_subject_id. The residual value and debt
			// move as explicit audited effects under one merge_id (LG-28),
			// which is B4a/D-phase work; the alias is what makes the losing
			// subject resolvable afterwards.
			if err := s.recordAliasTx(ctx, tx, billing.RecordAliasCommand{
				Kind:      billing.AliasMergedFromSubject,
				Value:     ev.SubjectID,
				SubjectID: ev.IntoSubjectID,
				Actor:     ev.Actor,
				Reason:    "org.merged " + ev.EventID,
			}); err != nil {
				return err
			}
		}
	case billing.EventOrgArchived, billing.EventOrgUnarchived, billing.EventOrgDeleteRequested,
		billing.EventOrgDeleteCancelled, billing.EventOrgRenamed:
		// recorded in the event log above; no wallet change
	}
	return nil
}

// SetFreeze is LG-20 op 12: the MANUAL freeze verb. It writes no ledger effect
// and bumps freeze_epoch (AZ-34).
//
// It operates on one hold — `manual:operator` — rather than on `frozen_at`
// directly, and that is the B4a change with a consequence worth stating: an
// unfreeze here releases the OPERATOR's hold and leaves a wallet frozen if a
// dispute is still holding it. That is the intended answer. The alternative —
// letting a manual unfreeze clear a chargeback's freeze as a side effect — is
// the over-clearing this PR exists to close, and it would be reachable by an
// operator who only meant to undo their own action.
//
// An operator who genuinely needs to clear somebody else's hold uses
// `Force`, which is audited and names every hold it released.
func (s *Store) SetFreeze(ctx context.Context, cmd billing.FreezeCommand) (billing.Wallet, error) {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return billing.Wallet{}, err
	}
	if cmd.Reason == "" {
		return billing.Wallet{}, billing.ErrInvalidRequest("a freeze change must carry a reason")
	}
	if cmd.Freeze {
		res, err := s.AcquireFreezeHold(ctx, billing.AcquireFreezeHoldCommand{
			SubjectID: cmd.SubjectID,
			Kind:      billing.FreezeHoldManual,
			Key:       billing.ManualFreezeHoldKey(cmd.SubjectID),
			Reason:    cmd.Reason,
			Actor:     cmd.Actor,
			Now:       cmd.Now,
		})
		return res.Wallet, err
	}
	res, err := s.ReleaseFreezeHold(ctx, billing.ReleaseFreezeHoldCommand{
		SubjectID: cmd.SubjectID,
		Kind:      billing.FreezeHoldManual,
		Key:       billing.ManualFreezeHoldKey(cmd.SubjectID),
		Reason:    cmd.Reason,
		Actor:     cmd.Actor,
		Force:     cmd.Force,
		Now:       cmd.Now,
	})
	return res.Wallet, err
}

// ResolveAlias implements BS-12c's three-valued resolver.
func (s *Store) ResolveAlias(ctx context.Context, kind billing.AliasKind, value string) (string, billing.AliasResolution, error) {
	var subject string
	var retired bool
	err := s.pool.QueryRow(ctx, `
SELECT billing_subject_id, retired
FROM billing_subject_aliases
WHERE alias_kind = $1 AND alias_value = $2 AND superseded_at IS NULL`,
		string(kind), value).Scan(&subject, &retired)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Never expected under BS-12b (the supersede and the insert share a
		// transaction, so there is always exactly one active row). Reported as
		// UNKNOWN, which the caller must treat as a P1 rather than as
		// "provision a new subject".
		return "", billing.AliasUnknown, nil
	case err != nil:
		return "", billing.AliasUnknown, billing.ErrInternal("resolve alias", err)
	case retired:
		// Deliberately NOT UNKNOWN. An unknown reference is what triggers a
		// provisioning or new-subject path, so falling through would let a
		// deprecated external id acquire a second wallet.
		return subject, billing.AliasGone, nil
	default:
		return subject, billing.AliasResolved, nil
	}
}

// RecordAlias inserts a new alias version.
func (s *Store) RecordAlias(ctx context.Context, cmd billing.RecordAliasCommand) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.ErrInternal("begin alias", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := s.recordAliasTx(ctx, tx, cmd); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return translateCommitError(err)
	}
	committed = true
	return nil
}

// recordAliasTx is BS-12b: the supersede and the insert occur in ONE
// transaction, and the transaction re-asserts EXACTLY one active row before
// commit.
//
// The partial unique index gives AT MOST one active row, which is not the same
// guarantee — it permits ZERO. Superseding the old row and inserting the new one
// as two statements leaves a window in which the alias resolves to nothing, and
// a crash between them makes that window permanent: a silently unresolvable
// alias, which for an inbound Stripe or external reference means a payment that
// cannot be attributed to any subject.
func (s *Store) recordAliasTx(ctx context.Context, tx pgx.Tx, cmd billing.RecordAliasCommand) error {
	if cmd.Value == "" {
		return billing.ErrInvalidRequest("an alias needs a value")
	}
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return err
	}
	// BS-15: an alias MUST NOT be created from a value that is already the
	// canonical id of a DIFFERENT live subject — otherwise a merge alias could
	// shadow a live wallet.
	var shadowed bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM billing_subjects
               WHERE billing_subject_id = $1 AND state NOT IN ('DELETED','MERGED_AWAY'))`,
		cmd.Value).Scan(&shadowed); err != nil {
		return billing.ErrInternal("check alias shadowing", err)
	}
	if shadowed && cmd.Value != cmd.SubjectID {
		return billing.ErrConflict("alias_shadows_live_subject",
			"alias value "+cmd.Value+" is the canonical id of a live subject (BS-15)",
			"BS-15", billingcontract.AlertPage)
	}

	var priorID *int64
	var priorVersion int
	err := tx.QueryRow(ctx, `
SELECT id, version FROM billing_subject_aliases
WHERE alias_kind = $1 AND alias_value = $2 AND superseded_at IS NULL
FOR UPDATE`, string(cmd.Kind), cmd.Value).Scan(&priorID, &priorVersion)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return billing.ErrInternal("read active alias", err)
	}
	if priorVersion > 0 && (cmd.Actor == "" || cmd.Reason == "") {
		// BS-12a: re-pointing an alias changes which customer a future inbound
		// reference resolves to, so it is permitted but never silent.
		return billing.ErrInvalidRequest("superseding an alias requires an actor and a reason (BS-12a)")
	}

	var newID int64
	if err := tx.QueryRow(ctx, `
INSERT INTO billing_subject_aliases
  (alias_kind, alias_value, version, billing_subject_id, retired, actor, reason)
VALUES ($1, $2, $3, $4, $5, nullif($6,''), nullif($7,''))
RETURNING id`,
		string(cmd.Kind), cmd.Value, priorVersion+1, cmd.SubjectID, cmd.Retired,
		cmd.Actor, cmd.Reason).Scan(&newID); err != nil {
		return translateCommitError(err)
	}
	if priorID != nil {
		// The only in-place write BS-14 permits on an alias row, and only once.
		if _, err := tx.Exec(ctx, `
UPDATE billing_subject_aliases SET superseded_at = now(), superseded_by = $2 WHERE id = $1`,
			*priorID, newID); err != nil {
			return translateCommitError(err)
		}
	}

	var active int
	if err := tx.QueryRow(ctx, `
SELECT count(*) FROM billing_subject_aliases
WHERE alias_kind = $1 AND alias_value = $2 AND superseded_at IS NULL`,
		string(cmd.Kind), cmd.Value).Scan(&active); err != nil {
		return billing.ErrInternal("re-assert alias uniqueness", err)
	}
	if active != 1 {
		return billing.ErrInvariant("BS-12b",
			"alias would be left with "+itoa(active)+" active rows; exactly one is required")
	}
	return nil
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
