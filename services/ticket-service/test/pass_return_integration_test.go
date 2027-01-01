package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	appkafka "github.com/acme/ticket-service/internal/kafka"
	"github.com/acme/ticket-service/internal/reconciler"
	"github.com/acme/ticket-service/internal/repository"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.uber.org/zap"
)

// The fixture: a ticket of quota 10 and buyer limit 5. Another order holds 3
// sold places and a third buyer holds 1; the refunded order is for 3. Those
// other 4 places must never move. The other sale is at least as large as the
// refunded one, so a second subtraction would not be stopped by sold reaching
// zero.
const (
	retTicket    = "0a000000-0000-4000-8000-000000000001"
	retRes       = "0b000000-0000-4000-8000-000000000001"
	retOrder     = "0c000000-0000-4000-8000-000000000001"
	otherRes     = "0b000000-0000-4000-8000-000000000002"
	otherOrder   = "0c000000-0000-4000-8000-000000000002"
	pendingRes   = "0b000000-0000-4000-8000-000000000003"
	retQty       = 3
	retOtherSold = 3
)

// returnCounts is what the service says about the ticket and the refunded order.
type returnCounts struct {
	Sold, Reserved, Available, Buyer int
	Status                           repository.ReservationStatus
}

// counts is the settled state: the refunded order has sold places sold and
// status as given, and everything else is as the fixture left it.
func counts(sold, reserved, buyer int, status repository.ReservationStatus) returnCounts {
	s, r := retOtherSold+sold, 1+reserved
	return returnCounts{Sold: s, Reserved: r, Available: 10 - s - r, Buyer: buyer, Status: status}
}

var (
	countsHeld     = counts(0, retQty, retQty, repository.ReservationStatusReserved)
	countsSold     = counts(retQty, 0, 0, repository.ReservationStatusSold)
	countsReturned = counts(0, 0, 0, repository.ReservationStatusSold)
	countsReleased = counts(0, 0, 0, repository.ReservationStatusReleased)
)

func seedReturn(t *testing.T, extra ...repository.Option) *recoveryEnv {
	t.Helper()
	e := newRecoveryEnv(t, extra...)
	e.seed(t, retTicket, 10, 5)
	e.hold(t, otherRes, retTicket, "v", retOtherSold)
	require.NoError(t, e.cached.FinalizeReservation(context.Background(), otherRes, otherOrder))
	e.hold(t, pendingRes, retTicket, "w", 1)
	e.hold(t, retRes, retTicket, "u", retQty)
	return e
}

func (e *recoveryEnv) finalise() error {
	return e.cached.FinalizeReservation(context.Background(), retRes, retOrder)
}

func (e *recoveryEnv) refund(used int, unknown bool) error {
	return e.cached.RecordPassesRevoked(context.Background(), retOrder, used, unknown)
}

func (e *recoveryEnv) returnCounts(t *testing.T) returnCounts {
	t.Helper()
	s := e.state(t, retTicket)
	return returnCounts{Sold: s.Sold, Reserved: s.Reserved, Available: e.avail(t, retTicket),
		Buyer: e.buyerCount(t, retTicket, "u"), Status: e.rowStatus(t, retRes)}
}

// cachedSold is the sold count as a ticket page gets it.
func (e *recoveryEnv) cachedSold(t *testing.T) int {
	t.Helper()
	tk, err := e.cached.FindByID(context.Background(), retTicket)
	require.NoError(t, err)
	return tk.Sold
}

func (e *recoveryEnv) returns() *mongo.Collection {
	return e.tickets.Database().Collection("ticket_returns")
}

func (e *recoveryEnv) ageReturns(t *testing.T) {
	t.Helper()
	_, err := e.returns().UpdateMany(context.Background(), bson.M{"checkAt": bson.M{"$exists": true}},
		bson.M{"$set": bson.M{"checkAt": time.Now().Add(-time.Hour)}})
	require.NoError(t, err)
}

// recoverReturns runs a full reconciler pass with every waiting notice due.
func (e *recoveryEnv) recoverReturns(t *testing.T) {
	t.Helper()
	e.ageReturns(t)
	require.NoError(t, e.rec.Run(context.Background()))
}

// requireSettled asserts the counts and that nothing is left to do.
func (e *recoveryEnv) requireSettled(t *testing.T, want returnCounts) {
	t.Helper()
	require.Equal(t, want, e.returnCounts(t))
	entries, _ := e.state(t, retTicket).Raw["pendingReturns"].(bson.A)
	require.Empty(t, entries, "pending returns left on the ticket")
	waiting, err := e.returns().CountDocuments(context.Background(), bson.M{"_id": retOrder, "checkAt": bson.M{"$exists": true}})
	require.NoError(t, err)
	require.Zero(t, waiting, "notice still waiting")
}

// requireNotOversold asserts that neither MongoDB nor Redis offers more than
// is free, and that no other order's places were taken back.
func (e *recoveryEnv) requireNotOversold(t *testing.T) {
	t.Helper()
	s := e.state(t, retTicket)
	require.GreaterOrEqual(t, s.Sold, retOtherSold)
	require.LessOrEqual(t, s.Sold+s.Reserved, 10)
	require.LessOrEqual(t, e.avail(t, retTicket), 10-s.Sold-s.Reserved, "Redis offers more than is free")
}

func permutations(in []string) [][]string {
	if len(in) <= 1 {
		return [][]string{append([]string(nil), in...)}
	}
	var out [][]string
	for i, first := range in {
		rest := append(append([]string(nil), in[:i]...), in[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]string{first}, p...))
		}
	}
	return out
}

// Every order of the four notices, each then repeated in the same order and in
// reverse. The notices go through the consumer's handlers and the caching
// repository, as in production.
func TestPassReturn_ShouldReturnEachPlaceOnce_WhateverOrderTheNoticesArrive(t *testing.T) {
	orderNotice := func(extra string) []byte {
		return []byte(fmt.Sprintf(`{"data":{"orderId":%q,"ticketId":%q,"reservationId":%q%s}}`, retOrder, retTicket, retRes, extra))
	}
	notices := map[string]struct {
		topic   string
		payload []byte
	}{
		"created":   {appkafka.TopicOrderCreated, orderNotice("")},
		"completed": {appkafka.TopicOrderCompleted, orderNotice(`,"quantity":3`)},
		"cancelled": {appkafka.TopicOrderCancelled, orderNotice("")},
		"refund": {appkafka.TopicPassesRevoked, []byte(fmt.Sprintf(
			`{"data":{"orderId":%q,"usedQuantity":0,"usedSeatIds":[],"usedUnknown":false}}`, retOrder))},
	}

	for _, order := range permutations([]string{"created", "completed", "refund", "cancelled"}) {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			e := seedReturn(t)
			consumer, err := appkafka.NewOrderConsumer([]string{"127.0.0.1:1"}, "g", e.cached, nil, zap.NewNop())
			require.NoError(t, err)

			var completed, cancelled, refunded bool
			deliveries := append(append([]string(nil), order...), order...)
			for i := len(order) - 1; i >= 0; i-- {
				deliveries = append(deliveries, order[i])
			}
			for _, name := range deliveries {
				before := e.cachedSold(t) // fills the cache with the state before
				err := consumer.Handle(context.Background(), notices[name].topic, notices[name].payload)

				// A release and a sale of one reservation cannot both happen:
				// the later one is refused, as before.
				conflict := name == "completed" && cancelled || name == "cancelled" && completed
				if conflict {
					require.ErrorIs(t, err, repository.ErrReservationConflict, name)
				} else {
					require.NoError(t, err, name)
				}
				returnedBefore := completed && refunded
				completed = completed || (name == "completed" && !conflict)
				cancelled = cancelled || (name == "cancelled" && !conflict)
				refunded = refunded || name == "refund"

				want := countsHeld
				switch {
				case cancelled:
					want = countsReleased
				case completed && refunded:
					want = countsReturned
				case completed:
					want = countsSold
				}
				require.Equal(t, want, e.returnCounts(t), "after %s", name)
				if completed && refunded && !returnedBefore {
					require.Equal(t, want.Sold, e.cachedSold(t), "after %s the cached ticket still shows %d sold", name, before)
				}
			}
			if completed {
				e.requireSettled(t, countsReturned)
			}
			e.recoverReturns(t)
			if completed {
				e.requireSettled(t, countsReturned)
			} else {
				require.Equal(t, countsReleased, e.returnCounts(t))
			}
		})
	}
}

func TestPassReturn_ShouldReturnOnlyUnusedPlaces(t *testing.T) {
	for _, tc := range []struct {
		name     string
		used     int
		unknown  bool
		returned int
	}{
		{"none used", 0, false, 3},
		{"one used", 1, false, 2},
		{"all used", 3, false, 0},
		{"more used than bought", 4, false, 0},
		{"absurd used count", int(^uint(0) >> 1), false, 0},
		{"used pass unknown", 0, true, 0},
	} {
		for _, refundFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/refund first=%t", tc.name, refundFirst), func(t *testing.T) {
				e := seedReturn(t)
				if refundFirst {
					require.NoError(t, e.refund(tc.used, tc.unknown))
					// The first notice stands, also while it waits for the sale.
					require.NoError(t, e.refund(0, false))
					require.Equal(t, countsHeld, e.returnCounts(t))
				}
				require.NoError(t, e.finalise())
				if !refundFirst {
					require.NoError(t, e.refund(tc.used, tc.unknown))
				}
				want := counts(retQty-tc.returned, 0, 0, repository.ReservationStatusSold)
				e.requireSettled(t, want)

				// A later notice that says otherwise changes nothing.
				require.NoError(t, e.refund(0, false))
				require.NoError(t, e.finalise())
				e.recoverReturns(t)
				e.requireSettled(t, want)
			})
		}
	}
}

// Seated orders and orders without a reservation have no row here: nothing
// moves, and recovery stops looking after a while without forgetting.
func TestPassReturn_ShouldChangeNothing_WhenTheOrderHoldsNoReservationHere(t *testing.T) {
	e := seedReturn(t)
	ctx := context.Background()
	const stranger = "0c000000-0000-4000-8000-0000000000ff"
	before := e.returnCounts(t)
	require.NoError(t, e.cached.RecordPassesRevoked(ctx, stranger, 0, false))
	e.recoverReturns(t)
	require.Equal(t, before, e.returnCounts(t))

	var rec bson.M
	require.NoError(t, e.returns().FindOne(ctx, bson.M{"_id": stranger}).Decode(&rec))
	require.Contains(t, rec, "checkAt", "still waiting")
	require.EqualValues(t, 1, rec["tries"])
	require.NotContains(t, rec, "doneAt")

	_, err := e.returns().UpdateOne(ctx, bson.M{"_id": stranger},
		bson.M{"$set": bson.M{"receivedAt": time.Now().Add(-8 * 24 * time.Hour)}})
	require.NoError(t, err)
	e.recoverReturns(t)
	clear(rec)
	require.NoError(t, e.returns().FindOne(ctx, bson.M{"_id": stranger}).Decode(&rec))
	require.NotContains(t, rec, "checkAt", "no more periodic checks")
	require.NotContains(t, rec, "doneAt")
	require.Equal(t, before, e.returnCounts(t))
}

func TestPassReturn_ShouldSellReturnedPlacesAgain_WhenTheEventWasSoldOut(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, retTicket, retQty, 5)
	e.hold(t, retRes, retTicket, "u", retQty)
	require.NoError(t, e.finalise())

	listed := func() (all, available []int) {
		for _, availableOnly := range []bool{false, true} {
			tickets, err := e.cached.FindAll(ctx, repository.PaginationParams{AvailableOnly: availableOnly})
			require.NoError(t, err)
			for _, tk := range tickets {
				if availableOnly {
					available = append(available, tk.Sold)
				} else {
					all = append(all, tk.Sold)
				}
			}
		}
		return all, available
	}
	reserve := func(user string) error {
		_, err := e.server().ReserveQuota(ctx, &v1.ReserveQuotaRequest{
			TicketId: retTicket, ReservationId: otherRes, UserId: user, Quantity: retQty})
		return err
	}
	all, available := listed()
	require.Equal(t, []int{retQty}, all)
	require.Empty(t, available)
	require.Equal(t, retQty, e.cachedSold(t))
	require.Error(t, reserve("x"))

	require.NoError(t, e.refund(0, false))

	require.Zero(t, e.cachedSold(t))
	all, available = listed()
	require.Equal(t, []int{0}, all)
	require.Equal(t, []int{0}, available)
	require.NoError(t, reserve("x"))
	require.Zero(t, e.avail(t, retTicket))
}

// returnStep names one command of a return, in order.
type returnStep struct {
	name    string
	command string
	parts   []string
}

var (
	stepNotice   = returnStep{"notice", "findAndModify", []string{"ticket_returns"}}
	stepFindSold = returnStep{"find sold row", "find", []string{"ticket_reservations", retOrder}}
	stepPush     = returnStep{"push entry", "update", []string{"$push", "pendingReturns"}}
	stepClaim    = returnStep{"claim row", "findAndModify", []string{"ticket_reservations", "returnToken"}}
	stepLower    = returnStep{"lower sold", "findAndModify", []string{"pendingReturns", "$inc"}}
	stepDone     = returnStep{"mark done", "update", []string{"ticket_returns", "doneAt"}}
	returnSteps  = []returnStep{stepNotice, stepFindSold, stepPush, stepClaim, stepLower, stepDone}
)

// whilePaused runs op, holds it just before it sends the command that matches,
// runs other, then lets op go on and returns its error.
func (e *recoveryEnv) whilePaused(t *testing.T, match func(string, []byte) bool, op func() error, other func()) error {
	t.Helper()
	g := e.gate.arm(match)
	g.mu.Lock()
	g.onHit = nil
	g.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case <-g.hit:
	case err := <-done:
		t.Fatalf("the operation finished without reaching the step: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the step was not reached")
	}
	released := false
	release := func() {
		if !released {
			released = true
			close(g.release)
		}
	}
	defer release() // also when other fails the test
	other()
	release()
	return <-done
}

func (s returnStep) match() func(string, []byte) bool { return cmdHas(s.command, s.parts...) }

func TestPassReturn_ShouldReturnOnce_WhenRacingAtEveryStep(t *testing.T) {
	races := map[string]func(t *testing.T, e *recoveryEnv){
		"another notice": func(t *testing.T, e *recoveryEnv) {
			require.NoError(t, e.refund(0, false))
		},
		"full reconciler pass": func(t *testing.T, e *recoveryEnv) {
			e.recoverReturns(t)
		},
		"a repeated completed notice": func(t *testing.T, e *recoveryEnv) {
			require.NoError(t, e.finalise())
		},
		"organizer raises the quota": func(t *testing.T, e *recoveryEnv) {
			tk, err := e.repo.FindByID(context.Background(), retTicket)
			require.NoError(t, err)
			tk.Quota += 5
			require.NoError(t, e.cached.Update(context.Background(), tk))
		},
	}
	for name, race := range races {
		for _, step := range returnSteps {
			t.Run(name+"/"+step.name, func(t *testing.T) {
				e := seedReturn(t)
				require.NoError(t, e.finalise())
				err := e.whilePaused(t, step.match(), func() error { return e.refund(0, false) }, func() {
					race(t, e)
					e.requireNotOversold(t)
				})
				require.NoError(t, err)

				want := countsReturned
				tk, err := e.repo.FindByID(context.Background(), retTicket)
				require.NoError(t, err)
				want.Available += tk.Quota - 10
				e.requireNotOversold(t)
				e.recoverReturns(t)
				e.requireSettled(t, want)
			})
		}
	}
}

// A quota change prepared before a return must not put the old sold count back.
func TestPassReturn_ShouldRefuseAStaleQuotaChange_AfterAReturn(t *testing.T) {
	e := seedReturn(t)
	ctx := context.Background()
	require.NoError(t, e.finalise())
	stale, err := e.repo.FindByID(ctx, retTicket)
	require.NoError(t, err)
	require.NoError(t, e.refund(0, false))
	stale.Quota = 20
	require.ErrorIs(t, e.cached.Update(ctx, stale), repository.ErrVersionConflict)
	e.requireSettled(t, countsReturned)
}

// The refund arrives before the sale is counted: at each step of the finalise,
// and of the notice itself.
func TestPassReturn_ShouldReturnOnce_WhenTheNoticeRacesTheSale(t *testing.T) {
	sale := map[string]func(string, []byte) bool{
		"sale: record pending end": stepRecord.match(),
		"sale: end the row":        stepTransition.match(),
		"sale: count it":           stepApply.match(),
		"sale: look for a notice":  cmdHas("find", "ticket_returns"),
	}
	for name, match := range sale {
		t.Run(name, func(t *testing.T) {
			e := seedReturn(t)
			err := e.whilePaused(t, match, e.finalise, func() {
				require.NoError(t, e.refund(0, false))
				e.requireNotOversold(t)
			})
			require.NoError(t, err)
			e.requireSettled(t, countsReturned)
		})
	}
	for _, step := range []returnStep{stepNotice, stepFindSold} {
		t.Run("notice: "+step.name, func(t *testing.T) {
			e := seedReturn(t)
			err := e.whilePaused(t, step.match(), func() error { return e.refund(0, false) }, func() {
				require.NoError(t, e.finalise())
			})
			require.NoError(t, err)
			e.requireSettled(t, countsReturned)
		})
	}
}

// With exactly the refunded places free to come back, a new buyer gets them only
// once they are really off the sold count.
func TestPassReturn_ShouldNotOversell_WhenABuyerRacesTheReturn(t *testing.T) {
	for _, step := range returnSteps {
		t.Run(step.name, func(t *testing.T) {
			e := seedReturn(t)
			ctx := context.Background()
			require.NoError(t, e.finalise())
			e.hold(t, "0b000000-0000-4000-8000-000000000004", retTicket, "y", 3) // sold out
			buy := func() error {
				return e.cached.CreateReservation(ctx, &repository.TicketReservation{
					ID: "0b000000-0000-4000-8000-000000000005", TicketID: retTicket, UserID: "x", Quantity: retQty})
			}
			var bought error
			require.NoError(t, e.whilePaused(t, step.match(), func() error { return e.refund(0, false) }, func() {
				bought = buy()
				e.requireNotOversold(t)
			}))
			if step.name != stepDone.name {
				require.Error(t, bought, "the places are not back yet")
				// Redis was not reseeded, so it has been credited by the return.
				require.NoError(t, buy())
			} else {
				require.NoError(t, bought)
			}
			e.requireNotOversold(t)
			s := e.state(t, retTicket)
			require.Equal(t, retOtherSold, s.Sold)
			require.Equal(t, 10-retOtherSold, s.Reserved)
			require.Zero(t, e.avail(t, retTicket))
		})
	}
}

// A reconciler that seeds Redis between the MongoDB update and the credit must
// not have the places counted twice.
func TestPassReturn_ShouldNotCreditRedisTwice_WhenReseededBeforeTheCredit(t *testing.T) {
	e := seedReturn(t)
	require.NoError(t, e.finalise())
	e.quotaHook.set(func(op string) {
		if op == "return" {
			require.NoError(t, e.quota.Seed(context.Background(), retTicket, countsReturned.Available, true))
		}
	})
	require.NoError(t, e.refund(0, false))
	e.requireSettled(t, countsReturned)
}

// Each write of a return either refused by the server or applied with the answer
// lost. Recovery comes from the redelivered notice or from the reconciler.
func TestPassReturn_ShouldSettleOnce_WhenAWriteIsLostOrAnswersAnError(t *testing.T) {
	for _, step := range []returnStep{stepNotice, stepPush, stepClaim, stepLower, stepDone} {
		for _, kind := range []faultKind{faultReject, faultLost} {
			for _, variant := range []string{"redelivery", "reconciler"} {
				if step.name == stepNotice.name && kind == faultReject && variant == "reconciler" {
					continue // nothing was stored; only the redelivery can bring it
				}
				t.Run(fmt.Sprintf("%s/%s/%s", step.name, kind, variant), func(t *testing.T) {
					e := seedReturn(t)
					require.NoError(t, e.finalise())
					e.faultCommand(t, step.command, step.match(), kind)

					err := e.refund(0, false)
					// A claim that was applied is found by reading the row back.
					if step.name != stepClaim.name || kind != faultLost {
						require.Error(t, err)
					}
					e.requireNotOversold(t)

					if variant == "redelivery" {
						require.NoError(t, e.refund(0, false))
						e.requireNotOversold(t)
					}
					e.recoverReturns(t)
					e.requireSettled(t, countsReturned)
				})
			}
		}
	}
}

func TestPassReturn_ShouldKeepPlacesUnavailable_WhileRedisCannotBeCredited(t *testing.T) {
	e := seedReturn(t)
	require.NoError(t, e.finalise())
	e.quotaHook.lose("return")
	require.NoError(t, e.refund(0, false))
	assert.Equal(t, countsSold.Available, e.avail(t, retTicket))
	require.Equal(t, countsReturned.Sold, e.state(t, retTicket).Sold)

	require.NoError(t, e.rec.Run(context.Background()))
	e.requireSettled(t, countsReturned)
}

// An older replica finalises without looking for a notice, and so does a
// finalise whose look fails. Recovery finishes both, with or without Redis.
func TestPassReturn_ShouldBeFinishedByRecovery_WhenTheSaleDidNotSeeTheNotice(t *testing.T) {
	for _, redisless := range []bool{false, true} {
		t.Run(fmt.Sprintf("redisless=%t", redisless), func(t *testing.T) {
			var extra []repository.Option
			if redisless {
				extra = append(extra, repository.WithQuotaManager(nil))
			}
			e := newRecoveryEnv(t, extra...)
			ctx := context.Background()
			e.seed(t, retTicket, 10, 5)
			e.hold(t, retRes, retTicket, "u", retQty)
			require.NoError(t, e.refund(0, false))

			e.faultCommand(t, "find", cmdHas("find", "ticket_returns"), faultReject)
			require.NoError(t, e.finalise(), "the sale stands although the notice could not be read")
			require.Equal(t, retQty, e.state(t, retTicket).Sold)

			if !redisless {
				e.recoverReturns(t)
				require.Equal(t, 10, e.avail(t, retTicket))
			} else {
				e.ageReturns(t)
				loopCtx, cancel := context.WithCancel(ctx)
				stopped := make(chan struct{})
				go func() {
					defer close(stopped)
					reconciler.RunPendingHoldRecovery(loopCtx, e.repo, time.Hour, zap.NewNop())
				}()
				require.Eventually(t, func() bool { return e.state(t, retTicket).Sold == 0 }, 20*time.Second, 20*time.Millisecond)
				cancel()
				<-stopped
			}
			require.Zero(t, e.state(t, retTicket).Sold)
		})
	}
}

// A notice that cannot be settled is put back and does not hold up the others,
// and the sold count never goes below what the other orders bought.
func TestPassReturn_ShouldPutAFailingNoticeBack_WithoutHoldingUpOthers(t *testing.T) {
	e := seedReturn(t)
	ctx := context.Background()
	const badTicket, badRes, badOrder = "0a000000-0000-4000-8000-000000000009",
		"0b000000-0000-4000-8000-000000000009", "0c000000-0000-4000-8000-000000000009"
	e.seed(t, badTicket, 10, 5)
	e.hold(t, badRes, badTicket, "u", 2)
	require.NoError(t, e.cached.FinalizeReservation(ctx, badRes, badOrder))
	_, err := e.tickets.UpdateOne(ctx, bson.M{"_id": badTicket}, bson.M{"$set": bson.M{"sold": int32(1)}})
	require.NoError(t, err)

	require.Error(t, e.cached.RecordPassesRevoked(ctx, badOrder, 0, false))
	require.NoError(t, e.finalise())
	e.faultCommand(t, "update", stepPush.match(), faultReject)
	require.Error(t, e.refund(0, false))

	e.ageReturns(t)
	n, err := e.repo.RecoverPassReturns(ctx)
	require.Error(t, err)
	require.Equal(t, 1, n)
	e.requireSettled(t, countsReturned)
	require.Equal(t, 1, e.state(t, badTicket).Sold)

	n, err = e.repo.RecoverPassReturns(ctx)
	require.NoError(t, err, "the failing notice is not due again yet")
	require.Zero(t, n)
}

// A claim that reaches MongoDB after its caller gave up must not land: its entry
// is gone from the ticket by then, so the row would carry a token that lowers
// nothing and the places would never come back. The server refuses the first
// send; the same command is then sent again, as a late arrival would be.
func TestPassReturn_ShouldRefuseAClaimThatArrivesAfterItsCallerGaveUp(t *testing.T) {
	e := seedReturn(t)
	ctx := context.Background()
	require.NoError(t, e.finalise())

	var claim bson.Raw
	matches := stepClaim.match()
	e.faultCommand(t, stepClaim.command, func(name string, cmd []byte) bool {
		if !matches(name, cmd) {
			return false
		}
		claim = append(bson.Raw(nil), cmd...) // the driver reuses the buffer
		return true
	}, faultReject)
	require.Error(t, e.refund(0, false))
	require.NotEmpty(t, claim)

	var sent bson.D
	require.NoError(t, bson.Unmarshal(claim, &sent))
	var late bson.D
	for _, field := range sent {
		switch field.Key {
		case "lsid", "txnNumber", "$clusterTime", "$db", "$readPreference": // of the first send's session
		default:
			late = append(late, field)
		}
	}
	var reply bson.M
	require.NoError(t, e.resv.Database().RunCommand(ctx, late).Decode(&reply))
	require.Nil(t, reply["value"], "the late claim matched the reservation")
	e.requireNotOversold(t)
	require.Equal(t, countsSold, e.returnCounts(t))

	e.recoverReturns(t)
	e.requireSettled(t, countsReturned)
}
