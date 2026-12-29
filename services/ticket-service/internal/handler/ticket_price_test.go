package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/acme/ticket-service/internal/security"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// The title is empty too, so that every request stops at validation and the
// details say whether the price was the reason.
func TestTicketPrice_ShouldStopAtWhatAnOrderHolds(t *testing.T) {
	const id = "0b0e7a52-5e0c-4b7e-9d59-0d6c5f1c2a10"
	h := NewTicketHandler(nil, zap.NewNop(), security.NewUserIDSignatureValidator(""))
	for price, allowed := range map[string]bool{
		"0": true, "24.755": true, " 9999999999.98 ": true, "9999999999.99": true, "9999999999.994": true, "000009999999999.99": true,
		"9999999999.995": false, "000009999999999.995": false, "10000000000.00": false, "10000000000.01": false, "999999999999999.9999": false, "-1": false,
	} {
		for method, call := range map[string]echo.HandlerFunc{http.MethodPost: h.Create, http.MethodPut: h.Update} {
			req := httptest.NewRequest(method, "/api/tickets/"+id, strings.NewReader(`{"title":"","price":"`+price+`"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-User-Id", "user-1")
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("id")
			c.SetParamValues(id)
			require.NoError(t, call(c))
			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "must not be empty")
			if allowed {
				assert.NotContains(t, rec.Body.String(), "9999999999.99", "%s %s", method, price)
			} else {
				assert.Contains(t, rec.Body.String(), "from 0 to 9999999999.99", "%s %s", method, price)
			}
		}
	}
}
