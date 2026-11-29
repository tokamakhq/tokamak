package ledger

import (
	"context"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The freeze, as a set of named holds (B4a; see billing.FreezeHoldKind for why a
// reason string could not do the job).
//
// `wallets.frozen_at` / `frozen_reason` stay as the MATERIALIZED view of that
// set, for the reason every other aggregate on that row is materialized: the
// admission path reads the wallet under one lock and must not need a join to
// answer "is this org frozen". The holds table is the history; the columns are
// the current answer; and the two are written in the same transaction, so they
// cannot drift.

// AcquireFreezeHold is the typed freeze operation (LG-20 op 12, B4a shape).
//
// It writes no ledger effect — a freeze moves no money — and it bumps
// `freeze_epoch` only on the transition into frozen (AZ-34): the epoch
// invalidates every outstanding status lease with a lower epoch, and doing that
// twice for one freeze would invalidate a second round of leases for no reason.
func (s *Store) AcquireFreezeHold(ctx context.Context, cmd billing.AcquireFreezeHoldCommand) (billing.FreezeResult, error) {
	if err := cmd.Validate(); err != nil {
		return billing.FreezeResult{}, err
	}
	if cmd.Kind == billing.FreezeHoldDispute {
		// A DISPUTE hold is internal. It is taken by the reversal path, keyed on the
		// reversal's own id, inside the transaction that applies the debit and with
		// the wallet already locked — so the key and the wallet cannot disagree.
		//
		// Exposing it here would let any caller attach a dispute id to any wallet,
		// and the active-hold key is global (a dispute id is global at the provider),
		// so the FIRST caller would win: the real chargeback would then find the hold
		// owned by a foreign wallet and refuse forever. The generic verb therefore
		// refuses the one kind whose key is not the caller's to choose.
		return billing.FreezeResult{}, billing.ErrInvalidRequest(
			"a dispute freeze hold is taken by the dispute settlement, not by the generic freeze verb")
	}
	var out billing.FreezeResult
	wallet, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		var err error
		out, err = t.acquireFreezeHold(ctx, cmd)
		return err
	})
	if err != nil {
		return billing.FreezeResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// ReleaseFreezeHold releases one hold, or every hold under an audited override.
//
// The wallet is thawed exactly when the LAST hold goes: "unfreeze only if no
// other open dispute holds the wallet" is not a check this code performs, it is
// the shape of the data.
func (s *Store) ReleaseFreezeHold(ctx context.Context, cmd billing.ReleaseFreezeHoldCommand) (billing.FreezeResult, error) {
	if err := cmd.Validate(); err != nil {
		return billing.FreezeResult{}, err
	}
	var out billing.FreezeResult
	wallet, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		var err error
		out, err = t.releaseFreezeHold(ctx, cmd)
		return err
	})
	if err != nil {
		return billing.FreezeResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// ListFreezeHolds returns a wallet's holds, active first and oldest first inside
// each group. It backs the ops surface's "why is this wallet frozen".
func (s *Store) ListFreezeHolds(ctx context.Context, subjectID string, activeOnly bool) ([]billing.FreezeHold, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
SELECT hold_id, wallet_id::text, org_public_id, hold_kind, hold_key, reason,
       coalesce(actor,''), placed_at, released_at, coalesce(release_reason,''),
       coalesce(release_actor,'')
FROM wallet_freeze_holds
WHERE org_public_id = $1
  AND ($2::bool IS NOT TRUE OR released_at IS NULL)
ORDER BY (released_at IS NULL) DESC, placed_at ASC, hold_id ASC`, subjectID, activeOnly)
	if err != nil {
		return nil, billing.ErrInternal("list freeze holds", err)
	}
	defer rows.Close()
	var out []billing.FreezeHold
	for rows.Next() {
		var h billing.FreezeHold
		var kind string
		if err := rows.Scan(&h.HoldID, &h.WalletID, &h.SubjectID, &kind, &h.Key, &h.Reason,
			&h.Actor, &h.PlacedAt, &h.ReleasedAt, &h.ReleaseReason, &h.ReleaseActor); err != nil {
			return nil, billing.ErrInternal("scan freeze hold", err)
		}
		h.Kind = billing.FreezeHoldKind(kind)
		out = append(out, h)
	}
	return out, rows.Err()
}

// acquireFreezeHold is the in-transaction half, so a dispute settlement can take
// the hold in the SAME transaction as the reversal it belongs to.
//
// That atomicity is the point: a debit committed without its freeze would leave a
// wallet that has been charged back and is still admitting traffic, and a freeze
// committed without its debit would refuse a customer for a reversal that has not
// happened. Neither is recoverable by a retry, because the retry has no way to
// know which half landed.
func (t *txn) acquireFreezeHold(ctx context.Context, cmd billing.AcquireFreezeHoldCommand) (billing.FreezeResult, error) {
	var out billing.FreezeResult
	if t.wallet == nil {
		return out, billing.ErrInternal("a freeze hold needs a locked wallet", nil)
	}
	// THE OVERRIDE, HONOURED.
	//
	// A dispute stays open at the provider for weeks after an operator decides this
	// customer should keep trading. Every redelivery of `charge.dispute.created`,
	// and every reconcile sweep that re-reads the dispute, arrives at the same true
	// conclusion — "this dispute is open" — and the first version of this function
	// acted on it and re-froze the wallet. The operator's audited decision was
	// undone by a retry, with nothing in the logs that looked like a decision.
	//
	// Only DISPUTE holds are suppressed. The other kinds are placed by an explicit
	// caller — an org.deleted lifecycle freeze, an operator's own manual freeze — and
	// an explicit request to freeze must be honoured even after an earlier override;
	// a deleted org that keeps trading because somebody once thawed it is a worse
	// outcome than a re-freeze.
	// It is also bounded IN TIME by the withdrawal it covers — see
	// billing.AcquireFreezeHoldCommand.OverrideFloor for the inquiry-that-escalates
	// sequence that makes an unbounded suppression wrong.
	if cmd.Kind == billing.FreezeHoldDispute {
		overrideVersion, overridden, oerr := t.freezeHoldOverride(ctx, cmd.Kind, cmd.Key)
		if oerr != nil {
			return out, oerr
		}
		// `>=` rather than `>`: equality would mean the override and the withdrawal
		// were decided at the same wallet version, which the lock makes unreachable —
		// every transaction on this path mutates the row and therefore advances it. It
		// is written this way so that IF it ever happened, the operator's decision
		// wins rather than being silently discarded.
		if overridden && overrideVersion >= cmd.OverrideFloorVersion {
			out.Suppressed = true
			out.RemainingHolds, oerr = t.countActiveFreezeHolds(ctx)
			return out, oerr
		}
	}
	// ON CONFLICT against the PARTIAL unique index — the predicate is repeated so
	// Postgres can infer it. A conflict means an ACTIVE hold already exists for
	// this (kind, key), which for a redelivered dispute event is the ordinary case.
	tag, err := t.tx.Exec(ctx, `
INSERT INTO wallet_freeze_holds
  (wallet_id, org_public_id, hold_kind, hold_key, reason, actor, placed_at)
VALUES ($1, $2, $3, $4, $5, nullif($6,''), $7)
ON CONFLICT (hold_kind, hold_key) WHERE released_at IS NULL DO NOTHING`,
		t.wallet.WalletID, t.wallet.OrgPublicID, string(cmd.Kind), cmd.Key,
		cmd.Reason, cmd.Actor, t.now)
	if err != nil {
		return out, translateCommitError(err)
	}
	out.Changed = tag.RowsAffected() == 1
	if !out.Changed {
		// The hold exists. Whose? A dispute id is global at the provider, so an
		// active hold under this key on ANOTHER wallet means the same chargeback is
		// being attributed to two subjects — one of which is wrong, and neither of
		// which we can pick. The refusal is what stops a foreign dispute from
		// silently sharing another org's freeze.
		var owner string
		if err := t.tx.QueryRow(ctx, `
SELECT wallet_id::text FROM wallet_freeze_holds
WHERE hold_kind = $1 AND hold_key = $2 AND released_at IS NULL`,
			string(cmd.Kind), cmd.Key).Scan(&owner); err != nil {
			return out, billing.ErrInternal("read the conflicting freeze hold", err)
		}
		if owner != t.wallet.WalletID {
			return out, billing.ErrConflict("freeze_hold_foreign_wallet",
				"freeze hold "+string(cmd.Kind)+":"+cmd.Key+" is already held by another wallet",
				"B4a-freeze-holds", billingcontract.AlertPage)
		}
	}
	froze, remaining, err := t.syncFreezeColumns(ctx)
	if err != nil {
		return out, err
	}
	out.FrozeWallet, out.RemainingHolds = froze, remaining
	return out, nil
}

// releaseFreezeHold is the in-transaction half of the release.
func (t *txn) releaseFreezeHold(ctx context.Context, cmd billing.ReleaseFreezeHoldCommand) (billing.FreezeResult, error) {
	var out billing.FreezeResult
	if t.wallet == nil {
		return out, billing.ErrInternal("a freeze release needs a locked wallet", nil)
	}
	if cmd.Force {
		return t.forceReleaseFreezeHolds(ctx, cmd)
	}
	// WALLET-SCOPED, so a release cannot clear a hold on another subject even if
	// the caller names the right key. `released_at IS NULL` makes the second
	// release of one hold a no-op rather than a rewrite of history — the trigger
	// would RAISE on a second stamp, and a RAISE would abort a transaction that is
	// otherwise a correct replay.
	// `t.now`, not `cmd.Now`: the release stamp comes from the TRANSACTION's clock,
	// sampled after the lock, exactly as the acquire's does. A caller-supplied
	// instant decides whether `released_at >= placed_at` holds — a zero or stale one
	// makes the constraint fail on every retry, and a future one records a release
	// that has not happened yet while clearing the freeze now.
	tag, err := t.tx.Exec(ctx, `
UPDATE wallet_freeze_holds
SET released_at = $4, release_reason = $5, release_actor = nullif($6,'')
WHERE hold_kind = $1 AND hold_key = $2 AND wallet_id = $3 AND released_at IS NULL`,
		string(cmd.Kind), cmd.Key, t.wallet.WalletID, t.now, cmd.Reason, cmd.Actor)
	if err != nil {
		return out, translateCommitError(err)
	}
	out.Changed = tag.RowsAffected() == 1
	if !out.Changed {
		// Nothing to release: either the hold was released already (a redelivered
		// close, which is the ordinary case) or it never existed. Either way the
		// frozen columns are LEFT ALONE. Deriving "no holds, so thaw" from a release
		// that released nothing is how a wallet frozen by a hand-written UPDATE — or
		// by a bug — would be thawed by an unrelated dispute closing.
		out.RemainingHolds, err = t.countActiveFreezeHolds(ctx)
		return out, err
	}
	thawed, remaining, err := t.syncFreezeColumns(ctx)
	if err != nil {
		return out, err
	}
	out.ThawedWallet, out.RemainingHolds = thawed, remaining
	return out, nil
}

// forceReleaseFreezeHolds is the audited operator override.
//
// It releases EVERY active hold and clears the frozen columns unconditionally,
// which is the one path that can resolve a `legacy` hold or a wallet frozen
// before this table existed. It is deliberately not reachable without an actor
// and a reason (billing.ReleaseFreezeHoldCommand.Validate).
func (t *txn) forceReleaseFreezeHolds(ctx context.Context, cmd billing.ReleaseFreezeHoldCommand) (billing.FreezeResult, error) {
	var out billing.FreezeResult
	// `force_released` is stamped here, and it is what stops the next redelivery
	// from undoing this decision: the dispute is still open at the provider, so the
	// settlement would otherwise re-derive the freeze and place a fresh hold. The
	// marker is per hold, so the override covers the disputes it was granted for and
	// not a future one.
	rows, err := t.tx.Query(ctx, `
UPDATE wallet_freeze_holds
SET released_at = $2, release_reason = $3, release_actor = $4,
    force_released = TRUE, release_wallet_version = $5
WHERE wallet_id = $1 AND released_at IS NULL
RETURNING hold_kind || ':' || hold_key`,
		t.wallet.WalletID, t.now, cmd.Reason, cmd.Actor, t.wallet.Version)
	if err != nil {
		return out, translateCommitError(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return out, billing.ErrInternal("scan released freeze hold", err)
		}
		out.ReleasedHolds = append(out.ReleasedHolds, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, billing.ErrInternal("release freeze holds", err)
	}
	out.Changed = len(out.ReleasedHolds) > 0
	if out.Changed {
		// The wallet row must be TOUCHED whenever holds move, so that `version`
		// advances. It is the causal token the override comparison rests on, and a
		// release that left the version alone could share a version with the debit that
		// came after it — which is exactly the ambiguity moving off timestamps was for.
		t.freezeReasonMoved = true
	}
	if t.wallet.Frozen() {
		if _, err := t.tx.Exec(ctx,
			`UPDATE wallets SET frozen_at = NULL, frozen_reason = NULL WHERE org_public_id = $1`,
			t.wallet.OrgPublicID); err != nil {
			return out, translateCommitError(err)
		}
		// AZ-34: an UNFREEZE bumps the epoch too. A lease issued while the wallet
		// was frozen carried status FROZEN, and leaving it valid would keep refusing
		// traffic for an org that is no longer frozen.
		t.bumpFreeze = true
		t.wallet.FrozenAt, t.wallet.FrozenReason = nil, ""
		out.ThawedWallet = true
		out.Changed = true
	}
	return out, nil
}

// syncFreezeColumns makes `wallets.frozen_at` / `frozen_reason` agree with the
// hold set, and reports the transition.
//
// The reason always names the OLDEST ACTIVE hold, so it never names a hold that
// has been released: a frozen wallet whose reason says "dispute A" after A was
// won and B is still open would send an operator to the wrong dispute.
func (t *txn) syncFreezeColumns(ctx context.Context) (changed bool, remaining int, err error) {
	var reason string
	err = t.tx.QueryRow(ctx, `
SELECT count(*)::int,
       coalesce((SELECT reason FROM wallet_freeze_holds
                 WHERE wallet_id = $1 AND released_at IS NULL
                 ORDER BY placed_at ASC, hold_id ASC LIMIT 1), '')
FROM wallet_freeze_holds
WHERE wallet_id = $1 AND released_at IS NULL`, t.wallet.WalletID).Scan(&remaining, &reason)
	if err != nil {
		return false, 0, billing.ErrInternal("count active freeze holds", err)
	}

	switch {
	case remaining > 0 && !t.wallet.Frozen():
		if _, err := t.tx.Exec(ctx, `
UPDATE wallets SET frozen_at = $2, frozen_reason = $3 WHERE org_public_id = $1`,
			t.wallet.OrgPublicID, t.now, reason); err != nil {
			return false, remaining, translateCommitError(err)
		}
		at := t.now
		t.wallet.FrozenAt, t.wallet.FrozenReason = &at, reason
		t.bumpFreeze = true
		return true, remaining, nil
	case remaining == 0 && t.wallet.Frozen():
		if _, err := t.tx.Exec(ctx,
			`UPDATE wallets SET frozen_at = NULL, frozen_reason = NULL WHERE org_public_id = $1`,
			t.wallet.OrgPublicID); err != nil {
			return false, remaining, translateCommitError(err)
		}
		t.wallet.FrozenAt, t.wallet.FrozenReason = nil, ""
		t.bumpFreeze = true
		return true, remaining, nil
	case remaining > 0 && t.wallet.FrozenReason != reason:
		// Still frozen, different owner. Not a transition — no epoch bump, because
		// no lease's answer changes — but the reason is re-pointed at whoever holds
		// it now.
		if _, err := t.tx.Exec(ctx, `
UPDATE wallets SET frozen_reason = $2 WHERE org_public_id = $1`,
			t.wallet.OrgPublicID, reason); err != nil {
			return false, remaining, translateCommitError(err)
		}
		t.wallet.FrozenReason = reason
		// The wallet row was touched, so the flush must run: without a dirty marker
		// the UPDATE above would be the only write and `version` would not move,
		// leaving a caller's cached copy claiming a reason that is no longer true.
		t.freezeReasonMoved = true
		return false, remaining, nil
	}
	return false, remaining, nil
}

// freezeHoldOverride reports the wallet VERSION at which an operator's audited
// override last released this exact hold.
//
// The version is what the caller needs, not a boolean: an override only covers
// what had already happened when it was granted (see OverrideFloorVersion). The
// LATEST one wins, because a second override is a second, better-informed decision.
//
// Wallet-scoped on purpose: an override granted on one subject's wallet says
// nothing about another's, and a global read would let one org's override suppress
// a freeze that belongs to somebody else's chargeback.
func (t *txn) freezeHoldOverride(
	ctx context.Context, kind billing.FreezeHoldKind, key string,
) (int64, bool, error) {
	var version *int64
	if err := t.tx.QueryRow(ctx, `
SELECT max(release_wallet_version) FROM wallet_freeze_holds
WHERE wallet_id = $1 AND hold_kind = $2 AND hold_key = $3 AND force_released`,
		t.wallet.WalletID, string(kind), key).Scan(&version); err != nil {
		return 0, false, billing.ErrInternal("check a freeze-hold override", err)
	}
	if version == nil {
		return 0, false, nil
	}
	return *version, true, nil
}

func (t *txn) countActiveFreezeHolds(ctx context.Context) (int, error) {
	var n int
	if err := t.tx.QueryRow(ctx,
		`SELECT count(*)::int FROM wallet_freeze_holds WHERE wallet_id = $1 AND released_at IS NULL`,
		t.wallet.WalletID).Scan(&n); err != nil {
		return 0, billing.ErrInternal("count active freeze holds", err)
	}
	return n, nil
}

// disputeFreezeReason is the single place a dispute's hold reason is spelled, so
// the writer and every reader agree.
func disputeFreezeReason(disputeID string) string { return "dispute " + disputeID }

// freezeHoldForDispute is the hold a dispute takes: kind `dispute`, keyed on the
// provider's dispute id, so the release can only ever clear its own.
//
// `debitVersion` is the wallet version this dispute's withdrawal was decided at,
// and it bounds any audited override (see OverrideFloorVersion). Zero means nothing
// has been withdrawn under this id yet — an inquiry — and an override there covers
// everything the operator could have known about.
func freezeHoldForDispute(
	subjectID, disputeID string, debitVersion int64, now time.Time,
) billing.AcquireFreezeHoldCommand {
	return billing.AcquireFreezeHoldCommand{
		SubjectID:            subjectID,
		Kind:                 billing.FreezeHoldDispute,
		Key:                  disputeID,
		Reason:               disputeFreezeReason(disputeID),
		Now:                  now,
		OverrideFloorVersion: debitVersion,
	}
}
