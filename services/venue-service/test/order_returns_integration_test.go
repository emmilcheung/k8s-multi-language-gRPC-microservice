package test

// A refunded order's places go back on sale. attendance-service revokes the
// passes and then announces the order with the passes already used; venue-service
// returns the other places. These tests drive the hold, reserve, Kafka-event and
// layout paths that main wires together, on real PostgreSQL and Redis.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/hold"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/acme/venue-service/internal/service"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ticketsv1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type returnKind string

const (
	chosenSeats  returnKind = "chosen seats"
	bestSeats    returnKind = "best seats"
	standingZone returnKind = "standing zone"
)

var returnKinds = []returnKind{chosenSeats, bestSeats, standingZone}

type returnsEnv struct {
	pool *pgxpool.Pool
	addr string
}

func newReturnsEnv(t *testing.T) returnsEnv {
	return returnsEnv{pool: startBackfillPool(t), addr: startRedisContainer(t, context.Background())}
}

func (e returnsEnv) client(t *testing.T, hooks ...redis.Hook) *redis.Client {
	// One attempt, so an injected failure is seen once and at once.
	rdb := redis.NewClient(&redis.Options{Addr: e.addr, MaxRetries: -1})
	for _, h := range hooks {
		rdb.AddHook(h)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

type limitedTickets struct {
	stubTicketClient
	max *atomic.Int32
}

func (s limitedTickets) GetTicket(context.Context, *ticketsv1.GetTicketRequest, ...grpc.CallOption) (*ticketsv1.GetTicketResponse, error) {
	return &ticketsv1.GetTicketResponse{Price: "100.00", MaxPerUser: s.max.Load()}, nil
}

// returnsRig is one plan on sale with a single zone.
type returnsRig struct {
	*zoneFixture
	t      *testing.T
	ctx    context.Context
	kind   returnKind
	plan   *repository.SeatingPlan
	zoneID string
	seats  []string // the zone's places in label order
	limit  *atomic.Int32
	rdb    *redis.Client
	mgr    *hold.Manager
	repo   repository.ReservationRepository
	srv    *grpcserver.VenueGrpcServer
	svc    *service.VenueService
}

func newReturnsRig(t *testing.T, env returnsEnv, kind returnKind, places int) *returnsRig {
	f := newZoneFixture(t, env.pool)
	r := &returnsRig{zoneFixture: f, t: t, ctx: context.Background(), kind: kind, limit: &atomic.Int32{}}
	var planID, body string
	switch kind {
	case chosenSeats:
		planID = f.plan("single")
		body = fmt.Sprintf(`{"name":"Stalls","type":"seated","rowCount":1,"columnCount":%d,"price":"40"}`, places)
	case bestSeats:
		planID = autoPlan(f, "single").ID
		body = fmt.Sprintf(`{"name":"Stalls","type":"seated","rowCount":1,"columnCount":%d,"price":"40"}`, places)
	case standingZone:
		planID = autoPlan(f, "single").ID
		body = fmt.Sprintf(standing, "Floor", places, 21)
	}
	r.zoneID = f.zone(planID, body)
	f.expect(200, "POST", planID+"/activate", "")
	plan, err := f.plans.FindByID(r.ctx, planID)
	require.NoError(t, err)
	r.plan = plan
	r.seats = r.column(`SELECT id::text FROM seats WHERE section_id = $1 ORDER BY column_number`, r.zoneID)
	r.wire(env.client(t))
	// As the reconciler seeds a plan's hash.
	for _, id := range r.seats {
		require.NoError(t, r.rdb.HSet(r.ctx, r.hashKey(), id, "0").Err())
	}
	return r
}

// wire builds the service the way main does.
func (r *returnsRig) wire(rdb *redis.Client) {
	r.rdb = rdb
	r.mgr = hold.NewManager(rdb, r.sections, r.plans, time.Hour, zap.NewNop())
	r.mgr.WithSeatLimit(func(context.Context, *repository.SeatingPlan) (int, error) { return int(r.limit.Load()), nil })
	r.repo = hold.NewRedisSyncedReservations(pgrepo.NewReservationRepo(r.pool), r.mgr)
	r.srv = grpcserver.NewVenueGrpcServer(r.repo, r.sections, r.plans, limitedTickets{max: r.limit}, zap.NewNop())
	r.srv.EnforceSeatLimit()
	r.svc = service.NewVenueService(r.repo, r.sections, zap.NewNop())
}

func (r *returnsRig) hashKey() string { return "venue:{" + r.plan.ID + "}:seats" }

func (r *returnsRig) column(q string, args ...any) []string {
	rows, err := r.pool.Query(r.ctx, q, args...)
	require.NoError(r.t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(r.t, err)
	return out
}

// placedOrder is one buyer's order.
type placedOrder struct {
	id, reservation, buyer string
	quantity               int
	seats                  []string // chosen by the buyer, or assigned on reserve
	held                   bool
}

func (r *returnsRig) newOrder(quantity int) *placedOrder {
	o := &placedOrder{id: uuid.NewString(), reservation: uuid.NewString(), buyer: uuid.NewString(), quantity: quantity}
	if r.kind == chosenSeats {
		o.seats = append([]string(nil), r.seats[:quantity]...)
	}
	return o
}

// reserve takes the order's places. A repeat is the retry order-service sends.
func (r *returnsRig) reserve(o *placedOrder) error {
	expires := timestamppb.New(time.Now().Add(time.Hour))
	if r.kind == chosenSeats {
		if !o.held {
			if _, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, o.buyer, "session", o.seats); err != nil {
				return err
			}
			o.held = true
		}
		_, err := r.srv.ReserveHeldSeats(r.ctx, &venuev1.ReserveHeldSeatsRequest{PlanId: r.plan.ID, TicketId: r.plan.TicketID,
			SeatIds: o.seats, UserId: o.buyer, ReservationId: o.reservation, ExpiresAt: expires})
		return err
	}
	res, err := r.srv.AutoAssignAndReserve(r.ctx, &venuev1.AutoAssignAndReserveRequest{PlanId: r.plan.ID, TicketId: r.plan.TicketID,
		SectionId: r.zoneID, Quantity: int32(o.quantity), UserId: o.buyer, ReservationId: o.reservation, ExpiresAt: expires})
	if err != nil {
		return err
	}
	if !res.GetSuccess() {
		return repository.ErrSeatNotAvailable
	}
	o.seats = nil
	for _, seat := range res.Seats {
		o.seats = append(o.seats, seat.SeatId)
	}
	return nil
}

func (r *returnsRig) completed(o *placedOrder) {
	err := r.svc.OnOrderCompleted(r.ctx, o.reservation, o.id)
	// A cancelled order cannot be completed; the consumer dead-letters that.
	if !errors.Is(err, repository.ErrReservationConflict) {
		require.NoError(r.t, err)
	}
}

func (r *returnsRig) cancelled(o *placedOrder) {
	err := r.svc.OnOrderCancelled(r.ctx, o.reservation)
	// A sold order cannot be cancelled; the consumer dead-letters that.
	if !errors.Is(err, repository.ErrReservationConflict) {
		require.NoError(r.t, err)
	}
}

func revocation(o *placedOrder, used ...string) repository.PassRevocation {
	return repository.PassRevocation{OrderID: o.id, UsedQuantity: len(used), UsedSeatIDs: used}
}

func (r *returnsRig) revoked(o *placedOrder, used ...string) {
	require.NoError(r.t, r.svc.OnPassesRevoked(r.ctx, revocation(o, used...)))
}

// recoverReturns is one pass of the recovery loop with nothing left to settle.
func (r *returnsRig) recoverReturns() {
	require.NoError(r.t, r.repo.FinishOrderReturns(r.ctx, 0, nil))
}

// fingerprint is every stored fact about the plan, to prove a notice changed
// nothing.
func (r *returnsRig) fingerprint() string {
	out := r.column(`
		SELECT concat_ws(' ', 'seat', id, status, held_by, held_until, version, close_requested_for) FROM seats WHERE plan_id = $1
		UNION ALL SELECT concat_ws(' ', 'reservation', id, status, order_id, updated_at) FROM seat_reservations WHERE plan_id = $1
		UNION ALL SELECT concat_ws(' ', 'item', i.reservation_id, i.seat_id, i.returned_at)
			FROM seat_reservation_items i JOIN seats s ON s.id = i.seat_id WHERE s.plan_id = $1
		UNION ALL SELECT concat_ws(' ', 'return', o.order_id, o.used_quantity, o.used_unknown, o.applied_at, o.outcome)
			FROM order_returns o WHERE o.order_id IN (SELECT order_id FROM seat_reservations WHERE plan_id = $1)
		ORDER BY 1`, r.plan.ID)
	hash, err := r.rdb.HGetAll(r.ctx, r.hashKey()).Result()
	require.NoError(r.t, err)
	for id, state := range hash {
		out = append(out, "redis "+id+" "+state)
	}
	keys, err := r.rdb.Keys(r.ctx, "venue:{"+r.plan.ID+"}:hold:*").Result()
	require.NoError(r.t, err)
	out = append(out, keys...)
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// places reports each place as "database status/redis state".
func (r *returnsRig) places() []string {
	stored := map[string]string{}
	rows, err := r.pool.Query(r.ctx, `SELECT id::text, status FROM seats WHERE section_id = $1`, r.zoneID)
	require.NoError(r.t, err)
	var id, state string
	_, err = pgx.ForEachRow(rows, []any{&id, &state}, func() error { stored[id] = state; return nil })
	require.NoError(r.t, err)
	out := make([]string, len(r.seats))
	for i, seat := range r.seats {
		hot, err := r.rdb.HGet(r.ctx, r.hashKey(), seat).Result()
		require.NoError(r.t, err)
		out[i] = stored[seat] + "/" + hot
	}
	return out
}

// expectPlaces wants the order's places in one state and all others free.
func (r *returnsRig) expectPlaces(o *placedOrder, state string, msg ...any) {
	r.t.Helper()
	mine := map[string]bool{}
	for _, id := range o.seats {
		mine[id] = true
	}
	want := make([]string, len(r.seats))
	for i, id := range r.seats {
		want[i] = "AVAILABLE/0"
		if mine[id] {
			want[i] = state
		}
	}
	require.Equal(r.t, want, r.places(), msg...)
}

// free is the zone's availability as buyers are told it.
func (r *returnsRig) free() int {
	zones, err := r.sections.ListSectionAvailability(r.ctx, r.plan.ID)
	require.NoError(r.t, err)
	require.Len(r.t, zones, 1)
	return zones[0].AvailableSeats
}

func (r *returnsRig) reservationStatus(o *placedOrder) string {
	return strings.Join(r.column(`SELECT status FROM seat_reservations WHERE id = $1`, o.reservation), ",")
}

// counted is how many places the buyer limit holds against the buyer, found the
// way a buyer finds it: the lowest limit that still allows one more place.
func (r *returnsRig) counted(buyer string) int {
	r.t.Helper()
	defer r.limit.Store(0)
	free := r.column(`SELECT id::text FROM seats WHERE section_id = $1 AND status = 'AVAILABLE' ORDER BY column_number LIMIT 1`, r.zoneID)
	require.Len(r.t, free, 1, "the probe needs a free place")
	for limit := 1; limit <= len(r.seats); limit++ {
		r.limit.Store(int32(limit))
		if r.kind == chosenSeats {
			_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, buyer, "probe", free)
			if errors.Is(err, repository.ErrSeatLimitExceeded) {
				continue
			}
			require.NoError(r.t, err)
			require.NoError(r.t, r.mgr.ReleaseHold(r.ctx, r.plan.ID, buyer, free))
			return limit - 1
		}
		probe := uuid.NewString()
		res, err := r.srv.AutoAssignAndReserve(r.ctx, &venuev1.AutoAssignAndReserveRequest{PlanId: r.plan.ID,
			TicketId: r.plan.TicketID, SectionId: r.zoneID, Quantity: 1, UserId: buyer, ReservationId: probe})
		if status.Convert(err).Message() == grpcserver.SeatLimitExceededMessage {
			continue
		}
		require.NoError(r.t, err)
		require.True(r.t, res.GetSuccess())
		require.NoError(r.t, r.svc.OnOrderCancelled(r.ctx, probe))
		return limit - 1
	}
	require.FailNow(r.t, "no limit allowed another place")
	return 0
}

func orderings(steps []string) [][]string {
	if len(steps) <= 1 {
		return [][]string{append([]string(nil), steps...)}
	}
	var out [][]string
	for i, first := range steps {
		rest := append(append([]string(nil), steps[:i]...), steps[i+1:]...)
		for _, tail := range orderings(rest) {
			out = append(out, append([]string{first}, tail...))
		}
	}
	return out
}

// TestOrderReturnsInEveryOrder delivers hold, sold, refund and cancelled in
// every order, each twice, then all of them again, then runs recovery.
func TestOrderReturnsInEveryOrder(t *testing.T) {
	env := newReturnsEnv(t)
	for _, kind := range returnKinds {
		for _, steps := range orderings([]string{"hold", "sold", "refund", "cancelled"}) {
			t.Run(string(kind)+"/"+strings.Join(steps, ","), func(t *testing.T) {
				r := newReturnsRig(t, env, kind, 4)
				o := r.newOrder(2)
				// The expected reservation status; "" before the reservation exists.
				want, refunded := "", false
				expect := func(step string) {
					t.Helper()
					state, counted, free := "AVAILABLE/0", 0, 4
					switch want {
					case "RESERVED":
						state, counted, free = "RESERVED/2", 2, 2
					case "SOLD":
						state, counted, free = "SOLD/3", 2, 2
					}
					require.Equal(t, want, r.reservationStatus(o), step)
					r.expectPlaces(o, state, step)
					require.Equal(t, free, r.free(), step)
					require.Equal(t, counted, r.counted(o.buyer), step)
				}
				deliver := func(step string) {
					t.Helper()
					switch step {
					case "hold":
						err := r.reserve(o)
						if want == "" {
							require.NoError(t, err)
							want = "RESERVED"
						}
					case "sold":
						r.completed(o)
						if want == "RESERVED" {
							want = "SOLD"
						}
					case "refund":
						r.revoked(o)
						refunded = true
						if want == "SOLD" {
							want = "RELEASED"
						}
					case "cancelled":
						r.cancelled(o)
						if want == "RESERVED" {
							want = "RELEASED"
						}
					case "recovery":
						r.recoverReturns()
						if refunded && want == "SOLD" {
							want = "RELEASED"
						}
					}
				}
				for _, step := range steps {
					deliver(step)
					expect(step)
					before := r.fingerprint()
					deliver(step)
					require.Equal(t, before, r.fingerprint(), "repeated %s", step)
					expect("repeated " + step)
				}
				for _, step := range append(steps, "recovery") {
					deliver(step)
					expect("late " + step)
				}
				// No ordering ends with the refunded order holding anything.
				require.Equal(t, "RELEASED", want)
				require.Equal(t, 4, r.free())
				// The returned places are offered again.
				seats, err := r.sections.GetAvailableSeatsInSection(r.ctx, r.zoneID)
				require.NoError(t, err)
				require.Len(t, seats, 4)
				snap, err := r.mgr.GetAvailability(r.ctx, r.plan.ID)
				require.NoError(t, err)
				for _, id := range r.seats {
					require.Equal(t, "available", snap.SeatMap[id].Status)
				}
				next := r.newOrder(4)
				require.NoError(t, r.reserve(next))
				r.expectPlaces(next, "RESERVED/2")
			})
		}
	}
}

func TestOrderReturnsKeepUsedPlaces(t *testing.T) {
	env := newReturnsEnv(t)
	used := func(n *repository.PassRevocation, ids ...string) {
		n.UsedSeatIDs, n.UsedQuantity = ids, len(ids)
	}
	cases := []struct {
		name     string
		notice   func(o *placedOrder, other string, n *repository.PassRevocation)
		returned int
		outcome  repository.ReturnOutcome
	}{
		{"none used", func(*placedOrder, string, *repository.PassRevocation) {}, 3, repository.ReturnApplied},
		{"one used", func(o *placedOrder, _ string, n *repository.PassRevocation) { used(n, o.seats[1]) }, 2, repository.ReturnApplied},
		{"one used, upper case", func(o *placedOrder, _ string, n *repository.PassRevocation) { used(n, strings.ToUpper(o.seats[1])) }, 2, repository.ReturnApplied},
		{"all used", func(o *placedOrder, _ string, n *repository.PassRevocation) { used(n, o.seats...) }, 0, repository.ReturnApplied},
		{"a used pass is unknown", func(_ *placedOrder, _ string, n *repository.PassRevocation) { n.UsedUnknown = true }, 0, repository.ReturnKeptUnknown},
		{"more used than listed", func(_ *placedOrder, _ string, n *repository.PassRevocation) { n.UsedQuantity = 1 }, 0, repository.ReturnKeptMismatch},
		{"more listed than used", func(o *placedOrder, _ string, n *repository.PassRevocation) {
			used(n, o.seats[0])
			n.UsedQuantity = 0
		}, 0, repository.ReturnKeptMismatch},
		{"a seat of another order", func(_ *placedOrder, other string, n *repository.PassRevocation) { used(n, other) }, 0, repository.ReturnKeptMismatch},
		{"a seat listed twice", func(o *placedOrder, _ string, n *repository.PassRevocation) { used(n, o.seats[0], o.seats[0]) }, 0, repository.ReturnKeptMismatch},
	}
	for _, kind := range returnKinds {
		for _, early := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/%s/before the sale=%v", kind, tc.name, early), func(t *testing.T) {
					r := newReturnsRig(t, env, kind, 5)
					o := r.newOrder(3)
					require.NoError(t, r.reserve(o))
					n := repository.PassRevocation{OrderID: o.id}
					tc.notice(o, r.seats[4], &n)
					if !early {
						r.completed(o)
					}
					outcome, err := r.repo.ReturnOrderPlaces(r.ctx, n, nil)
					require.NoError(t, err)
					if early {
						require.Equal(t, repository.ReturnPending, outcome)
						r.expectPlaces(o, "RESERVED/2")
						r.completed(o)
						r.recoverReturns()
						outcome, err = r.repo.ReturnOrderPlaces(r.ctx, n, nil)
						require.NoError(t, err)
					}
					require.Equal(t, tc.outcome, outcome)

					kept := 3 - tc.returned
					sold := map[string]bool{}
					for _, id := range n.UsedSeatIDs {
						sold[strings.ToLower(id)] = true
					}
					want := make([]string, len(r.seats))
					for i, id := range r.seats {
						want[i] = "AVAILABLE/0"
						mine := false
						for _, own := range o.seats {
							mine = mine || own == id
						}
						if mine && (tc.returned == 0 || sold[id]) {
							want[i] = "SOLD/3"
						}
					}
					require.Equal(t, want, r.places())
					require.Equal(t, 5-kept, r.free())
					require.Equal(t, kept, r.counted(o.buyer))
					wantStatus := "SOLD"
					if kept == 0 {
						wantStatus = "RELEASED"
					}
					require.Equal(t, wantStatus, r.reservationStatus(o))

					// The first revocation stands, whatever a later one says.
					before := r.fingerprint()
					r.revoked(o)
					r.revoked(o, o.seats...)
					r.completed(o)
					r.cancelled(o)
					r.recoverReturns()
					require.Equal(t, before, r.fingerprint())
				})
			}
		}
	}
}

func TestOrderReturnsLeaveTheNextBuyerAlone(t *testing.T) {
	env := newReturnsEnv(t)
	for _, kind := range returnKinds {
		for _, early := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/before the sale=%v", kind, early), func(t *testing.T) {
				r := newReturnsRig(t, env, kind, 4)
				first := r.newOrder(2)
				require.NoError(t, r.reserve(first))
				if early {
					r.revoked(first)
					r.completed(first)
					r.recoverReturns()
				} else {
					r.completed(first)
					r.revoked(first)
				}
				r.expectPlaces(first, "AVAILABLE/0")

				// The second buyer takes every place, the returned ones included.
				second := r.newOrder(4)
				replay := func(state string) {
					t.Helper()
					before := r.fingerprint()
					for range 2 {
						r.completed(first)
						r.cancelled(first)
						r.revoked(first)
						r.revoked(first, first.seats...)
						r.recoverReturns()
					}
					require.Equal(t, before, r.fingerprint(), state)
					r.expectPlaces(second, state)
				}
				if kind == chosenSeats {
					_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, second.buyer, "session", second.seats)
					require.NoError(t, err)
					second.held = true
					replay("HELD/1")
				}
				require.NoError(t, r.reserve(second))
				replay("RESERVED/2")
				r.completed(second)
				replay("SOLD/3")
				require.Equal(t, "SOLD", r.reservationStatus(second))
				require.Zero(t, r.free())
			})
		}
	}
}

func (r *returnsRig) close(closed bool, ids ...string) {
	_, err := r.sections.SetClosed(r.ctx, r.plan.ID, r.zoneID, ids, len(ids) == 0, closed)
	require.NoError(r.t, err)
}

func (r *returnsRig) resize(rows, columns int) {
	change := repository.ZoneChanges{ColumnCount: &columns}
	if rows > 0 {
		change.RowCount = &rows
	}
	_, _, err := r.sections.UpdateZone(r.ctx, r.plan.ID, r.zoneID, change)
	require.NoError(r.t, err)
}

// No code path leaves a sold reservation holding a seat that someone else owns.
// Should the data ever say so, the other owner keeps the seat.
func TestOrderReturnsLeaveASeatOwnedElsewhere(t *testing.T) {
	env := newReturnsEnv(t)
	r := newReturnsRig(t, env, chosenSeats, 4)
	o := r.newOrder(2)
	require.NoError(t, r.reserve(o))
	r.completed(o)
	other := uuid.NewString()
	_, err := env.pool.Exec(r.ctx, `UPDATE seats SET held_by = $1 WHERE id = $2`, other, o.seats[0])
	require.NoError(t, err)

	r.revoked(o)

	require.Equal(t, []string{"SOLD " + other},
		r.column(`SELECT status || ' ' || held_by FROM seats WHERE plan_id = $1 AND id = $2`, r.plan.ID, o.seats[0]))
	require.Equal(t, 3, r.free())
	// The place that was not returned keeps the reservation sold.
	require.Equal(t, "SOLD", r.reservationStatus(o))
}

func TestOrderReturnsKeepClosedSeatsClosed(t *testing.T) {
	env := newReturnsEnv(t)
	sell := func(t *testing.T) (*returnsRig, *placedOrder) {
		r := newReturnsRig(t, env, chosenSeats, 4)
		o := r.newOrder(2)
		require.NoError(t, r.reserve(o))
		return r, o
	}
	blocked := []string{"BLOCKED/4", "BLOCKED/4"}

	t.Run("closed after the sale", func(t *testing.T) {
		r, o := sell(t)
		r.completed(o)
		r.close(true)
		r.revoked(o)
		require.Equal(t, blocked, r.places()[:2])
		require.Zero(t, r.free())
		_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, uuid.NewString(), "s", o.seats)
		require.ErrorIs(t, err, hold.ErrSeatNotAvailable)
		require.Equal(t, "RELEASED", r.reservationStatus(o))
	})
	t.Run("closed before the sale is recorded", func(t *testing.T) {
		r, o := sell(t)
		r.close(true)
		r.revoked(o)
		r.completed(o)
		r.recoverReturns()
		require.Equal(t, blocked, r.places()[:2])
		require.Zero(t, r.free())
	})
	t.Run("one seat closed", func(t *testing.T) {
		r, o := sell(t)
		r.completed(o)
		r.close(true, o.seats[0])
		r.revoked(o)
		require.Equal(t, []string{"BLOCKED/4", "AVAILABLE/0", "AVAILABLE/0", "AVAILABLE/0"}, r.places())
	})
	t.Run("opened again before the refund", func(t *testing.T) {
		r, o := sell(t)
		r.completed(o)
		r.close(true)
		r.close(false)
		r.revoked(o)
		r.expectPlaces(o, "AVAILABLE/0")
	})
	t.Run("opened again after the refund", func(t *testing.T) {
		r, o := sell(t)
		r.completed(o)
		r.close(true)
		r.revoked(o)
		r.close(false)
		// Redis may still say blocked; the hold path lets PostgreSQL decide.
		_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, uuid.NewString(), "s", o.seats)
		require.NoError(t, err)
	})
	t.Run("a request against a cancelled order does not follow the next sale", func(t *testing.T) {
		r, o := sell(t)
		r.close(true, o.seats...)
		r.cancelled(o)
		r.expectPlaces(o, "AVAILABLE/0")
		next := r.newOrder(2)
		require.NoError(t, r.reserve(next))
		r.completed(next)
		r.revoked(next)
		r.expectPlaces(next, "AVAILABLE/0")
	})
}

func TestOrderReturnsKeepLayoutChanges(t *testing.T) {
	env := newReturnsEnv(t)
	for _, tc := range []struct {
		name          string
		kind          returnKind
		rows, columns int
		open          int // places on sale after the refund
	}{
		{"seated zone grown", chosenSeats, 2, 4, 8},
		{"standing zone grown", standingZone, 0, 6, 6},
		{"standing zone shrunk to the sold places", standingZone, 0, 2, 2},
		// A zone cannot shrink below what is sold, so it keeps that capacity.
		{"standing zone shrunk below the sold places", standingZone, 0, 1, 2},
	} {
		for _, early := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/before the sale=%v", tc.name, early), func(t *testing.T) {
				r := newReturnsRig(t, env, tc.kind, 4)
				o := r.newOrder(2)
				require.NoError(t, r.reserve(o))
				if early {
					r.revoked(o)
				} else {
					r.completed(o)
				}
				r.resize(tc.rows, tc.columns)
				if early {
					r.completed(o)
					r.recoverReturns()
				} else {
					r.revoked(o)
				}
				require.Equal(t, tc.open, r.free())
				require.Equal(t, tc.open, r.count(`SELECT count(*) FROM seats WHERE section_id = $1 AND status <> 'BLOCKED'`, r.zoneID))
				require.Equal(t, "RELEASED", r.reservationStatus(o))
			})
		}
	}
}

func TestOrderReturnsIgnoreOrdersWithoutPlaces(t *testing.T) {
	r := newReturnsRig(t, newReturnsEnv(t), chosenSeats, 4)
	o := r.newOrder(2)
	require.NoError(t, r.reserve(o))
	r.completed(o)
	before := r.fingerprint()
	unknown := r.newOrder(1)
	r.revoked(unknown)
	r.revoked(unknown)
	r.recoverReturns()
	require.Equal(t, before, r.fingerprint())
}

// redisFault fails or pauses Redis commands.
type redisFault struct {
	down atomic.Bool
	// onSold runs once, before the first write that marks a seat sold.
	onSold func()
}

// marksSold reports whether cmd is the script that writes a finalized
// reservation: its third argument after the keys is the sold state.
func marksSold(cmd redis.Cmder) bool {
	args := cmd.Args()
	if cmd.Name() != "evalsha" && cmd.Name() != "eval" {
		return false
	}
	first := 3 + args[2].(int)
	return len(args) > first+2 && args[first+2] == "3"
}

func (f *redisFault) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (f *redisFault) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if f.down.Load() {
			err := errors.New("redis is down")
			cmd.SetErr(err)
			return err
		}
		if f.onSold != nil && marksSold(cmd) {
			run := f.onSold
			f.onSold = nil
			run()
		}
		return next(ctx, cmd)
	}
}

func (f *redisFault) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if f.down.Load() {
			return errors.New("redis is down")
		}
		return next(ctx, cmds)
	}
}

func TestOrderReturnsAndRedis(t *testing.T) {
	env := newReturnsEnv(t)
	sold := func(t *testing.T, fault *redisFault) (*returnsRig, *placedOrder) {
		r := newReturnsRig(t, env, chosenSeats, 4)
		r.wire(env.client(t, fault))
		o := r.newOrder(2)
		require.NoError(t, r.reserve(o))
		return r, o
	}

	t.Run("down during the refund", func(t *testing.T) {
		fault := &redisFault{}
		r, o := sold(t, fault)
		r.completed(o)
		fault.down.Store(true)
		r.revoked(o) // accepted: the return is stored and applied
		require.Equal(t, "RELEASED", r.reservationStatus(o))
		require.Error(t, r.repo.FinishOrderReturns(r.ctx, 0, nil))
		fault.down.Store(false)
		// Until Redis knows, the places stay unavailable there.
		r.expectPlaces(o, "AVAILABLE/3")
		_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, uuid.NewString(), "s", o.seats)
		require.ErrorIs(t, err, hold.ErrSeatNotAvailable)
		r.recoverReturns()
		r.expectPlaces(o, "AVAILABLE/0")
		_, err = r.mgr.HoldSeats(r.ctx, r.plan.ID, uuid.NewString(), "s", o.seats)
		require.NoError(t, err)
	})

	t.Run("the sale reaches Redis after the refund", func(t *testing.T) {
		fault := &redisFault{}
		r, o := sold(t, fault)
		fault.onSold = func() { r.revoked(o) }
		r.completed(o)
		require.Equal(t, "RELEASED", r.reservationStatus(o))
		r.expectPlaces(o, "AVAILABLE/0") // the late write changed nothing
		require.NoError(t, r.repo.FinishOrderReturns(r.ctx, time.Hour, nil))
		r.expectPlaces(o, "AVAILABLE/0")
		// Still repeated until it has settled.
		pending := `SELECT count(*) FROM order_returns WHERE order_id = $1 AND seats_synced_at IS NULL`
		require.Equal(t, 1, r.count(pending, o.id))
		r.recoverReturns()
		require.Zero(t, r.count(pending, o.id))
	})

	t.Run("a hold on its way is left alone", func(t *testing.T) {
		r, o := sold(t, &redisFault{})
		r.completed(o)
		r.revoked(o)
		// The hold has written Redis and not yet PostgreSQL.
		marker := "venue:{" + r.plan.ID + "}:hold:" + o.seats[0]
		require.NoError(t, r.rdb.HSet(r.ctx, r.hashKey(), o.seats[0], "1").Err())
		require.NoError(t, r.rdb.Set(r.ctx, marker, "{}", time.Minute).Err())
		r.recoverReturns()
		require.Equal(t, []string{"AVAILABLE/1", "AVAILABLE/0", "AVAILABLE/0", "AVAILABLE/0"}, r.places())
		kept, err := r.rdb.Exists(r.ctx, marker).Result()
		require.NoError(t, err)
		require.EqualValues(t, 1, kept)
	})

	// The first order's late "sold" lands after another buyer took the seats.
	for _, taken := range []struct {
		name, state string
		take        func(r *returnsRig, next *placedOrder)
	}{
		{"held", "HELD/0", func(r *returnsRig, next *placedOrder) {
			_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, next.buyer, "s", next.seats)
			require.NoError(r.t, err)
		}},
		{"reserved", "RESERVED/2", func(r *returnsRig, next *placedOrder) { require.NoError(r.t, r.reserve(next)) }},
	} {
		t.Run("a late sold write on a seat since "+taken.name, func(t *testing.T) {
			r, o := sold(t, &redisFault{})
			r.completed(o)
			r.revoked(o)
			next := r.newOrder(2)
			taken.take(r, next)
			for _, id := range next.seats {
				require.NoError(t, r.rdb.HSet(r.ctx, r.hashKey(), id, "3").Err())
			}
			r.recoverReturns()
			r.expectPlaces(next, taken.state)
		})
	}

	t.Run("not configured", func(t *testing.T) {
		r, o := sold(t, &redisFault{})
		r.wire(nil)
		r.completed(o)
		r.revoked(o)
		require.Equal(t, 4, r.free())
		require.Zero(t, r.count(`SELECT count(*) FROM order_returns WHERE order_id = $1 AND seats_synced_at IS NULL`, o.id))
	})

	t.Run("no hash for the plan", func(t *testing.T) {
		r, o := sold(t, &redisFault{})
		r.completed(o)
		require.NoError(t, r.rdb.Del(r.ctx, r.hashKey()).Err())
		r.revoked(o)
		r.recoverReturns()
		// A partial hash would stop the reconciler from seeding the plan.
		exists, err := r.rdb.Exists(r.ctx, r.hashKey()).Result()
		require.NoError(t, err)
		require.Zero(t, exists)
	})

	t.Run("buyers watching the plan are told", func(t *testing.T) {
		r, o := sold(t, &redisFault{})
		r.completed(o)
		sub := r.rdb.Subscribe(r.ctx, "venue:{"+r.plan.ID+"}:changes")
		t.Cleanup(func() { _ = sub.Close() })
		_, err := sub.Receive(r.ctx)
		require.NoError(t, err)
		r.revoked(o)
		select {
		case msg := <-sub.Channel():
			for _, id := range o.seats {
				require.Contains(t, msg.Payload, id)
			}
		case <-time.After(5 * time.Second):
			require.FailNow(t, "no change was published")
		}
	})
}

func TestOrderReturnsRecoveryLoop(t *testing.T) {
	r := newReturnsRig(t, newReturnsEnv(t), standingZone, 4)
	o := r.newOrder(2)
	require.NoError(t, r.reserve(o))
	r.revoked(o)
	r.completed(o)
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hold.NewReturnRecovery(r.repo, 10*time.Millisecond, 0, zap.NewNop()).Start(ctx)
	}()
	assert.Eventually(t, func() bool { return r.free() == 4 }, 10*time.Second, 20*time.Millisecond)
	cancel()
	<-done
}

// stepper acts before the n-th statement its pool runs, counting from 1.
type stepper struct {
	mu    sync.Mutex
	n, at int
	act   func(context.Context) context.Context
}

func (s *stepper) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	s.n++
	hit := s.n == s.at
	s.mu.Unlock()
	if hit {
		return s.act(ctx)
	}
	return ctx
}

func (*stepper) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// stepped is the rig's repository on a pool that s watches.
func (r *returnsRig) stepped(s *stepper) repository.ReservationRepository {
	cfg := r.pool.Config()
	cfg.ConnConfig.Tracer = s
	pool, err := pgxpool.NewWithConfig(r.ctx, cfg)
	require.NoError(r.t, err)
	r.t.Cleanup(pool.Close)
	return hold.NewRedisSyncedReservations(pgrepo.NewReservationRepo(pool), r.mgr)
}

// blockedOrDone waits until the competitor has finished or is waiting on a
// lock, and reports whether it was waiting.
func (r *returnsRig) blockedOrDone(done <-chan struct{}) bool {
	blocked := false
	require.Eventually(r.t, func() bool {
		select {
		case <-done:
			return true
		default:
		}
		blocked = r.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0
		return blocked
	}, 10*time.Second, 5*time.Millisecond)
	return blocked
}

// A return runs either when the revocation arrives or, if that came before the
// sale, in the recovery pass.
var returnDrivers = []struct {
	name  string
	setup func(r *returnsRig, o *placedOrder)
	run   func(r *returnsRig, repo repository.ReservationRepository, o *placedOrder) error
}{
	{
		name:  "on the revocation",
		setup: func(r *returnsRig, o *placedOrder) { r.completed(o) },
		run: func(r *returnsRig, repo repository.ReservationRepository, o *placedOrder) error {
			_, err := repo.ReturnOrderPlaces(r.ctx, revocation(o), nil)
			return err
		},
	},
	{
		name: "in recovery",
		setup: func(r *returnsRig, o *placedOrder) {
			r.revoked(o)
			r.completed(o)
		},
		run: func(r *returnsRig, repo repository.ReservationRepository, _ *placedOrder) error {
			return repo.FinishOrderReturns(r.ctx, time.Hour, nil)
		},
	},
}

// countSteps counts the statements one run of a driver makes.
func countSteps(t *testing.T, env returnsEnv, kind returnKind, driver int) int {
	r := newReturnsRig(t, env, kind, 4)
	o := r.newOrder(2)
	require.NoError(t, r.reserve(o))
	d := returnDrivers[driver]
	d.setup(r, o)
	s := &stepper{}
	require.NoError(t, d.run(r, r.stepped(s), o))
	require.Equal(t, 4, r.free())
	require.Greater(t, s.n, 10)
	return s.n
}

// TestOrderReturnsFailingAtEachStep stops the return before each statement, the
// commits included. Nothing may be half done, and recovery finishes it.
func TestOrderReturnsFailingAtEachStep(t *testing.T) {
	env := newReturnsEnv(t)
	for i, d := range returnDrivers {
		for step := 1; step <= countSteps(t, env, chosenSeats, i); step++ {
			t.Run(fmt.Sprintf("%s/statement %d", d.name, step), func(t *testing.T) {
				r := newReturnsRig(t, env, chosenSeats, 4)
				o := r.newOrder(2)
				require.NoError(t, r.reserve(o))
				d.setup(r, o)
				repo := r.stepped(&stepper{at: step, act: func(ctx context.Context) context.Context {
					cancelled, cancel := context.WithCancel(ctx)
					cancel()
					return cancelled
				}})
				err := d.run(r, repo, o)
				require.Error(t, err)

				// The seats and the reservation move together or not at all, and
				// Redis never frees a seat PostgreSQL still has sold.
				switch places := r.places()[:2]; r.reservationStatus(o) {
				case "SOLD":
					require.Equal(t, []string{"SOLD/3", "SOLD/3"}, places)
				default:
					for _, place := range places {
						require.Contains(t, []string{"AVAILABLE/3", "AVAILABLE/0"}, place)
					}
				}
				// An unstored revocation is delivered again by Kafka.
				if d.name == "on the revocation" && !errors.Is(err, repository.ErrReturnDeferred) {
					r.revoked(o)
				}
				r.recoverReturns()
				r.expectPlaces(o, "AVAILABLE/0")
				require.Equal(t, "RELEASED", r.reservationStatus(o))
				require.Equal(t, 0, r.counted(o.buyer))
			})
		}
	}
}

// A second copy of the sale notice and the revocation both arrive while the
// first copy of the sale is being recorded, before each of its statements. The
// first copy must still end without an error: an error would dead-letter a
// notice of a good order.
func TestOrderReturnsOvertakeTheSale(t *testing.T) {
	env := newReturnsEnv(t)
	sale := func(t *testing.T) (*returnsRig, *placedOrder) {
		r := newReturnsRig(t, env, chosenSeats, 4)
		o := r.newOrder(2)
		require.NoError(t, r.reserve(o))
		return r, o
	}
	completed := func(r *returnsRig, s *stepper, o *placedOrder) error {
		svc := service.NewVenueService(r.stepped(s), r.sections, zap.NewNop())
		return svc.OnOrderCompleted(r.ctx, o.reservation, o.id)
	}

	r, o := sale(t)
	counting := &stepper{}
	require.NoError(t, completed(r, counting, o))
	require.Greater(t, counting.n, 4)

	overtaken := 0
	for step := 1; step <= counting.n; step++ {
		t.Run(fmt.Sprintf("statement %d", step), func(t *testing.T) {
			r, o := sale(t)
			done := make(chan struct{})
			blocked := false
			var competitor error
			s := &stepper{at: step, act: func(ctx context.Context) context.Context {
				go func() {
					defer close(done)
					competitor = errors.Join(
						r.svc.OnOrderCompleted(r.ctx, o.reservation, o.id),
						r.svc.OnPassesRevoked(r.ctx, revocation(o)))
				}()
				blocked = r.blockedOrDone(done)
				return ctx
			}}
			require.NoError(t, completed(r, s, o))
			<-done
			require.NoError(t, competitor)
			// Up to its last read the first copy can still see the return, so it
			// must not write "sold". A later write is cleared by recovery.
			if !blocked && step < counting.n {
				overtaken++
				r.expectPlaces(o, "AVAILABLE/0")
			}
			r.recoverReturns()
			r.expectPlaces(o, "AVAILABLE/0")
			require.Equal(t, "RELEASED", r.reservationStatus(o))
			require.Equal(t, 0, r.counted(o.buyer))
		})
	}
	require.Greater(t, overtaken, 2, "the return must have run in the middle of the sale")
}

// A revocation that was not stored must not be acknowledged: nothing else
// remembers it.
func TestOrderReturnsNotStoredIsNotAcknowledged(t *testing.T) {
	env := newReturnsEnv(t)
	r := newReturnsRig(t, env, chosenSeats, 4)
	o := r.newOrder(2)
	require.NoError(t, r.reserve(o))
	r.completed(o)
	before := r.fingerprint()

	gone, cancel := context.WithCancel(r.ctx)
	cancel()
	require.Error(t, r.svc.OnPassesRevoked(gone, revocation(o)))
	require.Equal(t, before, r.fingerprint())
}

// TestOrderReturnsAgainstCompetitors pauses the return before each statement and
// runs another change at that moment, until it finishes or waits on a lock.
func TestOrderReturnsAgainstCompetitors(t *testing.T) {
	env := newReturnsEnv(t)
	// check runs once both are done and recovery has run.
	type competitor struct {
		name  string
		kinds []returnKind
		run   func(r *returnsRig, o, next *placedOrder) error
		check func(t *testing.T, r *returnsRig, o, next *placedOrder, err error)
	}
	freed := func(t *testing.T, r *returnsRig, o, _ *placedOrder, err error) {
		require.NoError(t, err)
		r.expectPlaces(o, "AVAILABLE/0")
		require.Equal(t, 4, r.free())
	}
	// The next buyer got the places, or did not and they are free.
	taken := func(state string) func(*testing.T, *returnsRig, *placedOrder, *placedOrder, error) {
		return func(t *testing.T, r *returnsRig, o, next *placedOrder, err error) {
			if err != nil {
				freed(t, r, o, next, nil)
				return
			}
			r.expectPlaces(next, state)
			require.Equal(t, 4-len(next.seats), r.free())
			if r.free() > 0 {
				require.Equal(t, 0, r.counted(o.buyer))
			}
		}
	}
	// Whatever the timing, the zone ends with the capacity asked for, or the
	// sold places where it could not go lower yet, and nothing stays sold.
	capacity := func(allowed ...int) func(*testing.T, *returnsRig, *placedOrder, *placedOrder, error) {
		return func(t *testing.T, r *returnsRig, _, _ *placedOrder, err error) {
			require.NoError(t, err)
			require.Contains(t, allowed, r.free())
			require.Equal(t, r.free(), r.count(`SELECT column_count FROM sections WHERE id = $1`, r.zoneID))
			require.Zero(t, r.count(`SELECT count(*) FROM seats WHERE section_id = $1 AND status = 'SOLD'`, r.zoneID))
		}
	}
	competitors := []competitor{
		{"the revocation again", returnKinds, func(r *returnsRig, o, _ *placedOrder) error {
			return r.svc.OnPassesRevoked(r.ctx, revocation(o))
		}, freed},
		{"another recovery pass", returnKinds, func(r *returnsRig, _, _ *placedOrder) error {
			return r.repo.FinishOrderReturns(r.ctx, 0, nil)
		}, freed},
		{"the sold notice again", returnKinds, func(r *returnsRig, o, _ *placedOrder) error {
			return r.svc.OnOrderCompleted(r.ctx, o.reservation, o.id)
		}, freed},
		{"the cancelled notice", returnKinds, func(r *returnsRig, o, _ *placedOrder) error {
			// Refused while the reservation is still sold, as for any sold order.
			if err := r.svc.OnOrderCancelled(r.ctx, o.reservation); !errors.Is(err, repository.ErrReservationConflict) {
				return err
			}
			return nil
		}, freed},
		{"a new hold of the same seats", []returnKind{chosenSeats}, func(r *returnsRig, _, next *placedOrder) error {
			_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, next.buyer, "session", next.seats)
			return err
		}, taken("HELD/1")},
		{"a new order for the places", returnKinds, func(r *returnsRig, _, next *placedOrder) error {
			return r.reserve(next)
		}, taken("RESERVED/2")},
		{"the organizer closing the seats", []returnKind{chosenSeats}, func(r *returnsRig, _, _ *placedOrder) error {
			_, err := r.sections.SetClosed(r.ctx, r.plan.ID, r.zoneID, nil, true, true)
			return err
		}, func(t *testing.T, r *returnsRig, _, _ *placedOrder, err error) {
			require.NoError(t, err)
			require.Equal(t, 4, r.count(`SELECT count(*) FROM seats WHERE section_id = $1 AND status = 'BLOCKED'`, r.zoneID))
		}},
		{"the organizer adding rows", []returnKind{chosenSeats}, func(r *returnsRig, _, _ *placedOrder) error {
			rows := 2
			_, _, err := r.sections.UpdateZone(r.ctx, r.plan.ID, r.zoneID, repository.ZoneChanges{RowCount: &rows})
			return err
		}, func(t *testing.T, r *returnsRig, _, _ *placedOrder, err error) {
			require.NoError(t, err)
			require.Equal(t, 8, r.free())
		}},
		{"the organizer shrinking the zone", []returnKind{standingZone}, func(r *returnsRig, _, _ *placedOrder) error {
			columns := 1
			_, _, err := r.sections.UpdateZone(r.ctx, r.plan.ID, r.zoneID, repository.ZoneChanges{ColumnCount: &columns})
			return err
		}, capacity(1, 2)},
		{"the organizer growing the zone", []returnKind{standingZone}, func(r *returnsRig, _, _ *placedOrder) error {
			columns := 6
			_, _, err := r.sections.UpdateZone(r.ctx, r.plan.ID, r.zoneID, repository.ZoneChanges{ColumnCount: &columns})
			return err
		}, capacity(6)},
	}

	// These refuse on a status read, or only insert rows, so they never wait for
	// the return. Every other competitor must be caught waiting at some pause,
	// or the two never collided.
	neverWaits := map[string]bool{"the sold notice again": true, "the cancelled notice": true, "the organizer adding rows": true}

	for i, d := range returnDrivers {
		for _, kind := range returnKinds {
			total := countSteps(t, env, kind, i)
			for _, c := range competitors {
				applies := false
				for _, k := range c.kinds {
					applies = applies || k == kind
				}
				if !applies {
					continue
				}
				waited, ran := 0, 0
				for step := 1; step <= total; step++ {
					t.Run(fmt.Sprintf("%s/%s/%s/statement %d", d.name, kind, c.name, step), func(t *testing.T) {
						r := newReturnsRig(t, env, kind, 4)
						o := r.newOrder(2)
						require.NoError(t, r.reserve(o))
						// A buyer who needs the returned places. Best-seat and
						// standing orders ask for the whole zone.
						next := r.newOrder(2)
						if kind != chosenSeats {
							next.quantity = 4
						}
						d.setup(r, o)

						paused, resume := make(chan struct{}), make(chan struct{})
						repo := r.stepped(&stepper{at: step, act: func(ctx context.Context) context.Context {
							close(paused)
							<-resume
							return ctx
						}})
						returned := make(chan error, 1)
						go func() { returned <- d.run(r, repo, o) }()
						select {
						case <-paused:
						case err := <-returned:
							require.FailNow(t, "the return ended before the pause", "%v", err)
						}
						done := make(chan struct{})
						var competed error
						go func() {
							defer close(done)
							competed = c.run(r, o, next)
						}()
						ran++
						if r.blockedOrDone(done) {
							waited++
						}
						close(resume)
						require.NoError(t, <-returned)
						<-done
						r.recoverReturns()
						c.check(t, r, o, next, competed)
						require.Equal(t, "RELEASED", r.reservationStatus(o))
					})
				}
				if ran == total && !neverWaits[c.name] {
					assert.Positive(t, waited, "%s/%s/%s never waited", d.name, kind, c.name)
				}
			}
		}
	}
}
