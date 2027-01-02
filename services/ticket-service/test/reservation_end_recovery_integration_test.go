package integration_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// These tests cover a reservation that ends (release, finalize, expiry sweep)
// while the ticket's counter update is lost. They run through the production
// wiring: the caching repository wrapper for the calls and a full reconciler
// pass for recovery.

// faultKind is how an injected failure behaves.
type faultKind string

const (
	faultReject faultKind = "reject" // the server refuses the command: nothing is applied
	faultLost   faultKind = "lost"   // the command is applied but the reply is an error
)

// step names one of the three writes of ending a reservation.
type endStep string

const (
	stepRecord     endStep = "record"     // ticket: pending end pushed
	stepTransition endStep = "transition" // ledger row RESERVED -> ended
	stepApply      endStep = "apply"      // ticket: counters changed, entry pulled
)

func (s endStep) match() func(string, []byte) bool {
	switch s {
	case stepRecord:
		return cmdHas("update", "$push", "pendingEnds")
	case stepTransition:
		return cmdHas("findAndModify", "ticket_reservations")
	default:
		return cmdHas("update", "tickets", "$inc", "reserved")
	}
}

func (s endStep) command() string {
	if s == stepTransition {
		return "findAndModify"
	}
	return "update"
}

// fault makes the next command of the given step fail as kind says. The failure
// point is armed from the driver's command monitor just before that very
// command is sent, so no other command can consume it.
func (e *recoveryEnv) fault(t *testing.T, step endStep, kind faultKind) {
	t.Helper()
	e.faultCommand(t, step.command(), step.match(), kind)
}

// faultCommand is fault for the next command that matches.
func (e *recoveryEnv) faultCommand(t *testing.T, command string, match func(string, []byte) bool, kind faultKind) {
	t.Helper()
	data := bson.M{"failCommands": bson.A{command}}
	if kind == faultReject {
		data["errorCode"] = 2
	} else {
		data["writeConcernError"] = bson.M{"code": 64, "errmsg": "waiting for replication timed out"}
	}
	g := e.gate.arm(match)
	g.mu.Lock()
	g.onHit = func() {
		err := e.admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.M{"times": 1}},
			{Key: "data", Value: data},
		}).Err()
		if err != nil {
			t.Errorf("arm failpoint: %v", err)
		}
	}
	g.mu.Unlock()
	close(g.release) // do not pause: only run onHit
	t.Cleanup(func() {
		_ = e.admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
}

// pause holds the next command of the step before it is sent.
func (e *recoveryEnv) pause(step endStep) *gate {
	g := e.gate.arm(step.match())
	g.mu.Lock()
	g.onHit = nil
	g.mu.Unlock()
	return g
}

func (e *recoveryEnv) ageEnds(t *testing.T, ticketID string) {
	t.Helper()
	_, err := e.tickets.UpdateOne(context.Background(), bson.M{"_id": ticketID, "pendingEnds.0": bson.M{"$exists": true}},
		bson.M{"$set": bson.M{"pendingEnds.$[].at": time.Now().Add(-time.Hour)}})
	require.NoError(t, err)
}

type ticketState struct {
	Reserved int `bson:"reserved"`
	Sold     int `bson:"sold"`
	Ends     int
	Raw      bson.M
}

func (e *recoveryEnv) state(t *testing.T, id string) ticketState {
	t.Helper()
	var raw bson.M
	require.NoError(t, e.tickets.FindOne(context.Background(), bson.M{"_id": id}).Decode(&raw))
	var d struct {
		Reserved int `bson:"reserved"`
		Sold     int `bson:"sold"`
		Ends     []bson.M
	}
	b, err := bson.Marshal(raw)
	require.NoError(t, err)
	require.NoError(t, bson.Unmarshal(b, &d))
	pe, _ := raw["pendingEnds"].(bson.A)
	return ticketState{Reserved: d.Reserved, Sold: d.Sold, Ends: len(pe), Raw: raw}
}

func (e *recoveryEnv) rowStatus(t *testing.T, id string) repository.ReservationStatus {
	t.Helper()
	var row repository.TicketReservation
	require.NoError(t, e.resv.FindOne(context.Background(), bson.M{"_id": id}).Decode(&row))
	return row.Status
}

func (e *recoveryEnv) holdExpired(t *testing.T, id, ticketID, user string, qty int) {
	t.Helper()
	past := time.Now().Add(-time.Hour)
	require.NoError(t, e.repo.CreateReservation(context.Background(),
		&repository.TicketReservation{ID: id, TicketID: ticketID, UserID: user, Quantity: qty, ExpiresAt: &past}))
}

type endOp string

const (
	opRelease  endOp = "release"
	opFinalize endOp = "finalize"
	opSweep    endOp = "sweep"
)

func (e *recoveryEnv) do(op endOp, id string) error {
	ctx := context.Background()
	switch op {
	case opFinalize:
		return e.cached.FinalizeReservation(ctx, id, "order-1")
	case opSweep:
		_, err := e.repo.SweepExpiredReservations(ctx)
		return err
	default:
		return e.cached.ReleaseReservation(ctx, id)
	}
}

// want is the settled state of a ticket with quota 10 and one hold of 2.
func (op endOp) want() (reserved, sold, avail int) {
	if op == opFinalize {
		return 0, 2, 8
	}
	return 0, 0, 10
}

// endedAfterFault says whether the row has ended once the call has failed.
func endedAfterFault(step endStep, kind faultKind) bool {
	switch step {
	case stepRecord:
		return false
	case stepTransition:
		return kind == faultLost
	}
	return true
}

func TestReservationEnd_ShouldSettleCountersOnce_WhenAWriteIsLostOrAnswersAnError(t *testing.T) {
	for _, op := range []endOp{opRelease, opFinalize, opSweep} {
		for _, step := range []endStep{stepRecord, stepTransition, stepApply} {
			for _, kind := range []faultKind{faultReject, faultLost} {
				variants := []string{"retry", "reconciler"}
				if op == opSweep {
					variants = []string{"reconciler"}
				}
				for _, variant := range variants {
					name := fmt.Sprintf("%s/%s/%s/%s", op, step, kind, variant)
					t.Run(name, func(t *testing.T) {
						e := newRecoveryEnv(t)
						ctx := context.Background()
						e.seed(t, "tk", 10, 5)
						if op == opSweep {
							e.holdExpired(t, "r1", "tk", "u", 2)
						} else {
							e.hold(t, "r1", "tk", "u", 2)
						}
						wantReserved, wantSold, wantAvail := op.want()

						e.fault(t, step, kind)
						_ = e.do(op, "r1") // may fail or succeed; either way no counter may be too low

						// Uncertain state: units may still be held, but never freed early.
						st := e.state(t, "tk")
						assert.GreaterOrEqual(t, st.Reserved, wantReserved)
						assert.LessOrEqual(t, st.Sold, wantSold)
						if !endedAfterFault(step, kind) {
							assert.Equal(t, repository.ReservationStatusReserved, e.rowStatus(t, "r1"))
						}

						switch variant {
						case "retry":
							require.NoError(t, e.do(op, "r1"), "the same call again")
						default:
							e.ageEnds(t, "tk")
							require.NoError(t, e.rec.Run(ctx))
							if !endedAfterFault(step, kind) && op != opSweep {
								// Nothing was owed: the reservation is still held, and
								// the retry now ends it.
								assert.Equal(t, 2, e.state(t, "tk").Reserved)
								require.NoError(t, e.do(op, "r1"))
							}
						}
						require.NoError(t, e.rec.Run(ctx)) // availability follows the counters

						st = e.state(t, "tk")
						assert.Equal(t, wantReserved, st.Reserved, "reserved")
						assert.Equal(t, wantSold, st.Sold, "sold")
						assert.Equal(t, 0, st.Ends, "no pending end left")
						assert.Equal(t, wantAvail, e.avail(t, "tk"), "Redis availability")

						// A final pass and a repeated call change nothing.
						before := e.state(t, "tk").Raw
						rowBefore := e.rowStatus(t, "r1")
						e.ageEnds(t, "tk")
						require.NoError(t, e.rec.Run(ctx))
						if op != opSweep {
							_ = e.do(op, "r1")
						}
						assert.Equal(t, before["reserved"], e.state(t, "tk").Raw["reserved"])
						assert.Equal(t, before["sold"], e.state(t, "tk").Raw["sold"])
						assert.Equal(t, before["version"], e.state(t, "tk").Raw["version"], "no write on a settled ticket")
						assert.Equal(t, rowBefore, e.rowStatus(t, "r1"))
						assert.Equal(t, wantAvail, e.avail(t, "tk"))
					})
				}
			}
		}
	}
}

// Two calls racing: the counters change once.
func TestReservationEnd_ShouldChangeCountersOnce_WhenCallsRunConcurrently(t *testing.T) {
	for _, op := range []endOp{opRelease, opFinalize} {
		t.Run(string(op), func(t *testing.T) {
			e := newRecoveryEnv(t)
			e.seed(t, "tk", 10, 5)
			e.hold(t, "r1", "tk", "u", 2)
			e.hold(t, "other", "tk", "v", 3)
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = e.do(op, "r1")
				}()
			}
			wg.Wait()
			require.NoError(t, e.do(op, "r1"))
			wantReserved, wantSold, _ := op.want()
			st := e.state(t, "tk")
			assert.Equal(t, wantReserved+3, st.Reserved)
			assert.Equal(t, wantSold, st.Sold)
			assert.Equal(t, 0, st.Ends)
		})
	}
}

// A write that is still on its way when recovery decides is harmless.
func TestReservationEnd_ShouldNotEndTwice_WhenTransitionArrivesAfterRecovery(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)

	g := e.pause(stepTransition)
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
	<-g.hit
	require.Equal(t, 1, e.state(t, "tk").Ends)

	e.ageEnds(t, "tk")
	require.NoError(t, e.rec.Run(ctx)) // fences the attempt and drops its entry
	assert.Equal(t, 0, e.state(t, "tk").Ends)
	close(g.release)
	require.Error(t, <-errCh, "the fenced call must not report success")
	row, _ := e.row(t, "r1")
	assert.Equal(t, int64(1), row.EndEpoch)

	assert.Equal(t, repository.ReservationStatusReserved, e.rowStatus(t, "r1"), "the late write did not end the row")
	assert.Equal(t, 2, e.state(t, "tk").Reserved)
	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
}

func TestReservationEnd_ShouldNotApplyTwice_WhenApplyArrivesAfterRecovery(t *testing.T) {
	for _, op := range []endOp{opRelease, opFinalize} {
		t.Run(string(op), func(t *testing.T) {
			e := newRecoveryEnv(t)
			ctx := context.Background()
			e.seed(t, "tk", 10, 5)
			e.hold(t, "r1", "tk", "u", 2)

			g := e.pause(stepApply)
			errCh := make(chan error, 1)
			go func() { errCh <- e.do(op, "r1") }()
			<-g.hit
			e.ageEnds(t, "tk")
			require.NoError(t, e.rec.Run(ctx)) // applies the counters
			wantReserved, wantSold, _ := op.want()
			require.Equal(t, wantReserved, e.state(t, "tk").Reserved)
			// Another hold lands before the late write.
			e.hold(t, "other", "tk", "v", 3)
			close(g.release)
			require.NoError(t, <-errCh)
			st := e.state(t, "tk")
			assert.Equal(t, 3, st.Reserved, "the late write must not take the other hold's units")
			assert.Equal(t, wantSold, st.Sold)
			assert.Equal(t, 0, st.Ends)
		})
	}
}

// The caller goes away right after the row changed: the counters follow.
func TestReservationEnd_ShouldApplyCounters_WhenCallerContextEndsAfterTransition(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	ctx, cancel := context.WithCancel(context.Background())
	g := e.pause(stepApply)
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
	<-g.hit
	cancel()
	close(g.release)
	t.Logf("interrupted call returned: %v", <-errCh)
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
	assert.Equal(t, 0, e.state(t, "tk").Ends)
}

// Overlapping recovery passes, and one that dies midway.
func TestReservationEnd_ShouldSettleOnce_WhenRecoveryPassesOverlapOrDieMidway(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 20, 20)
	const n = 6
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("r%d", i)
		e.hold(t, id, "tk", "u", 1)
		e.fault(t, stepApply, faultReject)
		require.Error(t, e.cached.ReleaseReservation(ctx, id))
	}
	require.Equal(t, n, e.state(t, "tk").Reserved)
	require.Equal(t, n, e.state(t, "tk").Ends)
	e.ageEnds(t, "tk")

	// A pass whose first settle fails leaves that end for the next pass.
	e.fault(t, stepApply, faultReject)
	_, _, err := e.repo.RecoverPendingEnds(ctx, "", 0, time.Nanosecond)
	require.Error(t, err)
	mid := e.state(t, "tk")
	assert.Equal(t, 1, mid.Reserved, "the failed end is still owed, the others settled")
	assert.Equal(t, 1, mid.Ends)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = e.repo.RecoverPendingEnds(ctx, "", 0, time.Nanosecond)
		}()
	}
	wg.Wait()
	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Reserved)
	assert.Equal(t, 0, st.Ends)
}

// While a release is not settled, units stay unsellable; nothing is oversold.
func TestReservationEnd_ShouldNotOffendQuota_WhileCountersAreOwed(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 3, 3)
	e.hold(t, "r1", "tk", "u", 2)
	e.fault(t, stepApply, faultReject)
	require.Error(t, e.cached.FinalizeReservation(ctx, "r1", "o1"))
	// Truth: 2 sold, 1 free. The ticket shows reserved=2: also 1 free.
	err := e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "x", TicketID: "tk", UserID: "w", Quantity: 2})
	require.ErrorIs(t, err, repository.ErrInsufficientQuota)

	e.hold(t, "r2", "tk", "u", 1)
	e.fault(t, stepApply, faultReject)
	require.Error(t, e.cached.ReleaseReservation(ctx, "r2"))
	// r2 is released in truth but still counted: the unit cannot be sold yet.
	err = e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "y", TicketID: "tk", UserID: "w", Quantity: 1})
	require.ErrorIs(t, err, repository.ErrInsufficientQuota)
	e.ageEnds(t, "tk")
	require.NoError(t, e.rec.Run(ctx))
	require.NoError(t, e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "y2", TicketID: "tk", UserID: "w", Quantity: 1}))
	tk, err := e.repo.FindByID(ctx, "tk")
	require.NoError(t, err)
	assert.Equal(t, 1, tk.Reserved)
	assert.Equal(t, 2, tk.Sold)
}

// A previous version ended the row and updated the counters itself.
func TestReservationEnd_ShouldNotCountTwice_WhenRowWasEndedByPreviousVersion(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	// What the previous version does: row to RELEASED without a token, then the counter.
	_, err := e.resv.UpdateOne(ctx, bson.M{"_id": "r1"}, bson.M{"$set": bson.M{"status": "RELEASED"}})
	require.NoError(t, err)
	_, err = e.tickets.UpdateOne(ctx, bson.M{"_id": "tk"}, bson.M{"$inc": bson.M{"reserved": -2}})
	require.NoError(t, err)

	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	require.ErrorIs(t, e.cached.FinalizeReservation(ctx, "r1", "o"), repository.ErrReservationConflict)
	e.ageEnds(t, "tk")
	require.NoError(t, e.rec.Run(ctx))
	assert.Equal(t, 0, e.state(t, "tk").Reserved, "counted once, by the old replica")

	// An old replica ending the row while a new replica's attempt is between its
	// first and second write: the new attempt gives way.
	e.hold(t, "r2", "tk", "u", 1)
	g := e.pause(stepTransition)
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r2") }()
	<-g.hit
	_, err = e.resv.UpdateOne(ctx, bson.M{"_id": "r2"}, bson.M{"$set": bson.M{"status": "RELEASED"}})
	require.NoError(t, err)
	_, err = e.tickets.UpdateOne(ctx, bson.M{"_id": "tk"}, bson.M{"$inc": bson.M{"reserved": -1}})
	require.NoError(t, err)
	close(g.release)
	require.NoError(t, <-errCh)
	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Reserved)
	assert.Equal(t, 0, st.Ends)
}

// A previous version's lost update stays lost: there is no marker to find it by.
func TestReservationEnd_ShouldLeaveOldStuckCounters_WhenNoMarkerExists(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	_, err := e.resv.UpdateOne(ctx, bson.M{"_id": "r1"}, bson.M{"$set": bson.M{"status": "RELEASED"}})
	require.NoError(t, err)
	e.ageEnds(t, "tk")
	require.NoError(t, e.rec.Run(ctx))
	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	assert.Equal(t, 2, e.state(t, "tk").Reserved, "not repaired, not made worse")
}

// plantOwed writes what a lost counter update leaves: an ended row carrying its
// token and the matching pending end.
func (e *recoveryEnv) plantOwed(t *testing.T, ticketID, resID, token string, qty int) {
	t.Helper()
	ctx := context.Background()
	_, err := e.resv.InsertOne(ctx, bson.M{"_id": resID, "ticketId": ticketID, "userId": "u", "quantity": int32(qty),
		"status": "RELEASED", "endToken": token, "createdAt": time.Now(), "updatedAt": time.Now()})
	require.NoError(t, err)
	_, err = e.tickets.UpdateOne(ctx, bson.M{"_id": ticketID}, bson.M{"$push": bson.M{"pendingEnds": bson.M{
		"_id": token, "reservationId": resID, "quantity": int32(qty), "sold": false, "at": time.Now().Add(-time.Hour)}},
		"$inc": bson.M{"reserved": qty}})
	require.NoError(t, err)
}

// Work per pass is bounded, and tickets later in the order are still reached.
func TestReservationEnd_ShouldBoundPassesAndReachEveryTicket(t *testing.T) {
	// A cycle over M tickets with due entries takes ceil(M/50) passes, also when
	// M is a multiple of 50 (no extra, empty pass).
	for _, tickets := range []int{49, 50, 100, 120} {
		t.Run(fmt.Sprintf("%d_tickets", tickets), func(t *testing.T) {
			e := newRecoveryEnv(t)
			ctx := context.Background()
			for i := 0; i < tickets; i++ {
				id := fmt.Sprintf("tk-%03d", i)
				seedQuotaTicket(t, e.repo, id, "seller", "show", 5, 5)
				e.plantOwed(t, id, "r-"+id, "tok-"+id, 1)
			}
			var after string
			passes := 0
			for {
				next, n, err := e.repo.RecoverPendingEnds(ctx, after, 0, time.Nanosecond)
				require.NoError(t, err)
				assert.LessOrEqual(t, n, 50, "one pass looks at a bounded number of tickets")
				passes++
				after = next
				if next == "" {
					break
				}
				require.Less(t, passes, 10)
			}
			assert.Equal(t, (tickets+49)/50, passes)
			for i := 0; i < tickets; i++ {
				st := e.state(t, fmt.Sprintf("tk-%03d", i))
				require.Equal(t, 0, st.Reserved)
				require.Equal(t, 0, st.Ends)
			}
		})
	}
}

func TestReservationEnd_ShouldReachEntriesBeyondOnePassOfOneTicket(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	// One ticket with more entries than a pass settles: the rest follows.
	seedQuotaTicket(t, e.repo, "big", "seller", "show", 500, 500)
	for i := 0; i < 130; i++ {
		e.plantOwed(t, "big", fmt.Sprintf("rb-%d", i), fmt.Sprintf("tb-%d", i), 1)
	}
	_, n, err := e.repo.RecoverPendingEnds(ctx, "", 0, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 100, n)
	_, n, err = e.repo.RecoverPendingEnds(ctx, "", 0, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 30, n)
	assert.Equal(t, 0, e.state(t, "big").Reserved)
}

// Availability written while an end is unsettled is too low, never too high.
func TestReservationEnd_ShouldWriteLowAvailability_WhileEndsAreUnsettledAndNotYetDue(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	e.fault(t, stepApply, faultReject)
	require.Error(t, e.cached.ReleaseReservation(ctx, "r1"))
	require.NoError(t, e.rec.Run(ctx)) // entry is not old enough yet
	assert.LessOrEqual(t, e.avail(t, "tk"), 10)
	assert.Equal(t, 8, e.avail(t, "tk"), "too few, never too many")
	e.ageEnds(t, "tk")
	require.NoError(t, e.rec.Run(ctx))
	assert.Equal(t, 10, e.avail(t, "tk"))
}

// Without Redis nothing else changes.
func TestReservationEnd_ShouldSettleCounters_WhenRunWithoutRedis(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(sharedRecoveryMongo(t).String()).SetMonitor(e.gate.monitor()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(ctx) })
	repoNoRedis, err := repository.NewMongoTicketRepositoryWithClient(ctx, client, dbName(t.Name()), repository.WithLogger(zap.NewNop()))
	require.NoError(t, err)
	seedQuotaTicket(t, repoNoRedis, "tk", "seller", "show", 10, 5)
	require.NoError(t, repoNoRedis.CreateReservation(ctx, &repository.TicketReservation{ID: "r1", TicketID: "tk", UserID: "u", Quantity: 2}))
	e.fault(t, stepApply, faultLost)
	_ = repoNoRedis.FinalizeReservation(ctx, "r1", "o")
	require.NoError(t, repoNoRedis.FinalizeReservation(ctx, "r1", "o"))
	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Reserved)
	assert.Equal(t, 2, st.Sold)
}

// The time for the counter update starts when it starts, not when the call
// does: a slow transition must not leave the update without time.
func TestReservationEnd_ShouldGiveFollowUpFullTime_WhenEarlierStepsAreSlow(t *testing.T) {
	e := newRecoveryEnv(t, repository.WithFollowUpTimeout(300*time.Millisecond))
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)

	g := e.pause(stepTransition)
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
	<-g.hit
	time.Sleep(600 * time.Millisecond) // longer than the follow-up time
	close(g.release)
	require.NoError(t, <-errCh)
	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Reserved)
	assert.Equal(t, 0, st.Ends)
}
