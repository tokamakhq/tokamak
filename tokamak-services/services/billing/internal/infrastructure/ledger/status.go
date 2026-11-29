package ledger

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
)

// ReadSubjectStatus reads the wallet and its lifecycle state in ONE statement.
//
// # Why one statement rather than two reads
//
// Two reads would be two MVCC snapshots. A freeze commits between them and the
// answer carries the pre-freeze `frozen_at` with the post-freeze `freeze_epoch`
// — or the reverse — which is a status lease that says OK while carrying the
// epoch bump that was supposed to invalidate it. AZ-34's whole mechanism is that
// the epoch and the state it describes travel together, so they are read
// together. A single statement sees one snapshot by construction, with no
// explicit transaction and no lock: this is a hot read on the admission path and
// it must not queue behind a wallet writer.
//
// # Why the join is INNER
//
// `wallets.org_public_id` has an FK to `billing_subjects`, so a wallet without a
// lifecycle row is not constructible today — but reading it as an OUTER join and
// defaulting the state would make the day that constraint is relaxed a silent
// admission of a subject whose state nobody knows. An inner join makes the
// impossible case answer "no wallet" (503) rather than "ACTIVE".
func (s *Store) ReadSubjectStatus(ctx context.Context, subjectID string) (billing.SubjectStatusSnapshot, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.SubjectStatusSnapshot{}, err
	}
	row := s.pool.QueryRow(ctx, `
SELECT `+walletStatusColumns+`
FROM wallets w
JOIN billing_subjects s ON s.billing_subject_id = w.org_public_id
WHERE w.org_public_id = $1`, subjectID)

	var out billing.SubjectStatusSnapshot
	wallet, err := scanWalletWithExtra(row, &out.SubjectState)
	if errors.Is(err, pgx.ErrNoRows) {
		// The same refusal ReadWallet gives, for the same reason: a zero-valued
		// wallet reads as "funded with nothing", which is a different and
		// answerable fact from "billing has never provisioned this subject".
		return billing.SubjectStatusSnapshot{}, &billing.ProtocolError{
			Code: billing.CodeWalletNotFound, Status: 404,
			Message: "no wallet exists for this billing subject",
		}
	}
	if err != nil {
		return billing.SubjectStatusSnapshot{}, billing.ErrInternal("read subject status", err)
	}
	out.Wallet = wallet
	return out, nil
}

// walletStatusColumns is walletRowColumns qualified to the wallet alias, plus the
// subject's lifecycle state.
//
// It is derived from the shared projection rather than re-listed, so a column
// added to the wallet scan cannot be forgotten here — the two would stop lining
// up and the scan would fail loudly at the first test rather than quietly return
// a wrong field.
var walletStatusColumns = qualifyWalletColumns("w") + `, s.state`
