// Package requestpromptrepo stages request prompts for the session
// summariser, which adopts them once their session row exists.
package requestpromptrepo

import (
	"context"
	"strings"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/requestprompt"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) requestprompt.Store { return &Repository{db: db} }

// StagePrompts inserts captures in one statement; a replayed event id stores
// nothing.
func (r *Repository) StagePrompts(ctx context.Context, captures []requestprompt.Capture) error {
	if len(captures) == 0 {
		return nil
	}
	values := make([]string, 0, len(captures))
	args := make([]interface{}, 0, len(captures)*6)
	for _, c := range captures {
		values = append(values, "(?,?,?,?,?,?)")
		args = append(args, c.EventID, c.OrganizationID, c.UserID, c.SessionRowID, c.OccurredAt, c.Prompt)
	}
	err := r.db.WithContext(ctx).Exec(`INSERT INTO request_prompt_captures (event_id, organization_id, user_id, session_row_id, occurred_at, prompt)
 VALUES `+strings.Join(values, ",")+` ON CONFLICT (event_id) DO NOTHING`, args...).Error
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "request prompt staging unavailable", "b2c7e4a1-5d3f-4e8a-9c61-0f4d2a7b8e35")
	}
	return nil
}
