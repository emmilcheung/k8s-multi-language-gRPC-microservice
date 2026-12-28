package test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCatalogOffers(t *testing.T) {
	ctx := t.Context()
	f := newZoneFixture(t, startBackfillPool(t))
	mixed := autoPlan(f, "single").ID
	cheap := f.zone(mixed, fmt.Sprintf(standing, "Floor", 3, 9))
	f.zone(mixed, fmt.Sprintf(standing, "Club", 2, 65))
	f.zone(mixed, fmt.Sprintf(seated, "Gallery", 1, 2))
	seats := f.plan("single")
	f.zone(seats, fmt.Sprintf(seated, "Seats", 1, 3))
	for _, id := range []string{mixed, seats} {
		f.expect(200, "POST", id+"/activate", "")
	}
	server := grpcserver.NewVenueGrpcServer(nil, f.sections, f.plans, nil, zap.NewNop())
	req := &venuev1.ListPlanOffersRequest{PlanIds: []string{mixed, seats}}
	check := func() {
		t.Helper()
		got, err := server.ListPlanOffers(ctx, req)
		require.NoError(t, err)
		want := map[string]string{}
		for _, id := range req.PlanIds {
			if f.status(id) != "active" {
				continue
			}
			counts, err := f.sections.ListSectionAvailability(ctx, id)
			require.NoError(t, err)
			minPrice, base := "", false
			minValue := 0.0
			for _, z := range counts {
				if z.AvailableSeats == 0 {
					continue
				}
				if z.Price == nil {
					base = true
				} else {
					value, err := strconv.ParseFloat(*z.Price, 64)
					require.NoError(t, err)
					if minPrice == "" || value < minValue {
						minPrice, minValue = *z.Price, value
					}
				}
			}
			if minPrice != "" || base {
				want[id] = fmt.Sprint(minPrice, base)
			}
		}
		actual := map[string]string{}
		for _, o := range got.Offers {
			actual[o.PlanId] = fmt.Sprint(o.LowestZonePrice, o.SellsAtEventPrice)
		}
		require.Equal(t, want, actual)
	}
	check()
	upper := strings.ToUpper(mixed)
	got, err := server.ListPlanOffers(ctx, &venuev1.ListPlanOffersRequest{PlanIds: []string{upper, "not-a-plan"}})
	require.NoError(t, err)
	require.Len(t, got.Offers, 1)
	require.Equal(t, upper, got.Offers[0].PlanId)
	require.Equal(t, "9.00", got.Offers[0].LowestZonePrice)
	_, err = f.pool.Exec(ctx, "UPDATE seats SET status='SOLD' WHERE section_id=$1", cheap)
	require.NoError(t, err)
	check()
	_, err = f.pool.Exec(ctx, "UPDATE seats SET status='BLOCKED' WHERE plan_id=$1", seats)
	require.NoError(t, err)
	check()
	_, err = f.pool.Exec(ctx, "UPDATE seats SET status='SOLD' WHERE plan_id=$1", seats)
	require.NoError(t, err)
	check()
	_, err = f.pool.Exec(ctx, "UPDATE seating_plans SET status='inactive' WHERE id=$1", mixed)
	require.NoError(t, err)
	check()
	_, err = server.ListPlanOffers(ctx, &venuev1.ListPlanOffersRequest{PlanIds: make([]string, 501)})
	require.Error(t, err)
}
