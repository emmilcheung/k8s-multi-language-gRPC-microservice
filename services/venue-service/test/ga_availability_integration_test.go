package test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	gqlhandler "github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	graph "github.com/acme/venue-service/internal/graphql"
	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Record full map reads so returning the right count after loading all places
// cannot accidentally satisfy the count-only test.
type observedSections struct {
	*pgrepo.SectionRepo
	seatReads int
}

func (r *observedSections) FindSeatsBySection(ctx context.Context, id string) ([]*repository.Seat, error) {
	r.seatReads++
	return r.SectionRepo.FindSeatsBySection(ctx, id)
}

func TestGAAvailability(t *testing.T) {
	ctx := context.Background()
	f := newZoneFixture(t, startBackfillPool(t))
	p := autoPlan(f, "single")
	floor := f.zone(p.ID, fmt.Sprintf(standing, "Floor", 8, 25))
	balcony := f.zone(p.ID, fmt.Sprintf(seated, "Balcony", 1, 2))
	f.expect(200, "POST", p.ID+"/activate", "")
	sections := &observedSections{SectionRepo: f.sections}
	srv := gqlhandler.New(graph.NewExecutableSchema(graph.Config{Resolvers: &graph.Resolver{PlanRepo: f.plans, SectionRepo: sections}}))
	srv.AddTransport(transport.POST{})
	read := func(withSeats bool) []any {
		const query = `query Availability($id:ID!,$full:Boolean!){
		  seatingPlan(id:$id){sections{id name type price left:availableSeats ...Details}}
		}
		fragment Details on Section { places:seats @include(if:$full){id status} }`
		body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"id": p.ID, "full": withSeats}})
		require.NoError(t, err)
		code, out := f.serve(srv, f.owner, "POST", "/graphql", string(body))
		require.Equal(t, 200, code)
		require.Empty(t, out["errors"])
		return out["data"].(map[string]any)["seatingPlan"].(map[string]any)["sections"].([]any)
	}
	check := func(left int) {
		t.Helper()
		require.Equal(t, []any{
			map[string]any{"id": floor, "name": "Floor", "type": "GA", "price": "25.00", "left": float64(left)},
			map[string]any{"id": balcony, "name": "Balcony", "type": "SEATED", "price": nil, "left": float64(2)},
		}, read(false))
		require.Zero(t, sections.seatReads)
	}
	check(8)
	f.expect(200, "PATCH", p.ID+"/sections/"+floor, `{"columnCount":6}`)
	check(6)
	free, err := f.sections.GetAvailableSeatsInSection(ctx, floor)
	require.NoError(t, err)
	buyer := uuid.NewString()
	held := []string{free[0].ID}
	require.NoError(t, f.sections.HoldSeats(ctx, p.ID, held, buyer, time.Now().Add(time.Hour), 0))
	check(5)
	repo := pgrepo.NewReservationRepo(f.pool)
	venue := grpcserver.NewVenueGrpcServer(repo, f.sections, f.plans, &stubTicketClient{}, zap.NewNop())
	res, err := venue.AutoAssignAndReserve(ctx, gaRequest(p, floor, 3))
	require.NoError(t, err)
	require.True(t, res.Success)
	check(2)
	require.NoError(t, repo.FinalizeReservation(ctx, res.ReservationId, uuid.NewString()))
	check(2)
	last, err := venue.AutoAssignAndReserve(ctx, gaRequest(p, floor, 2))
	require.NoError(t, err)
	require.True(t, last.Success)
	check(0)
	require.NoError(t, repo.ReleaseReservation(ctx, last.ReservationId, "CANCELLED"))
	require.NoError(t, f.sections.ReleaseHold(ctx, held, buyer))
	check(3)
	full := read(true)
	require.Equal(t, float64(3), full[0].(map[string]any)["left"])
	require.Len(t, full[0].(map[string]any)["places"], 8)
	require.Len(t, full[1].(map[string]any)["places"], 2)
}
