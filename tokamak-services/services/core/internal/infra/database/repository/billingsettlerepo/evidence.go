package billingsettlerepo

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"tokamak/contract/utils/platformerrors"

	"tokamak/core/internal/domain/billingsettle"
)

var _ billingsettle.SettlementEvidence = (*PostgresRepository)(nil)

func (r *PostgresRepository) Remember(ctx context.Context, id uuid.UUID, req billingsettle.SettleRequest) (*billingsettle.SettleRequest, error) {
	// Do not archive a stale fence or mutable lifecycle state with the evidence.
	req.Attempt = nil
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode settlement evidence: %w", err)
	}
	var rows []struct{ Payload string }
	if err := r.conn(ctx).Raw(`INSERT INTO billing_settlement_evidence(execution_id,payload)
		VALUES (?,?::jsonb) ON CONFLICT (execution_id) DO NOTHING RETURNING payload::text AS payload`, id, string(payload)).Scan(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "persist settlement evidence", err, "d96f018d-5cc5-4f0a-bbdc-d0b15d9a9f97")
	}
	if len(rows) > 0 {
		return decodeEvidence(rows[0].Payload)
	}
	// A competing insert may commit after our statement snapshot. A separate
	// SELECT sees that winner while preserving first-observation semantics.
	return r.Recall(ctx, id)
}

func (r *PostgresRepository) Recall(ctx context.Context, id uuid.UUID) (*billingsettle.SettleRequest, error) {
	var rows []struct{ Payload string }
	if err := r.conn(ctx).Raw(`SELECT payload::text AS payload FROM billing_settlement_evidence WHERE execution_id = ?`, id).Scan(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "read settlement evidence", err, "c7ea3d5a-2397-42e1-bc2a-01729897683b")
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return decodeEvidence(rows[0].Payload)
}

func decodeEvidence(payload string) (*billingsettle.SettleRequest, error) {
	var req billingsettle.SettleRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return nil, fmt.Errorf("decode settlement evidence: %w", err)
	}
	return &req, nil
}
