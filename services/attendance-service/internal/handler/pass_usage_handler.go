package handler

import (
	"context"
	"net/http"

	"github.com/acme/attendance-service/internal/security"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// PassUsagePath is for payment-service only. It is outside /api/attendance and
// /graphql, the paths Kong and the router send here, so no buyer can reach it.
const PassUsagePath = "/internal/orders/:orderId/pass-usage"

type passUsageReader interface {
	OrderHasUsedPass(ctx context.Context, orderID string) (bool, error)
}

// PassUsageHandler tells payment-service whether an order can still be refunded.
type PassUsageHandler struct {
	reader    passUsageReader
	validator *security.UserIDSignatureValidator
	log       *zap.Logger
}

// NewPassUsageHandler creates a PassUsageHandler.
func NewPassUsageHandler(reader passUsageReader, validator *security.UserIDSignatureValidator, log *zap.Logger) *PassUsageHandler {
	return &PassUsageHandler{reader: reader, validator: validator, log: log}
}

// Get answers for one order. The caller forwards the buyer's signed identity,
// as it does to order-service, which is where ownership of the order is checked.
// Passes record who holds them, not who bought them, so it cannot be checked here.
func (h *PassUsageHandler) Get(c echo.Context) error {
	userID := c.Request().Header.Get("X-User-Id")
	if userID == "" || !h.validator.IsValidSignature(userID, c.Request().Header.Get("X-User-Id-Sig")) {
		return jsonError(c, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
	}
	orderID, err := uuid.Parse(c.Param("orderId"))
	if err != nil {
		return jsonError(c, http.StatusBadRequest, "INVALID_ORDER_ID", "orderId must be a UUID")
	}

	used, err := h.reader.OrderHasUsedPass(c.Request().Context(), orderID.String())
	if err != nil {
		h.log.Error("PassUsageHandler.Get: lookup failed", zap.Error(err))
		return jsonError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
	}
	// The order is named back so the caller can tell this answer is about it.
	return c.JSON(http.StatusOK, map[string]interface{}{
		"orderId":  c.Param("orderId"),
		"passUsed": used,
	})
}
