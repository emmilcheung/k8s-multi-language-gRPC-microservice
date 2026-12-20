package integration_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	grpcserver "github.com/acme/ticket-service/internal/grpc"
	"github.com/acme/ticket-service/internal/repository"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// These tests drive the ReserveQuota handler through the failure windows of the
// reservation: an operator editing the per-user cap, a failing Redis release, a
// failing first read, and a cancelled or timed-out request. Each one checks the
// answer the caller gets and the balances in both stores, including holds that
// existed before the request.

func isGuardedUpdate(e *event.CommandStartedEvent) bool {
	return e.CommandName == "update" && strings.Contains(e.Command.String(), "$expr")
}

// onNthGuardedUpdate runs fn at the start of the n-th (1-based) guarded counter
// update of the reservation under test.
func (e *reservationEnv) onNthGuardedUpdate(n int, fn func(ctx context.Context)) {
	count := 0
	e.counter.onStart = func(ctx context.Context, ev *event.CommandStartedEvent) {
		if isGuardedUpdate(ev) {
			count++
			if count == n {
				fn(ctx)
			}
		}
	}
}

func reserveOnce(env *reservationEnv, ctx context.Context, ticket, id, user string, qty int32) error {
	srv := grpcserver.NewTicketGrpcServer(env.repo, zap.NewNop())
	_, err := srv.ReserveQuota(ctx, &v1.ReserveQuotaRequest{TicketId: ticket, ReservationId: id, UserId: user, Quantity: qty})
	return err
}

// balances is a point-in-time view of everything a reservation can leave behind.
type balances struct{ reserved, sold, rows, redisAvail, redisUser int }

func (e *reservationEnv) balances(t *testing.T, ticket, user string) balances {
	t.Helper()
	ctx := context.Background()
	var tk repository.Ticket
	require.NoError(t, e.raw.Collection("tickets").FindOne(ctx, bson.M{"_id": ticket}).Decode(&tk))
	n, err := e.raw.Collection("ticket_reservations").CountDocuments(ctx, bson.M{"ticketId": ticket})
	require.NoError(t, err)
	b := balances{reserved: tk.Reserved, sold: tk.Sold, rows: int(n)}
	if e.quota != nil {
		b.redisAvail, b.redisUser = e.redisAvailable(t, ticket), e.redisUserReserved(t, ticket, user)
	}
	return b
}

// modeEnv returns an environment with a quota hook (Redis mode) or without Redis.
func modeEnv(t *testing.T, uri string, withRedis bool) *reservationEnv {
	t.Helper()
	if withRedis {
		env, _ := redisHookedEnv(t, uri)
		return env
	}
	return newReservationEnv(t, uri, dbName(t.Name()), false)
}

// want builds the expected balances, dropping the Redis figures in Mongo-only mode.
func (e *reservationEnv) want(reserved, sold, rows, avail, user int) balances {
	if e.quota == nil {
		avail, user = 0, 0
	}
	return balances{reserved, sold, rows, avail, user}
}

var bothModes = []struct {
	name  string
	redis bool
}{{"mongo-only", false}, {"redis", true}}

func failingRelease(context.Context) error { return errors.New("NOPERM scripting denied") }

// Cap raised 2→3 and 2→4 after the gate, with Redis releases failing: the hold
// taken for the request is valid under a larger cap, so it is kept, no release
// is attempted and no second debit is taken.
func TestReserveQuota_ShouldKeepTheHoldAndSucceed_WhenCapRisesAndReleaseWouldFail(t *testing.T) {
	uri := startPerfMongo(t)
	for _, newCap := range []int{3, 4} {
		newCap := newCap
		t.Run(map[int]string{3: "cap-3", 4: "cap-4"}[newCap], func(t *testing.T) {
			env, hook := redisHookedEnv(t, uri)
			env.seed(t, "t", 6, 2)
			hook.releaseFn = failingRelease
			hook.after = func(int) { env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": newCap}}) }

			err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 2)

			require.NoError(t, err)
			assert.Equal(t, balances{reserved: 2, rows: 1, redisAvail: 4, redisUser: 2}, env.balances(t, "t", "u-1"))
			assert.EqualValues(t, 1, hook.reserveCalls.Load(), "one Redis debit per request")
			assert.Zero(t, hook.releaseCalls.Load(), "a valid hold is never released and re-taken")
			env.assertLedgerMatchesCounters(t, "t", 6, 1)
		})
	}
}

// Cap lowered while the release fails: the outcome of the release is unknown, so
// the request stops with an internal error and is not debited a second time. The
// failure is logged; nothing is written to Mongo.
func TestReserveQuota_ShouldFailLoudAndNotDebitAgain_WhenCapDropsAndReleaseFails(t *testing.T) {
	uri := startPerfMongo(t)
	core, logs := observer.New(zap.ErrorLevel)
	env, hook := redisHookedEnv(t, uri, repository.WithLogger(zap.New(core)))
	env.seed(t, "t", 6, 2)
	hook.releaseFn = failingRelease
	hook.after = func(int) { env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": 1}}) }

	err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 2)

	assert.Equal(t, codes.Internal, status.Code(err), "an unconfirmed release is not a cap answer: %v", err)
	assert.EqualValues(t, 1, hook.reserveCalls.Load(), "no second debit after an unconfirmed release")
	assert.EqualValues(t, 1, hook.releaseCalls.Load(), "the release is not retried")
	b := env.balances(t, "t", "u-1")
	assert.Equal(t, 0, b.reserved)
	assert.Equal(t, 0, b.rows)
	assert.Len(t, logs.FilterMessageSnippet("failed to release Redis quota hold").All(), 1, "the stranded hold is reported")
}

// Cap lowered with another hold of the same buyer already in place: the
// revalidation counts it, so the request is refused as a per-user violation and
// both stores keep exactly the pre-existing hold.
func TestReserveQuota_ShouldRefuseAndKeepPriorHold_WhenCapDropsBelowExistingPlusRequested(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "t", 10, 2)
	require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("prior", "t", "u-1", 1)))
	require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("other-user", "t", "u-2", 1)))
	before := env.balances(t, "t", "u-1")
	hook.reserveCalls.Store(0)
	hook.after = func(int) { env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": 1}}) }

	err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 1)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Equal(t, before, env.balances(t, "t", "u-1"), "pre-existing holds untouched in Mongo and Redis")
	assert.Equal(t, 1, env.redisUserReserved(t, "t", "u-2"), "another buyer's balance untouched")
	assert.EqualValues(t, 2, hook.reserveCalls.Load(), "re-gated once, after the release was confirmed")
	env.assertLedgerMatchesCounters(t, "t", 10, 2)
}

// Cap raised on a buyer who already holds seats keeps every balance exact.
func TestReserveQuota_ShouldAddToPriorHold_WhenCapRisesAfterGate(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "t", 10, 2)
	require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("prior", "t", "u-1", 2)))
	hook.reserveCalls.Store(0)
	hook.after = func(int) { env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": 4}}) }

	// Under the old cap of 2 the gate itself refuses; raise before the request so
	// the gate admits, then raise again after the gate.
	env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": 3}})
	err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 1)

	require.NoError(t, err)
	assert.Equal(t, balances{reserved: 3, rows: 2, redisAvail: 7, redisUser: 3}, env.balances(t, "t", "u-1"))
	assert.EqualValues(t, 1, hook.reserveCalls.Load())
	env.assertLedgerMatchesCounters(t, "t", 10, 2)
}

// Alternating caps: raise, lower, raise on consecutive guarded updates. The
// request gives up after the bound with an internal error, every release is
// confirmed before a re-debit, and nothing is left behind. Unrelated data on
// another ticket is not touched.
func TestReserveQuota_ShouldLeaveNothing_WhenCapAlternates(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "t", 6, 2)
	env.seed(t, "other", 5, 2)
	require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("o1", "other", "u-1", 2)))
	otherBefore := env.balances(t, "other", "u-1")
	hook.reserveCalls.Store(0)
	caps := []int{3, 2, 3}
	n := 0
	env.counter.onStart = func(_ context.Context, e *event.CommandStartedEvent) {
		if isGuardedUpdate(e) && n < len(caps) {
			env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": caps[n]}})
			n++
		}
	}

	err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 2)

	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Equal(t, balances{redisAvail: 6}, env.balances(t, "t", "u-1"))
	assert.EqualValues(t, 2, hook.reserveCalls.Load(), "re-debited only after the lowering release was confirmed")
	assert.EqualValues(t, 2, hook.releaseCalls.Load())
	assert.Equal(t, otherBefore, env.balances(t, "other", "u-1"))
}

// A request that turns the ticket into a seated one while the cap changes is
// refused by the same seated rule that ran before the write, and its hold is
// released.
func TestReserveQuota_ShouldRefuseSeated_WhenTicketBecomesSeatedDuringCapChange(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "t", 6, 2)
	hook.after = func(int) {
		env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": 3, "seatingPlanId": "plan-1"}})
	}

	err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 2)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Equal(t, balances{redisAvail: 6}, env.balances(t, "t", "u-1"))
}

// A transient failure of the first ticket read (server code 112) is the same
// answer the handler always gave — internal error — and must not let the
// request in around Redis.
func TestReserveQuota_ShouldReturnInternalWithoutWrites_WhenFirstReadFails(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "t", 6, 2)
	failCommandsWithCode(t, env, []string{"find"}, 0, 1, 112)
	env.counter.reset()

	err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 2)

	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	counts, _ := env.counter.snapshot()
	assert.Equal(t, 1, counts["find"], "the failed read is not retried around the gate")
	assert.Zero(t, counts["update"]+counts["insert"]+counts["aggregate"])
	assert.Zero(t, hook.reserveCalls.Load()+hook.releaseCalls.Load(), "Redis untouched")
	assert.Equal(t, balances{redisAvail: 6}, env.balances(t, "t", "u-1"))
	// The request can simply be retried.
	require.NoError(t, reserveOnce(env, context.Background(), "t", "r1", "u-1", 2))
	assert.Equal(t, balances{reserved: 2, rows: 1, redisAvail: 4, redisUser: 2}, env.balances(t, "t", "u-1"))
}

// The request is cancelled or times out at the second guarded update (after a
// cap raise forced a second attempt): the caller gets an internal error, and the
// hold is released on a context that outlives the request.
func TestReserveQuota_ShouldReleaseHold_WhenRequestEndsAtSecondUpdate(t *testing.T) {
	uri := startPerfMongo(t)
	cases := map[string]func(parent context.Context) (context.Context, func(), func(context.Context)){
		"cancelled": func(parent context.Context) (context.Context, func(), func(context.Context)) {
			ctx, cancel := context.WithCancel(parent)
			return ctx, cancel, func(context.Context) { cancel() }
		},
		"deadline": func(parent context.Context) (context.Context, func(), func(context.Context)) {
			ctx, cancel := context.WithTimeout(parent, 100*time.Millisecond)
			return ctx, cancel, func(context.Context) { time.Sleep(150 * time.Millisecond) }
		},
	}
	for name, mk := range cases {
		mk := mk
		t.Run(name, func(t *testing.T) {
			env, hook := redisHookedEnv(t, uri)
			env.seed(t, "t", 6, 2)
			hook.after = func(int) { env.setCap(t, "t", bson.M{"$set": bson.M{"maxPerUser": 3}}) }
			ctx, cancel, atSecond := mk(context.Background())
			defer cancel()
			env.onNthGuardedUpdate(2, atSecond)

			err := reserveOnce(env, ctx, "t", "r1", "u-1", 2)

			assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
			assert.Equal(t, balances{redisAvail: 6}, env.balances(t, "t", "u-1"))
			assert.EqualValues(t, 1, hook.releaseCalls.Load())
			assert.EqualValues(t, 1, hook.releaseCtxOK.Load(), "cleanup does not inherit the request's cancellation")
		})
	}
}

// Cancelled at the first guarded update and at the insert: nothing is left in
// Mongo or Redis, whichever write was in flight.
func TestReserveQuota_ShouldRestoreBalances_WhenRequestIsCancelledAtFirstUpdateOrInsert(t *testing.T) {
	uri := startPerfMongo(t)
	for _, at := range []string{"update", "insert"} {
		at := at
		t.Run(at, func(t *testing.T) {
			env, _ := redisHookedEnv(t, uri)
			env.seed(t, "t", 6, 2)
			require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("prior", "t", "u-2", 1)))
			before2 := env.balances(t, "t", "u-2")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			env.counter.onStart = func(_ context.Context, e *event.CommandStartedEvent) {
				if (at == "update" && isGuardedUpdate(e)) || (at == "insert" && e.CommandName == "insert") {
					cancel()
				}
			}

			err := reserveOnce(env, ctx, "t", "r1", "u-1", 2)

			assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
			wantRows := 1
			if at == "insert" {
				// The cancelled insert is settled by re-inserting the same document;
				// the caller is gone, so that hold is released and its row ends
				// RELEASED.
				wantRows = 2
			}
			assert.Equal(t, balances{reserved: 1, rows: wantRows, redisAvail: 5, redisUser: 0}, env.balances(t, "t", "u-1"))
			assert.Equal(t, before2.redisUser, env.redisUserReserved(t, "t", "u-2"))
			env.assertLedgerMatchesCounters(t, "t", 6, wantRows)
		})
	}
}

// An insert that reports a failure but did commit (a write-concern error is
// returned after the document is written) must not be undone: one debit stays,
// the request succeeds, and a later buyer can take exactly what is left.
func TestReserveQuota_ShouldNotUndoCommittedInsert_WhenInsertReportsFailure(t *testing.T) {
	uri := startPerfMongo(t)
	for _, m := range bothModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			env := modeEnv(t, uri, m.redis)
			env.seed(t, "t", 6, 6)
			failInsertWithWriteConcernError(t, env)

			require.NoError(t, reserveOnce(env, context.Background(), "t", "r1", "u-1", 2))

			assert.Equal(t, env.want(2, 0, 1, 4, 2), env.balances(t, "t", "u-1"))
			assert.Equal(t, codes.ResourceExhausted, status.Code(reserveOnce(env, context.Background(), "t", "r2", "u-2", 5)))
			require.NoError(t, reserveOnce(env, context.Background(), "t", "r3", "u-2", 4))
			assert.Equal(t, env.want(6, 0, 2, 0, 2), env.balances(t, "t", "u-1"))
			env.assertLedgerMatchesCounters(t, "t", 6, 2)
		})
	}
}

func failInsertWithWriteConcernError(t *testing.T, env *reservationEnv) {
	t.Helper()
	admin := env.raw.Client().Database("admin")
	require.NoError(t, admin.RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
		{Key: "data", Value: bson.D{
			{Key: "failCommands", Value: []string{"insert"}},
			{Key: "writeConcernError", Value: bson.D{{Key: "code", Value: 64}, {Key: "errmsg", Value: "injected"}}},
		}},
	}).Err())
	t.Cleanup(func() {
		_ = admin.RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
}

// A rejected insert (server code 112) on an ID that already has a row must not be
// taken as success by the older row, and must not leave a second debit behind.
// The handler's normal idempotency rules then decide: an identical live
// reservation is an idempotent OK, anything else keeps its usual error.
func TestReserveQuota_ShouldKeepIdempotencyAndBalances_WhenRejectedInsertReusesExistingID(t *testing.T) {
	uri := startPerfMongo(t)
	type tc struct {
		name     string
		prepare  func(t *testing.T, env *reservationEnv)
		qty      int32
		wantCode codes.Code
		want     func(env *reservationEnv) balances
		nextBuy  int32 // what a different buyer can then take
	}
	cases := []tc{
		{"reserved-same-quantity", func(t *testing.T, env *reservationEnv) {}, 2, codes.OK,
			func(e *reservationEnv) balances { return e.want(3, 0, 2, 7, 3) }, 6},
		{"reserved-different-quantity", func(t *testing.T, env *reservationEnv) {}, 1, codes.Internal,
			func(e *reservationEnv) balances { return e.want(3, 0, 2, 7, 3) }, 6},
		{"released", func(t *testing.T, env *reservationEnv) {
			require.NoError(t, env.repo.ReleaseReservation(context.Background(), "r1"))
		}, 2, codes.FailedPrecondition,
			func(e *reservationEnv) balances { return e.want(1, 0, 2, 9, 1) }, 6},
		{"sold", func(t *testing.T, env *reservationEnv) {
			require.NoError(t, env.repo.FinalizeReservation(context.Background(), "r1", "order-1"))
		}, 2, codes.FailedPrecondition,
			func(e *reservationEnv) balances { return e.want(1, 2, 2, 7, 1) }, 6},
	}
	for _, m := range bothModes {
		for _, c := range cases {
			m, c := m, c
			t.Run(m.name+"/"+c.name, func(t *testing.T) {
				env := modeEnv(t, uri, m.redis)
				env.seed(t, "t", 10, 6)
				// Prior balance: u-1 already holds 1 unit under another ID (r0).
				require.NoError(t, reserveOnce(env, context.Background(), "t", "r0", "u-1", 1))
				require.NoError(t, reserveOnce(env, context.Background(), "t", "r1", "u-1", 2))
				c.prepare(t, env)
				failCommandsWithCode(t, env, []string{"insert"}, 0, 1, 112)

				err := reserveOnce(env, context.Background(), "t", "r1", "u-1", c.qty)

				assert.Equal(t, c.wantCode, status.Code(err), "%v", err)
				assert.Equal(t, c.want(env), env.balances(t, "t", "u-1"))
				env.assertLedgerMatchesCounters(t, "t", 10, 2)
				// A legitimate next buyer is not starved by a phantom debit.
				require.NoError(t, reserveOnce(env, context.Background(), "t", "next", "u-9", c.nextBuy))
			})
		}
	}
}

// The insert is rejected and every later find fails too: nothing can be
// verified, but the rejection is definite, so exactly this attempt is unwound.
func TestReserveQuota_ShouldUnwindOnlyThisAttempt_WhenInsertRejectedAndReadsFail(t *testing.T) {
	uri := startPerfMongo(t)
	for _, m := range bothModes {
		for _, prior := range []bool{false, true} {
			m, prior := m, prior
			t.Run(m.name+map[bool]string{false: "/empty", true: "/prior-balances"}[prior], func(t *testing.T) {
				env := modeEnv(t, uri, m.redis)
				env.seed(t, "t", 10, 6)
				before := env.want(0, 0, 0, 10, 0)
				if prior {
					require.NoError(t, reserveOnce(env, context.Background(), "t", "r0", "u-1", 1))
					before = env.want(1, 0, 1, 9, 1)
				}
				// Let the ticket read through, then fail the insert and every read.
				failCommandsWithCode(t, env, []string{"find", "insert"}, 1, 0, 112)

				err := reserveOnce(env, context.Background(), "t", "r1", "u-1", 2)

				assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
				clearFailPoint(t, env)
				assert.Equal(t, before, env.balances(t, "t", "u-1"))
				env.assertLedgerMatchesCounters(t, "t", 10, map[bool]int{false: 0, true: 1}[prior])
				require.NoError(t, reserveOnce(env, context.Background(), "t", "next", "u-9", 6))
			})
		}
	}
}

func clearFailPoint(t *testing.T, env *reservationEnv) {
	t.Helper()
	require.NoError(t, env.raw.Client().Database("admin").RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"},
	}).Err())
}

// An uncertain insert error (cancelled request) on an ID owned by an older
// reservation must not be reported as success and must not debit twice, whatever
// the older row's quantity or status.
func TestReserveQuota_ShouldNotReportSuccess_WhenCancelledInsertReusesExistingID(t *testing.T) {
	uri := startPerfMongo(t)
	for _, m := range bothModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			env := modeEnv(t, uri, m.redis)
			env.seed(t, "t", 10, 6)
			require.NoError(t, reserveOnce(env, context.Background(), "t", "r1", "u-1", 1))
			before := env.balances(t, "t", "u-1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			env.counter.onStart = func(_ context.Context, e *event.CommandStartedEvent) {
				if e.CommandName == "insert" {
					cancel()
				}
			}

			err := reserveOnce(env, ctx, "t", "r1", "u-1", 2)

			assert.NotEqual(t, codes.OK, status.Code(err), "an older row is not proof this attempt committed")
			assert.Equal(t, before, env.balances(t, "t", "u-1"))
			env.assertLedgerMatchesCounters(t, "t", 10, 1)
		})
	}
}

// Many callers replay the same reservation ID at once: one row, one debit, every
// caller sees the idempotent OK.
func TestReserveQuota_ShouldDebitOnce_WhenSameIDIsReplayedConcurrently(t *testing.T) {
	uri := startPerfMongo(t)
	for _, m := range bothModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			env := modeEnv(t, uri, m.redis)
			env.seed(t, "t", 40, 40)
			const n = 8
			var wg sync.WaitGroup
			results := make(chan codes.Code, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results <- status.Code(reserveOnce(env, context.Background(), "t", "same", "u-1", 2))
				}()
			}
			wg.Wait()
			close(results)
			for c := range results {
				assert.Equal(t, codes.OK, c)
			}
			assert.Equal(t, env.want(2, 0, 1, 38, 2), env.balances(t, "t", "u-1"))
			env.assertLedgerMatchesCounters(t, "t", 40, 1)
		})
	}
}

// The last seat under contention through the handler with Redis: one winner,
// the rest sold out, and the Redis balances equal the single winner's hold.
func TestReserveQuota_ShouldGrantLastSeatOnce_WhenManyBuyersRaceWithRedis(t *testing.T) {
	uri := startPerfMongo(t)
	env, _ := redisHookedEnv(t, uri)
	env.seed(t, "t", 1, 2)
	const n = 12
	var wg sync.WaitGroup
	codesCh := make(chan codes.Code, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codesCh <- status.Code(reserveOnce(env, context.Background(), "t", "r-"+string(rune('a'+i)), "u-"+string(rune('a'+i)), 1))
		}(i)
	}
	wg.Wait()
	close(codesCh)
	got := map[codes.Code]int{}
	for c := range codesCh {
		got[c]++
	}
	assert.Equal(t, map[codes.Code]int{codes.OK: 1, codes.ResourceExhausted: n - 1}, got)
	assert.Equal(t, 0, env.redisAvailable(t, "t"))
	env.assertLedgerMatchesCounters(t, "t", 1, 1)
}
