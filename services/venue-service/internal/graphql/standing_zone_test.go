package graph

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/acme/venue-service/internal/repository"
)

type scanPlan struct{ repository.PlanRepository }
type scanSections struct {
	repository.SectionRepository
	kind repository.SectionType
}

const scanTicket = "11111111-1111-1111-1111-111111111111"

func (scanPlan) FindByID(context.Context, string) (*repository.SeatingPlan, error) {
	return &repository.SeatingPlan{ID: "p", TicketID: scanTicket}, nil
}
func (scanSections) FindSeatsByIDs(context.Context, []string) ([]*repository.Seat, error) {
	return []*repository.Seat{{PlanID: "p", SectionID: "floor"}}, nil
}
func (s scanSections) FindSectionByID(context.Context, string) (*repository.Section, error) {
	return &repository.Section{PlanID: "p", Name: "Floor", Type: s.kind}, nil
}
func TestStandingZoneOnlyForMatchingGAPlace(t *testing.T) {
	r := Resolver{PlanRepo: scanPlan{}, SectionRepo: scanSections{kind: repository.SectionTypeGA}}
	req := httptest.NewRequest("POST", "/graphql", nil)
	req.Header.Set("X-User-Id", "scanner")
	ctx := WithHTTPRequest(t.Context(), req)
	const place = "22222222-2222-2222-2222-222222222222"
	zone, err := r.Query().StandingZone(ctx, scanTicket, place)
	require.NoError(t, err)
	require.NotNil(t, zone)
	require.Equal(t, "Floor", *zone)
	wrong, err := r.Query().StandingZone(ctx, place, place)
	require.NoError(t, err)
	require.Nil(t, wrong)
	r.SectionRepo = scanSections{kind: repository.SectionTypeSeated}
	seated, err := r.Query().StandingZone(ctx, scanTicket, place)
	require.NoError(t, err)
	require.Nil(t, seated)
}
