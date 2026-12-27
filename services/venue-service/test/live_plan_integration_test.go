package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLivePlan(t *testing.T) {
	pool := startBackfillPool(t)
	for _, paused := range []bool{false, true} {
		name := "selling"
		if paused {
			name = "paused"
		}
		t.Run(name, func(t *testing.T) {
			testLiveChanges(t, pool, paused)
		})
	}
	t.Run("replacement", func(t *testing.T) { testReplacement(t, pool) })
	t.Run("hold through pause", func(t *testing.T) { testPause(t, pool) })
	for _, auto := range []bool{false, true} {
		for _, closeFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("race_auto=%t_closeFirst=%t", auto, closeFirst), func(t *testing.T) {
				testClosureRace(t, pool, auto, closeFirst)
			})
		}
	}
}

func (f *zoneFixture) expect(want int, method, path, body string) map[string]any {
	f.t.Helper()
	code, out := f.do(method, path, body)
	require.Equal(f.t, want, code, "%s %s %s: %v", method, path, body, out)
	return out
}

func testLiveChanges(t *testing.T, pool *pgxpool.Pool, paused bool) {
	ctx := context.Background()
	f := newZoneFixture(t, pool)
	plan := f.plan("section")
	const priced = `{"name":"A","type":"seated","rowCount":2,"columnCount":3,"price":"10"}`
	z := f.zone(plan, priced)
	zone := plan + "/sections/" + z
	path := zone + "/seats"
	const closeAll = `{"closed":true,"all":true}`
	const openAll = `{"closed":false,"all":true}`
	f.expect(200, "PATCH", path, closeAll)
	f.expect(200, "PATCH", path, openAll)
	f.expect(200, "PUT", plan, `{"name":"Plan","assignmentMode":"auto"}`)
	f.expect(200, "PUT", plan, `{"name":"Plan","assignmentMode":"manual"}`)
	f.expect(200, "POST", plan+"/activate", "")
	p, err := f.plans.FindByID(ctx, plan)
	require.NoError(t, err)
	seats, err := f.sections.FindSeatsBySection(ctx, z)
	require.NoError(t, err)
	require.Len(t, seats, 6)
	buyer := uuid.NewString()
	require.NoError(t, f.sections.HoldSeats(ctx, plan, []string{seats[1].ID}, buyer, time.Now().Add(time.Hour), 0))
	layout := func(x int) string {
		return fmt.Sprintf(`{"layoutJson":{"nodes":[{"id":"%s","position":{"x":%d,"y":10},"data":{}}]}}`, z, x)
	}
	f.expect(200, "PATCH", zone, `{"name":"While held","displayOrder":3}`)
	f.expect(200, "PATCH", plan+"/layout", layout(1))
	f.expect(409, "DELETE", zone, "")
	repo := pgrepo.NewReservationRepo(pool)
	reserve := func(i int) string {
		res := &repository.SeatReservation{ID: uuid.NewString(), PlanID: plan, UserID: buyer, TicketID: p.TicketID, Status: repository.ReservationStatusReserved}
		require.NoError(t, repo.AtomicReserveAndCreate(ctx, []string{seats[i].ID}, res, "10", 0))
		return res.ID
	}
	// A released reservation is still history, even when its header has no section.
	history := f.zone(plan, priced)
	past, err := f.sections.FindSeatsBySection(ctx, history)
	require.NoError(t, err)
	pastRes := &repository.SeatReservation{ID: uuid.NewString(), PlanID: plan, UserID: buyer, TicketID: p.TicketID, Status: repository.ReservationStatusReserved}
	require.NoError(t, repo.AtomicReserveAndCreate(ctx, []string{past[0].ID}, pastRes, "10", 0))
	require.NoError(t, repo.ReleaseReservation(ctx, pastRes.ID, "cancelled"))
	pending := reserve(2)
	sold := reserve(3)
	require.NoError(t, repo.FinalizeReservation(ctx, sold, uuid.NewString()))
	if paused {
		f.expect(200, "POST", plan+"/deactivate", "")
	}

	for _, call := range []struct{ method, path, body string }{
		{"GET", path, ""}, {"PATCH", path, closeAll}, {"PATCH", path, openAll}, {"POST", plan + "/sections", priced},
		{"PATCH", zone, `{"name":"X"}`}, {"PATCH", zone, `{"columnCount":1}`}, {"DELETE", zone, ""},
		{"PATCH", plan + "/layout", layout(2)}, {"PUT", plan, `{"name":"X","assignmentMode":"auto"}`},
	} {
		code, _ := f.serve(f.echo, uuid.NewString(), call.method, "/api/seating-plans/"+call.path, call.body)
		assert.Contains(t, []int{403, 404}, code, call.path)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/seating-plans/"+path, nil)
	req.Header.Set("X-User-Id", f.owner)
	rec := httptest.NewRecorder()
	f.echo.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code)
	var listed []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed, 6)
	assert.Equal(t, seats[1].SeatLabel, listed[1]["label"])
	assert.NotContains(t, rec.Body.String(), buyer)

	historyPath := plan + "/sections/" + history
	f.expect(409, "DELETE", historyPath, "")
	f.expect(200, "PATCH", historyPath, `{"name":"Past orders"}`)
	assert.Equal(t, float64(6), f.expect(200, "PATCH", historyPath+"/seats", closeAll)["changed"])
	f.expect(409, "PUT", plan, `{"name":"Other","assignmentMode":"auto"}`)
	f.expect(409, "PUT", plan, `{"name":"Other","pricingMode":"single"}`)
	f.expect(200, "PUT", plan, `{"name":"Other","assignmentMode":"manual","pricingMode":"section"}`)
	_, out := f.serve(f.gql, f.owner, "POST", "/graphql", fmt.Sprintf(`{"query":"mutation { updateSeatingPlan(id: \"%s\",input:{assignmentMode:AUTO}) {id} }"}`, plan))
	assert.Contains(t, fmt.Sprint(out["errors"]), "cannot change")
	for _, body := range []string{`{"name":"B"}`, `{"displayOrder":1}`, `{"type":"ga"}`, `{"price":null}`, `{"price":"12"}`} {
		f.expect(409, "PATCH", zone, body)
	}
	f.expect(200, "PATCH", zone, `{"price":"10.00"}`)
	f.expect(409, "PATCH", plan+"/layout", layout(2))
	f.expect(409, "PATCH", plan+"/layout", `{"layoutJson":{"nodes":[]}}`)
	f.expect(200, "PATCH", plan+"/layout", layout(1))
	f.expect(409, "DELETE", zone, "")
	f.expect(422, "POST", plan+"/sections", fmt.Sprintf(seated, "Unpriced", 1, 1))
	f.expect(422, "POST", plan+"/sections", `{"name":"G","type":"ga","columnCount":2,"price":"12"}`)
	free := f.zone(plan, `{"name":"New","type":"seated","rowCount":1,"columnCount":1,"price":"20"}`)
	assert.Equal(t, "20.00", f.price(free))
	added := plan + "/sections/" + free
	f.expect(200, "PATCH", added, `{"name":"Renamed","displayOrder":9}`)
	f.expect(200, "PATCH", added+"/seats", closeAll)
	f.expect(204, "DELETE", added, "")

	for _, body := range []string{`{"closed":true}`, `{"closed":true,"seatIds":["bad"]}`, fmt.Sprintf(`{"closed":true,"seatIds":["%s","%s"]}`, seats[0].ID, uuid.NewString())} {
		f.expect(422, "PATCH", path, body)
	}
	for _, body := range []string{closeAll, openAll} {
		changed := f.expect(200, "PATCH", path, body)
		assert.Equal(t, float64(3), changed["changed"])
		skipped := changed["skipped"].([]any)
		require.Len(t, skipped, 3)
		for i, state := range []string{"HELD", "RESERVED", "SOLD"} {
			assert.Contains(t, fmt.Sprint(skipped), seats[i+1].SeatLabel)
			assert.Contains(t, fmt.Sprint(skipped), state)
		}
	}
	result := f.expect(200, "PATCH", zone, `{"rowCount":1,"columnCount":1}`)
	assert.Len(t, result["skipped"], 3)
	assert.Equal(t, 6, f.seats(z))
	assert.Equal(t, 2, f.count("SELECT count(*) FROM seats WHERE section_id=$1 AND status='BLOCKED'", z))
	_, gql := f.serve(f.gql, buyer, "POST", "/graphql", fmt.Sprintf(`{"query":"{seatingPlan(id: \"%s\") {sections {availableSeats seats {id status}}}}"}`, plan))
	require.Nil(t, gql["errors"])
	assert.Contains(t, fmt.Sprint(gql["data"]), "availableSeats:1")
	assert.Contains(t, fmt.Sprint(gql["data"]), "BLOCKED")
	f.expect(200, "PATCH", zone, `{"rowCount":3,"columnCount":4}`)
	assert.Equal(t, 12, f.seats(z))
	for _, seat := range seats {
		assert.Equal(t, 1, f.count("SELECT count(*) FROM seats WHERE id=$1", seat.ID))
	}
	assert.Equal(t, "10.00", f.price(z))
	assert.Equal(t, 2, f.count("SELECT count(*) FROM seats WHERE section_id=$1 AND status='BLOCKED'", z))
	single := fmt.Sprintf(`{"closed":false,"seatIds":["%s"]}`, seats[5].ID)
	assert.Equal(t, float64(1), f.expect(200, "PATCH", path, single)["changed"])
	assert.Equal(t, float64(0), f.expect(200, "PATCH", path, single)["changed"])
	require.NoError(t, repo.FinalizeReservation(ctx, pending, uuid.NewString()))
	_, err = pool.Exec(ctx, "DELETE FROM seats WHERE id=$1", seats[2].ID)
	var fk *pgconn.PgError
	require.ErrorAs(t, err, &fk)
	assert.Equal(t, "23503", fk.Code)
}

// A pause keeps a live hold valid for its buyer only, and never extends it
// to additional seats. A reservation already made may still settle.
func testPause(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	f := newZoneFixture(t, pool)
	plan := f.plan("single")
	z := f.zone(plan, fmt.Sprintf(seated, "A", 1, 4))
	f.expect(200, "POST", plan+"/activate", "")
	seats, err := f.sections.FindSeatsBySection(ctx, z)
	require.NoError(t, err)
	buyer := uuid.NewString()
	owned, free, expired := seats[0].ID, seats[1].ID, seats[2].ID
	require.NoError(t, f.sections.HoldSeats(ctx, plan, []string{owned}, buyer, time.Now().Add(time.Minute), 0))
	require.NoError(t, f.sections.HoldSeats(ctx, plan, []string{expired}, buyer, time.Now().Add(-time.Minute), 0))
	repo := pgrepo.NewReservationRepo(pool)
	server := grpcserver.NewVenueGrpcServer(repo, f.sections, f.plans, &stubTicketClient{}, zap.NewNop())
	p, err := f.plans.FindByID(ctx, plan)
	require.NoError(t, err)
	buy := func(user string, ids ...string) *venuev1.ReserveHeldSeatsRequest {
		return &venuev1.ReserveHeldSeatsRequest{PlanId: plan, TicketId: p.TicketID, ReservationId: uuid.NewString(), UserId: user, SeatIds: ids}
	}
	paying := buy(buyer, seats[3].ID)
	resp, err := server.ReserveHeldSeats(ctx, paying)
	require.NoError(t, err)
	require.True(t, resp.Success)
	f.expect(200, "POST", plan+"/deactivate", "")
	require.ErrorIs(t, f.sections.HoldSeats(ctx, plan, []string{free}, buyer, time.Now().Add(time.Minute), 0), repository.ErrPlanNotActive)
	for _, req := range []*venuev1.ReserveHeldSeatsRequest{buy(buyer, free), buy(buyer, owned, free), buy(uuid.NewString(), owned), buy(buyer, expired)} {
		_, err := server.ReserveHeldSeats(ctx, req)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
	auto := autoAssignRequest(plan, z, 1, 1)
	auto.ReservationId = uuid.NewString()
	auto.TicketId = p.TicketID
	_, err = server.AutoAssignAndReserve(ctx, auto)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Equal(t, 1, f.count("SELECT count(*) FROM seat_reservations WHERE plan_id=$1", plan))
	resp, err = server.ReserveHeldSeats(ctx, paying)
	require.NoError(t, err)
	require.True(t, resp.Success)
	require.NoError(t, repo.FinalizeReservation(ctx, paying.ReservationId, uuid.NewString()))
	held := buy(buyer, owned)
	resp, err = server.ReserveHeldSeats(ctx, held)
	require.NoError(t, err)
	require.True(t, resp.Success)
	f.expect(200, "POST", plan+"/activate", "")
	assigned, err := server.AutoAssignAndReserve(ctx, auto)
	require.NoError(t, err)
	require.True(t, assigned.Success)
}

// Hold the seat in a third transaction and wait for both real requests to
// queue behind it. Run both orders so a scheduler cannot hide either outcome.
func testClosureRace(t *testing.T, pool *pgxpool.Pool, auto, closeFirst bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	f := newZoneFixture(t, pool)
	plan := f.plan("single")
	z := f.zone(plan, fmt.Sprintf(seated, "A", 1, 1))
	if auto {
		f.expect(200, "PUT", plan, `{"name":"Plan","assignmentMode":"auto"}`)
	}
	f.expect(200, "POST", plan+"/activate", "")
	p, err := f.plans.FindByID(ctx, plan)
	require.NoError(t, err)
	repo := pgrepo.NewReservationRepo(pool)
	server := grpcserver.NewVenueGrpcServer(repo, f.sections, f.plans, &stubTicketClient{}, zap.NewNop())
	gate, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = gate.Rollback(context.Background()) }()
	var seat string
	require.NoError(t, gate.QueryRow(ctx, "SELECT id FROM seats WHERE section_id=$1 FOR UPDATE", z).Scan(&seat))
	type result struct {
		won bool
		err error
	}
	purchase, closure := make(chan result, 1), make(chan result, 1)
	start := func(closeSeat bool) {
		if closeSeat {
			go func() {
				out, err := f.sections.SetClosed(ctx, plan, z, []string{seat}, false, true)
				if err == nil && out.Changed == 0 && (len(out.Skipped) != 1 || out.Skipped[0].Status != repository.SeatStatusReserved) {
					err = fmt.Errorf("unexpected result: %+v", out)
				}
				closure <- result{out.Changed == 1, err}
			}()
			return
		}
		go func() {
			if auto {
				req := autoAssignRequest(plan, z, 1, 1)
				req.TicketId = p.TicketID
				req.ReservationId = uuid.NewString()
				out, err := server.AutoAssignAndReserve(ctx, req)
				purchase <- result{out.GetSuccess(), err}
			} else {
				out, err := server.ReserveHeldSeats(ctx, &venuev1.ReserveHeldSeatsRequest{PlanId: plan, TicketId: p.TicketID, ReservationId: uuid.NewString(), UserId: uuid.NewString(), SeatIds: []string{seat}})
				purchase <- result{out.GetSuccess(), err}
			}
		}()
	}
	for i, closeSeat := range []bool{closeFirst, !closeFirst} {
		start(closeSeat)
		require.Eventually(t, func() bool {
			return f.count(`WITH RECURSIVE waiting(pid) AS (
				SELECT $1::int UNION SELECT a.pid FROM pg_stat_activity a JOIN waiting w ON w.pid=ANY(pg_blocking_pids(a.pid))
			) SELECT count(*)-1 FROM waiting`, int(gate.Conn().PgConn().PID())) == i+1
		}, 5*time.Second, 10*time.Millisecond)
	}
	require.NoError(t, gate.Commit(ctx))
	c, b := <-closure, <-purchase
	require.NoError(t, c.err)
	require.NoError(t, b.err)
	require.NotEqual(t, c.won, b.won)
	assert.Equal(t, closeFirst, c.won)
	want, records := "RESERVED", 1
	if closeFirst {
		want, records = "BLOCKED", 0
	}
	assert.Equal(t, 1, f.count("SELECT count(*) FROM seats WHERE id=$1 AND status=$2", seat, want))
	assert.Equal(t, records, f.count("SELECT count(*) FROM seat_reservation_items WHERE seat_id=$1", seat))
}

// The existing organizer lifecycle permits a fresh draft for an unused
// paused plan. This must not detach a buyer or reset the ticket mode.
func testReplacement(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	for _, state := range []string{"held", "reserved", "released", "unused"} {
		t.Run(state, func(t *testing.T) {
			f := newZoneFixture(t, pool)
			plan := f.plan("single")
			p, err := f.plans.FindByID(ctx, plan)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, `INSERT INTO venue_sections(venue_id,name,row_count,column_count) VALUES ($1,'Floor',2,3)`, p.VenueID)
			require.NoError(t, err)
			z := f.zone(plan, fmt.Sprintf(seated, "A", 1, 1))
			seats, err := f.sections.FindSeatsBySection(ctx, z)
			require.NoError(t, err)
			ids := []string{seats[0].ID}
			path := plan + "/replacement"
			body := fmt.Sprintf(`{"ticketId":"%s"}`, p.TicketID)
			f.expect(409, "POST", path, body)
			f.expect(200, "POST", plan+"/activate", "")
			f.expect(409, "POST", path, body)
			repo := pgrepo.NewReservationRepo(pool)
			switch state {
			case "held":
				require.NoError(t, f.sections.HoldSeats(ctx, plan, ids, uuid.NewString(), time.Now().Add(time.Hour), 0))
			case "reserved", "released":
				res := &repository.SeatReservation{ID: uuid.NewString(), PlanID: plan, UserID: uuid.NewString(), TicketID: p.TicketID, Status: repository.ReservationStatusReserved}
				require.NoError(t, repo.AtomicReserveAndCreate(ctx, ids, res, "10", 0))
				if state == "released" {
					require.NoError(t, repo.ReleaseReservation(ctx, res.ID, "cancelled"))
				}
			}
			f.expect(200, "POST", plan+"/deactivate", "")
			code, _ := f.serve(f.echo, uuid.NewString(), "POST", "/api/seating-plans/"+path, body)
			require.Equal(t, 403, code)
			f.expect(404, "POST", path, `{"ticketId":"other"}`)
			if state != "unused" {
				f.expect(409, "POST", path, body)
				require.Equal(t, 1, f.count("SELECT count(*) FROM seating_plans WHERE ticket_id=$1", p.TicketID))
				f.expect(200, "POST", plan+"/activate", "")
				return
			}
			id := f.expect(200, "POST", path, body)["id"].(string)
			require.NotEqual(t, plan, id)
			require.Equal(t, id, f.expect(200, "POST", path, body)["id"])
			require.Equal(t, 6, f.count("SELECT count(*) FROM seats WHERE plan_id=$1", id))
			server := grpcserver.NewVenueGrpcServer(repo, f.sections, f.plans, &stubTicketClient{}, zap.NewNop())
			replacement, err := server.GetSeatingPlan(ctx, &venuev1.GetSeatingPlanRequest{PlanId: id})
			require.NoError(t, err)
			require.Equal(t, plan, replacement.ReplacesPlanId)
			require.Equal(t, p.TicketID, replacement.TicketId)
			require.Equal(t, "draft", replacement.Status)
			require.Equal(t, p.AssignmentMode, replacement.AssignmentMode)
			require.Equal(t, p.PricingMode, replacement.PricingMode)
			f.expect(409, "PUT", id, `{"name":"Changed","assignmentMode":"auto"}`)
			f.expect(409, "PUT", id, `{"name":"Changed","pricingMode":"section"}`)
			f.expect(409, "POST", plan+"/activate", "")
			f.expect(200, "POST", id+"/activate", "")
		})
	}
}
