package handler

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"

	"github.com/acme/venue-service/internal/audit"
	"github.com/acme/venue-service/internal/repository"
	"github.com/acme/venue-service/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// priceFormat is what price_tiers.price NUMERIC(12,2) holds without rounding.
var priceFormat = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,2})?$`)

const priceMessage = `price must be a decimal string such as "0" or "12.50"`

// updateZoneRequest is the body of PATCH .../sections/:sectionId. An omitted
// field keeps its value. price is raw so that null (unpriced) differs from omitted.
type updateZoneRequest struct {
	Name         *string         `json:"name"`
	Type         *string         `json:"type"`
	RowCount     *int            `json:"rowCount"`
	ColumnCount  *int            `json:"columnCount"`
	Price        json.RawMessage `json:"price"`
	DisplayOrder *int            `json:"displayOrder"`
}

type duplicateZoneRequest struct {
	Name string `json:"name"`
}

func fitsInt32(values ...*int) bool {
	for _, v := range values {
		if v != nil && (*v < math.MinInt32 || *v > math.MaxInt32) {
			return false
		}
	}
	return true
}

// changes validates the request; msg is non-empty when it is refused.
func (r updateZoneRequest) changes() (c repository.ZoneChanges, msg string) {
	if r.Name != nil && *r.Name == "" {
		return c, "name is required"
	}
	c.Name = r.Name
	if r.Type != nil {
		t := repository.SectionType(*r.Type)
		if t != repository.SectionTypeSeated && t != repository.SectionTypeGA {
			return c, "type must be 'seated' or 'ga'"
		}
		c.Type = &t
	}
	if !fitsInt32(r.RowCount, r.ColumnCount, r.DisplayOrder) {
		return c, "number out of range"
	}
	c.RowCount, c.ColumnCount, c.DisplayOrder = r.RowCount, r.ColumnCount, r.DisplayOrder
	if len(r.Price) > 0 {
		c.Price.Set = true
		if err := json.Unmarshal(r.Price, &c.Price.Price); err != nil ||
			(c.Price.Price != nil && !priceFormat.MatchString(*c.Price.Price)) {
			return c, priceMessage
		}
	}
	return c, ""
}

// zoneFields is what audit history records about a zone.
func zoneFields(s *repository.Section) map[string]any {
	if s == nil {
		return nil
	}
	return map[string]any{
		"name": s.Name, "type": string(s.Type), "rowCount": s.RowCount, "columnCount": s.ColumnCount,
		"price": s.Price, "displayOrder": s.DisplayOrder,
	}
}

// authorizeZoneWrite applies the same sign-in and plan permission checks as
// adding a section. When handled is true the response has been written.
func (h *SectionHandler) authorizeZoneWrite(c echo.Context) (planID, actorUser, actorAccount string, handled bool, err error) {
	organizerID := c.Request().Header.Get("X-User-Id")
	if organizerID == "" {
		return "", "", "", true, c.JSON(http.StatusUnauthorized, errorResponse("missing X-User-Id header"))
	}
	if !h.validator.IsValidSignature(organizerID, c.Request().Header.Get("X-User-Id-Sig")) {
		return "", "", "", true, c.JSON(http.StatusUnauthorized, errorResponse("invalid X-User-Id-Sig signature"))
	}
	planID = c.Param("planId")
	plan, actorUser, actorAccount, handled, err := h.authorizePlan(c, organizerID, planID)
	if handled {
		return "", "", "", true, err
	}
	return plan.ID, actorUser, actorAccount, false, nil
}

func (h *SectionHandler) zoneError(c echo.Context, err error, planID string) error {
	switch {
	case errors.Is(err, repository.ErrPlanNotFound):
		return c.JSON(http.StatusNotFound, errorResponse("seating plan not found"))
	case errors.Is(err, repository.ErrSectionNotFound):
		return c.JSON(http.StatusNotFound, errorResponse("section not found"))
	case errors.Is(err, repository.ErrModeLocked), errors.Is(err, repository.ErrZonePositionLocked), errors.Is(err, repository.ErrPlanNotDraft), errors.Is(err, repository.ErrZoneInUse), errors.Is(err, repository.ErrZoneHasRecords):
		return c.JSON(http.StatusConflict, errorResponse(err.Error()))
	case errors.Is(err, repository.ErrSeatSelection), errors.Is(err, repository.ErrLiveGA), errors.Is(err, repository.ErrZoneNeedsPrice), errors.Is(err, repository.ErrZoneSize), errors.Is(err, repository.ErrPriceTierNotInPlan):
		return c.JSON(http.StatusUnprocessableEntity, errorResponse(err.Error()))
	default:
		h.log.Error("zone change failed", zap.Error(err), zap.String("planId", planID))
		return c.JSON(http.StatusInternalServerError, errorResponse("internal error"))
	}
}

// UpdateSection handles PATCH /api/seating-plans/:planId/sections/:sectionId.
func (h *SectionHandler) UpdateSection(c echo.Context) error {
	planID, actorUser, actorAccount, handled, err := h.authorizeZoneWrite(c)
	if handled {
		return err
	}
	var req updateZoneRequest
	if err := bindBody(c, &req); err != nil {
		return c.JSON(http.StatusBadRequest, errorResponse("invalid request body"))
	}
	changes, msg := req.changes()
	if msg != "" {
		return c.JSON(http.StatusUnprocessableEntity, errorResponse(msg))
	}

	ctx := c.Request().Context()
	var before, after *repository.Section
	err = h.access.org.Audited(ctx, func() audit.Entry {
		a := zoneFields(after)
		a["sectionId"] = after.ID
		return service.ChangeEntry(ctx, actorUser, actorAccount, service.ActionSectionUpdate, "seating_plan:"+planID, zoneFields(before), a)
	}, func(ctx context.Context) error {
		var err error
		before, after, err = h.zones.UpdateZone(ctx, planID, c.Param("sectionId"), changes)
		return err
	})
	if err != nil {
		return h.zoneError(c, err, planID)
	}
	return c.JSON(http.StatusOK, after)
}

// DeleteSection handles DELETE /api/seating-plans/:planId/sections/:sectionId.
func (h *SectionHandler) DeleteSection(c echo.Context) error {
	planID, actorUser, actorAccount, handled, err := h.authorizeZoneWrite(c)
	if handled {
		return err
	}
	ctx := c.Request().Context()
	var deleted *repository.Section
	err = h.access.org.Audited(ctx, func() audit.Entry {
		b := zoneFields(deleted)
		b["sectionId"] = deleted.ID
		return service.ChangeEntry(ctx, actorUser, actorAccount, service.ActionSectionDelete, "seating_plan:"+planID, b, nil)
	}, func(ctx context.Context) error {
		var err error
		deleted, err = h.zones.DeleteZone(ctx, planID, c.Param("sectionId"))
		return err
	})
	if err != nil {
		return h.zoneError(c, err, planID)
	}
	return c.NoContent(http.StatusNoContent)
}

// DuplicateSection handles POST /api/seating-plans/:planId/sections/:sectionId/duplicate.
func (h *SectionHandler) DuplicateSection(c echo.Context) error {
	planID, actorUser, actorAccount, handled, err := h.authorizeZoneWrite(c)
	if handled {
		return err
	}
	var req duplicateZoneRequest
	if err := bindBody(c, &req); err != nil {
		return c.JSON(http.StatusBadRequest, errorResponse("invalid request body"))
	}
	ctx := c.Request().Context()
	source := c.Param("sectionId")
	var created *repository.Section
	err = h.access.org.Audited(ctx, func() audit.Entry {
		a := zoneFields(created)
		a["sectionId"], a["copiedFrom"] = created.ID, source
		return service.ChangeEntry(ctx, actorUser, actorAccount, service.ActionSectionDuplicate, "seating_plan:"+planID, nil, a)
	}, func(ctx context.Context) error {
		var err error
		created, err = h.zones.DuplicateZone(ctx, planID, source, req.Name)
		return err
	})
	if err != nil {
		return h.zoneError(c, err, planID)
	}
	return c.JSON(http.StatusCreated, created)
}

func (h *SectionHandler) ZoneSeats(c echo.Context) error {
	planID, _, _, handled, err := h.authorizeZoneWrite(c)
	if handled {
		return err
	}
	seats, err := h.zones.ZoneSeats(c.Request().Context(), planID, c.Param("sectionId"))
	if err != nil {
		return h.zoneError(c, err, planID)
	}
	return c.JSON(http.StatusOK, seats)
}

func (h *SectionHandler) SetClosed(c echo.Context) error {
	planID, user, account, handled, err := h.authorizeZoneWrite(c)
	if handled {
		return err
	}
	var req struct {
		Closed  *bool    `json:"closed"`
		All     bool     `json:"all"`
		SeatIDs []string `json:"seatIds"`
	}
	if err := bindBody(c, &req); err != nil || req.Closed == nil {
		return c.JSON(http.StatusBadRequest, errorResponse("provide closed and either seatIds or all"))
	}
	ctx := c.Request().Context()
	sectionID := c.Param("sectionId")
	var result repository.SeatChanges
	err = h.access.org.Audited(ctx, func() audit.Entry {
		return service.ChangeEntry(ctx, user, account, service.ActionSeatClosure, "seating_plan:"+planID, nil, map[string]any{"sectionId": sectionID, "closed": *req.Closed, "changed": result.Changed, "skipped": len(result.Skipped)})
	}, func(ctx context.Context) error {
		var err error
		result, err = h.zones.SetClosed(ctx, planID, sectionID, req.SeatIDs, req.All, *req.Closed)
		return err
	})
	if err != nil {
		return h.zoneError(c, err, planID)
	}
	return c.JSON(http.StatusOK, result)
}

func (h *SectionHandler) ReplacePausedPlan(c echo.Context) error {
	planID, user, account, handled, err := h.authorizeZoneWrite(c)
	if handled {
		return err
	}
	var req struct {
		TicketID string `json:"ticketId"`
	}
	if err := bindBody(c, &req); err != nil || req.TicketID == "" {
		return c.JSON(http.StatusBadRequest, errorResponse("ticketId is required"))
	}
	ctx := c.Request().Context()
	var id string
	err = h.access.org.Audited(ctx, func() audit.Entry {
		return service.ChangeEntry(ctx, user, account, service.ActionPlanCreate, "seating_plan:"+id, nil, map[string]any{"replacesPlanId": planID})
	}, func(ctx context.Context) error {
		var err error
		id, err = h.zones.ReplacePausedPlan(ctx, planID, req.TicketID)
		return err
	})
	if errors.Is(err, repository.ErrReplacementUnsafe) {
		return c.JSON(http.StatusConflict, errorResponse(err.Error()))
	}
	if err != nil {
		return h.zoneError(c, err, planID)
	}
	return c.JSON(http.StatusOK, map[string]string{"id": id})
}
