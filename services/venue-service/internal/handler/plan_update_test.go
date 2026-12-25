package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/acme/venue-service/internal/handler"
	"github.com/acme/venue-service/internal/repository"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const planOwner = "00000000-0000-0000-0000-000000000001"

// planRequest sends body to the plan routes over a stored auto-assigned,
// section-priced plan and returns what reached the repository.
func planRequest(t *testing.T, method, path string, body map[string]any) (*httptest.ResponseRecorder, *repository.SeatingPlan) {
	t.Helper()
	var written *repository.SeatingPlan
	plans := &stubPlanRepo{
		findByIDFn: func(context.Context, string) (*repository.SeatingPlan, error) {
			return &repository.SeatingPlan{
				ID: "plan-1", VenueID: "venue-1", TicketID: "ticket-1", OrganizerID: planOwner,
				Name: "Old", Status: repository.PlanStatusDraft, MaxSeatsPerOrder: 4,
				AssignmentMode: "auto", PricingMode: "section",
			}, nil
		},
		updateFn: func(_ context.Context, p *repository.SeatingPlan) error { written = p; return nil },
		createFn: func(_ context.Context, p *repository.SeatingPlan) error { written = p; return nil },
	}
	e := newEcho()
	handler.NewPlanHandler(plans, &nopSectionRepo{}, newSignatureValidator(), zap.NewNop()).
		RegisterRoutes(e.Group("/api/seating-plans"))
	req := httptest.NewRequest(method, path, jsonBody(t, body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("X-User-Id", planOwner)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec, written
}

func TestPlanUpdate_OmittedFieldsKeepTheirStoredValues(t *testing.T) {
	rec, written := planRequest(t, http.MethodPut, "/api/seating-plans/plan-1", map[string]any{"name": "New"})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, written)
	assert.Equal(t, "New", written.Name)
	assert.Equal(t, "auto", written.AssignmentMode)
	assert.Equal(t, "section", written.PricingMode)
	assert.Equal(t, 4, written.MaxSeatsPerOrder)

	var got repository.SeatingPlan
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "venue-1", got.VenueID)
	assert.Equal(t, repository.PlanStatusDraft, got.Status)
}

func TestPlanUpdate_SuppliedFieldsReplaceStoredValues(t *testing.T) {
	rec, written := planRequest(t, http.MethodPut, "/api/seating-plans/plan-1", map[string]any{
		"name": "New", "assignmentMode": "manual", "pricingMode": "seat", "maxSeatsPerOrder": 6,
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "manual", written.AssignmentMode)
	assert.Equal(t, "seat", written.PricingMode)
	assert.Equal(t, 6, written.MaxSeatsPerOrder)
}

func TestPlanWrite_InvalidValuesReturn400WithoutWriting(t *testing.T) {
	create := func(field string, value any) map[string]any {
		return map[string]any{"venueId": "venue-1", "ticketId": "ticket-1", "name": "New", field: value}
	}
	update := func(field string, value any) map[string]any {
		return map[string]any{"name": "New", field: value}
	}
	const (
		assignment = `assignmentMode must be "manual" or "auto"`
		pricing    = `pricingMode must be "single", "section" or "seat"`
		maxSeats   = "maxSeatsPerOrder must be greater than 0"
	)
	cases := []struct {
		name, method, path, message string
		body                        map[string]any
	}{
		{"create assignment mode", http.MethodPost, "/api/seating-plans", assignment, create("assignmentMode", "AUTO")},
		{"create pricing mode", http.MethodPost, "/api/seating-plans", pricing, create("pricingMode", "flat")},
		{"update assignment mode", http.MethodPut, "/api/seating-plans/plan-1", assignment, update("assignmentMode", "random")},
		{"update pricing mode", http.MethodPut, "/api/seating-plans/plan-1", pricing, update("pricingMode", "flat")},
		{"update zero seat limit", http.MethodPut, "/api/seating-plans/plan-1", maxSeats, update("maxSeatsPerOrder", 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, written := planRequest(t, tc.method, tc.path, tc.body)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			var got map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, tc.message, got["error"])
			assert.Nil(t, written)
		})
	}
}
