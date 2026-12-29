package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/acme/venue-service/internal/authz"
	"github.com/acme/venue-service/internal/handler"
	"github.com/acme/venue-service/internal/repository"
)

type tierRepoStub struct{ prices []string }

func (s *tierRepoStub) Create(_ context.Context, t *repository.PriceTier) error {
	s.prices = append(s.prices, t.Price)
	return nil
}
func (s *tierRepoStub) ListByPlan(context.Context, string) ([]*repository.PriceTier, error) {
	return nil, nil
}

type zoneRepoStub struct {
	repository.ZoneRepository
	prices []string
}

func (s *zoneRepoStub) UpdateZone(_ context.Context, _, _ string, c repository.ZoneChanges) (*repository.Section, *repository.Section, error) {
	s.prices = append(s.prices, *c.Price.Price)
	return &repository.Section{}, &repository.Section{}, nil
}

func TestPlanPrices_ShouldStopAtWhatAnOrderHolds(t *testing.T) {
	tiers, zones := &tierRepoStub{}, &zoneRepoStub{}
	plans := &stubPlanRepo{findByIDFn: func(context.Context, string) (*repository.SeatingPlan, error) {
		return &repository.SeatingPlan{ID: "p1", OrganizerID: "u1", Status: repository.PlanStatusDraft}, nil
	}}
	h := handler.NewSectionHandler(plans, nil, tiers, newSignatureValidator(), zap.NewNop()).
		WithAccess(accessFor(authz.ModeLog, &allowAll{allowed: true}, "")).WithZones(zones)
	user := map[string]string{"X-User-Id": "u1"}
	allowed := []string{"0", "9999999999.98", "9999999999.99"}
	for _, price := range append(slices.Clone(allowed), "9999999999.995", "10000000000.00", "-1", "abc") {
		tier := do(t, http.MethodPost, "/", map[string]any{"name": "VIP", "price": price}, user, h.CreatePriceTier, "planId", "p1")
		zone := do(t, http.MethodPatch, "/", map[string]any{"price": price}, user, h.UpdateSection, "planId", "sectionId", "p1", "s1")
		if slices.Contains(allowed, price) {
			assert.Equal(t, http.StatusCreated, tier.Code, price)
			assert.Equal(t, http.StatusOK, zone.Code, price)
			continue
		}
		for _, rec := range []*httptest.ResponseRecorder{tier, zone} {
			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, price)
			assert.Contains(t, rec.Body.String(), "at most 9999999999.99", price)
		}
	}
	assert.Equal(t, allowed, tiers.prices)
	assert.Equal(t, allowed, zones.prices)
}
