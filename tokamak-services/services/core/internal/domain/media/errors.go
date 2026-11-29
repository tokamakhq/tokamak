package media

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"tokamak/contract/utils/platformerrors"
)

// ingestError classifies the failing operation, not its dependency's error text.
// Messages and operation names are constants; raw causes stay out of diagnostics.
func ingestError(ctx context.Context, kind platformerrors.ErrorType, operation, message string, cause error) *platformerrors.PlatformError {
	var original *platformerrors.PlatformError
	var id string
	if errors.As(cause, &original) {
		if _, err := uuid.Parse(original.UUID); err == nil {
			id = original.UUID
		}
	}
	return platformerrors.NewErrorWithContext(ctx, platformerrors.LayerDomain, kind, message, cause, id, map[string]any{"operation": operation})
}
