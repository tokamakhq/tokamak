package passthrough

import (
	"strings"

	domainmodel "tokamak/core/internal/domain/model"
)

// CanonicalModelKey is the string every record of a forward is keyed on: the
// resolved provider model's model_public_id. The caller's own spelling is
// returned only when the resolution carried no id, so a handler can never
// end up with an empty key.
//
// The two can differ in three ways — an alias (`anthropic/claude-x[1m]` for
// `anthropic/claude-x`), the Messages dialect's bare-id normalisation
// (`claude-x` for `anthropic/claude-x`) and surrounding whitespace — and in
// each the pricing row, the usage rollups, the per-model limits and the
// access policies exist under the model_public_id alone. Recording the
// requested spelling would create an unpriced usage line and split history.
func CanonicalModelKey(requested string, providerModel *domainmodel.ProviderModel) string {
	if providerModel != nil {
		if id := strings.TrimSpace(providerModel.ModelPublicID); id != "" {
			return id
		}
	}
	return strings.TrimSpace(requested)
}
