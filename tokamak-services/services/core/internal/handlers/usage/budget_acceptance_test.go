package usage

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/usagelimits"
)

func TestBudgetUnknownModelProducesUnprocessableEntity(t *testing.T) {
	response := httptest.NewRecorder()
	request, _ := gin.CreateTestContext(response)
	writeUsageLimitWriteError(request, fmt.Errorf("catalog validation: %w", &usagelimits.UnknownModelsError{Models: []string{"unknown-opus"}}))
	require.Equal(t, http.StatusUnprocessableEntity, response.Code)
	var body struct {
		Error  string   `json:"error"`
		Models []string `json:"unknown_models"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Equal(t, "unknown_model", body.Error)
	require.Equal(t, []string{"unknown-opus"}, body.Models)
}
