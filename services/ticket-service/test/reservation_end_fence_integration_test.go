package integration_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// These tests cover the fence that stops a rejected attempt from ending a
// reservation: its size, its race with the attempt it rejects, and replicas of
// the previous version, which keep a list of rejected tokens instead.

// endFenceFieldSize is what the fence adds to a row: one 64-bit endEpoch.
const endFenceFieldSize = 1 + len("endEpoch") + 1 + 8

func (e *recoveryEnv) row(t *testing.T, id string) (repository.TicketReservation, int) {
	t.Helper()
	raw, err := e.resv.FindOne(context.Background(), bson.M{"_id": id}).Raw()
	require.NoError(t, err)
	var row repository.TicketReservation
	require.NoError(t, bson.Unmarshal(raw, &row))
	return row, len(raw)
}

// oldReplicaRejects is what the previous version's recovery does to a pending end.
func (e *recoveryEnv) oldReplicaRejects(t *testing.T, ticketID, resID, token string) {
	t.Helper()
	ctx := context.Background()
	_, err := e.resv.UpdateOne(ctx, bson.M{"_id": resID, "status": "RESERVED"},
		bson.M{"$addToSet": bson.M{"endAborted": token}})
	require.NoError(t, err)
	_, err = e.tickets.UpdateOne(ctx, bson.M{"_id": ticketID}, bson.M{"$pull": bson.M{"pendingEnds": bson.M{"_id": token}}})
	require.NoError(t, err)
}

func (e *recoveryEnv) pendingToken(t *testing.T, ticketID string) string {
	t.Helper()
	var d struct {
		PendingEnds []struct {
			ID string `bson:"_id"`
		} `bson:"pendingEnds"`
	}
	require.NoError(t, e.tickets.FindOne(context.Background(), bson.M{"_id": ticketID}).Decode(&d))
	require.Len(t, d.PendingEnds, 1)
	return d.PendingEnds[0].ID
}

func TestReservationEndFence_ShouldKeepRowSize_WhenManyAttemptsAreRejected(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	_, before := e.row(t, "r1")

	for i := 0; i < 100; i++ {
		e.fault(t, stepTransition, faultReject)
		require.Error(t, e.cached.ReleaseReservation(context.Background(), "r1"))
	}

	row, after := e.row(t, "r1")
	t.Logf("row size: %d bytes before, %d after 100 rejected attempts", before, after)
	assert.Equal(t, before+endFenceFieldSize, after)
	assert.Equal(t, int64(100), row.EndEpoch, "each attempt was rejected")
	assert.Empty(t, row.EndAborted)
	assert.Equal(t, 2, e.state(t, "tk").Reserved)

	require.NoError(t, e.cached.ReleaseReservation(context.Background(), "r1"))
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
	assert.Equal(t, 0, e.state(t, "tk").Ends)
}

// The rejection is decided while the row is RESERVED, but the writer ends the
// row before the rejection is written: the rejection must give way.
func TestReservationEndFence_ShouldApplyOnce_WhenWriterWinsTheRace(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	e.hold(t, "other", "tk", "v", 3)

	writer := e.pause(stepTransition)
	releaseWriter := writer.release
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
	<-writer.hit
	e.ageEnds(t, "tk")

	rejection := e.gate.arm(cmdHas("update", "ticket_reservations", "endEpoch"))
	releaseRejection, rejectionHit := rejection.release, rejection.hit
	recovered := make(chan error, 1)
	go func() {
		_, _, err := e.repo.RecoverPendingEnds(ctx, "", 0, time.Nanosecond)
		recovered <- err
	}()
	<-rejectionHit

	close(releaseWriter)
	require.NoError(t, <-errCh)
	close(releaseRejection)
	require.NoError(t, <-recovered)

	row, _ := e.row(t, "r1")
	assert.Equal(t, repository.ReservationStatusReleased, row.Status)
	assert.Zero(t, row.EndEpoch)
	st := e.state(t, "tk")
	assert.Equal(t, 3, st.Reserved)
	assert.Equal(t, 0, st.Ends)
}

// Writers and recovery passes with no imposed order: whichever wins, the
// counters agree with the row and a retry finishes the job. A run may see no
// rejection at all; each order is covered for certain by the paused tests (a
// rejected writer by ShouldRejectBothAttempts below and by
// ShouldNotEndTwice_WhenTransitionArrivesAfterRecovery).
func TestReservationEndFence_ShouldKeepCountersTrue_WhenRejectionsRaceWriters(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	const n = 100
	e.seed(t, "tk", n, n)

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_, _, _ = e.repo.RecoverPendingEnds(ctx, "", 0, time.Nanosecond)
			}
		}
	}()

	rejected := 0
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("r%d", i)
		e.hold(t, id, "tk", "u", 1)
		err := e.cached.ReleaseReservation(ctx, id)
		row, _ := e.row(t, id)
		if err != nil {
			rejected++
			require.Equal(t, repository.ReservationStatusReserved, row.Status, "a rejected writer did not end the row")
			require.Equal(t, 1, e.state(t, "tk").Reserved, "a rejected writer changed no counter")
			// The pass running beside the test may reject the retries too.
			require.Eventually(t, func() bool { return e.cached.ReleaseReservation(ctx, id) == nil },
				10*time.Second, time.Millisecond)
		}
		require.Eventually(t, func() bool { return e.state(t, "tk").Reserved == 0 }, 10*time.Second, time.Millisecond)
		require.Empty(t, row.EndAborted)
	}
	close(stop)
	<-stopped
	t.Logf("%d of %d writers were rejected", rejected, n)
	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Reserved)
	assert.Equal(t, 0, st.Sold)
	assert.Equal(t, 0, st.Ends)
}

// A push that fails needs no fence, so it does not fail an attempt beside it.
func TestReservationEndFence_ShouldNotRejectOthers_WhenAPushFails(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)

	g := e.pause(stepTransition)
	release := g.release
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
	<-g.hit
	e.fault(t, stepRecord, faultLost)
	require.Error(t, e.cached.ReleaseReservation(ctx, "r1"))
	close(release)
	require.NoError(t, <-errCh)
	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Reserved)
	assert.Equal(t, 0, st.Ends)
}

// New writer, previous version's recovery.
func TestReservationEndFence_ShouldStopWriter_WhenPreviousVersionRejectsIt(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)

	g := e.pause(stepTransition)
	errCh := make(chan error, 1)
	go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
	<-g.hit
	e.oldReplicaRejects(t, "tk", "r1", e.pendingToken(t, "tk"))
	close(g.release)
	require.Error(t, <-errCh)
	assert.Equal(t, repository.ReservationStatusReserved, e.rowStatus(t, "r1"))
	assert.Equal(t, 2, e.state(t, "tk").Reserved)

	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
}

// Previous version's writer, new recovery: its entry has no epoch and its
// transition only knows the token list.
func TestReservationEndFence_ShouldStopPreviousVersionWriter_WhenRecoveryRejectsIt(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)
	_, err := e.tickets.UpdateOne(ctx, bson.M{"_id": "tk"}, bson.M{"$push": bson.M{"pendingEnds": bson.M{
		"_id": "old-token", "reservationId": "r1", "quantity": int32(2), "sold": false, "at": time.Now().Add(-time.Hour)}}})
	require.NoError(t, err)

	require.NoError(t, e.rec.Run(ctx))
	assert.Equal(t, 0, e.state(t, "tk").Ends)

	late, err := e.resv.UpdateOne(ctx,
		bson.M{"_id": "r1", "status": "RESERVED", "endAborted": bson.M{"$ne": "old-token"}},
		bson.M{"$set": bson.M{"status": "RELEASED", "endToken": "old-token"}})
	require.NoError(t, err)
	assert.Zero(t, late.MatchedCount, "the late write cannot end the row")
	assert.Equal(t, 2, e.state(t, "tk").Reserved)

	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
}

// A row that already collected a long token list keeps working, stops growing,
// and loses the list when it ends.
func TestReservationEndFence_ShouldWork_WhenRowAlreadyHoldsRejectedTokens(t *testing.T) {
	for _, op := range []endOp{opRelease, opFinalize} {
		t.Run(string(op), func(t *testing.T) {
			e := newRecoveryEnv(t)
			ctx := context.Background()
			e.seed(t, "tk", 10, 5)
			e.hold(t, "r1", "tk", "u", 2)
			tokens := make([]string, 100)
			for i := range tokens {
				tokens[i] = fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
			}
			_, err := e.resv.UpdateOne(ctx, bson.M{"_id": "r1"}, bson.M{"$set": bson.M{"endAborted": tokens}})
			require.NoError(t, err)
			_, before := e.row(t, "r1")

			for i := 0; i < 10; i++ {
				e.fault(t, stepTransition, faultReject)
				require.Error(t, e.do(op, "r1"))
			}
			row, after := e.row(t, "r1")
			assert.Equal(t, before+endFenceFieldSize, after)
			assert.Len(t, row.EndAborted, 100)

			require.NoError(t, e.do(op, "r1"))
			row, after = e.row(t, "r1")
			t.Logf("row size: %d bytes with the list, %d after it ended", before, after)
			assert.Empty(t, row.EndAborted)
			assert.Less(t, after, 500)
			wantReserved, wantSold, _ := op.want()
			assert.Equal(t, wantReserved, e.state(t, "tk").Reserved)
			assert.Equal(t, wantSold, e.state(t, "tk").Sold)
		})
	}
}

// Two attempts read the same epoch and recovery rejects only the first one's
// entry: the second is rejected with it, changes nothing and can be retried.
func TestReservationEndFence_ShouldRejectBothAttempts_WhenOneOfTheSameEpochIsRejected(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "u", 2)

	// startPaused runs a release up to its transition and leaves it there.
	startPaused := func() (chan struct{}, chan error) {
		g := e.pause(stepTransition)
		release, hit := g.release, g.hit
		errCh := make(chan error, 1)
		go func() { errCh <- e.cached.ReleaseReservation(ctx, "r1") }()
		<-hit
		return release, errCh
	}
	releaseFirst, firstErr := startPaused()
	firstToken := e.pendingToken(t, "tk")
	releaseSecond, secondErr := startPaused()
	require.Equal(t, 2, e.state(t, "tk").Ends)

	// Only the first entry is old enough for recovery.
	_, err := e.tickets.UpdateOne(ctx, bson.M{"_id": "tk", "pendingEnds._id": firstToken},
		bson.M{"$set": bson.M{"pendingEnds.$.at": time.Now().Add(-time.Hour)}})
	require.NoError(t, err)
	_, resolved, err := e.repo.RecoverPendingEnds(ctx, "", 0, time.Minute)
	require.NoError(t, err)
	require.Equal(t, 1, resolved)
	require.Equal(t, 1, e.state(t, "tk").Ends, "the second entry was not looked at")
	before := e.state(t, "tk").Raw

	// The second goes first, so nothing but the fence can stop it.
	close(releaseSecond)
	require.ErrorContains(t, <-secondErr, "fenced, retry")
	row, _ := e.row(t, "r1")
	assert.Equal(t, repository.ReservationStatusReserved, row.Status)
	assert.Equal(t, int64(1), row.EndEpoch)
	close(releaseFirst)
	require.ErrorContains(t, <-firstErr, "fenced, retry")

	st := e.state(t, "tk")
	assert.Equal(t, 0, st.Ends)
	assert.Equal(t, before["reserved"], st.Raw["reserved"])
	assert.Equal(t, before["sold"], st.Raw["sold"])
	assert.Equal(t, before["version"], st.Raw["version"])
	assert.Equal(t, 8, e.avail(t, "tk"))

	require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
	assert.Equal(t, 0, e.state(t, "tk").Reserved)
	assert.Equal(t, 10, e.avail(t, "tk"))
}

// failPushKeepingEntry makes the next push of a pending end fail with nothing
// applied, and returns a function that applies it afterwards, as a write still
// on its way to the server would.
func (e *recoveryEnv) failPushKeepingEntry(t *testing.T, ticketID string) (land func()) {
	t.Helper()
	e.fault(t, stepRecord, faultReject)
	var sent []byte
	e.gate.mu.Lock()
	match := e.gate.match
	e.gate.match = func(name string, cmd []byte) bool {
		if !match(name, cmd) {
			return false
		}
		sent = bytes.Clone(cmd)
		return true
	}
	e.gate.mu.Unlock()

	return func() {
		t.Helper()
		var cmd struct {
			Updates []struct {
				U struct {
					Push struct {
						Entry bson.M `bson:"pendingEnds"`
					} `bson:"$push"`
				} `bson:"u"`
			} `bson:"updates"`
		}
		require.NoError(t, bson.Unmarshal(sent, &cmd))
		require.Len(t, cmd.Updates, 1)
		entry := cmd.Updates[0].U.Push.Entry
		require.Contains(t, entry, "epoch")
		entry["at"] = time.Now().Add(-time.Hour)
		_, err := e.tickets.UpdateOne(context.Background(), bson.M{"_id": ticketID},
			bson.M{"$push": bson.M{"pendingEnds": entry}})
		require.NoError(t, err)
	}
}

// A push that failed can still reach the server after its entry was dropped;
// recovery settles it and the counters never move for it.
func TestReservationEndFence_ShouldSettleEntry_WhenFailedPushLandsAfterCleanUp(t *testing.T) {
	for _, tc := range []struct {
		name      string
		endBefore bool // another call ends the row before the push lands
		wantEpoch int64
	}{
		{name: "row still reserved", wantEpoch: 1},
		{name: "row already ended", endBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			ctx := context.Background()
			e.seed(t, "tk", 10, 5)
			e.hold(t, "r1", "tk", "u", 2)
			e.hold(t, "other", "tk", "v", 3)

			land := e.failPushKeepingEntry(t, "tk")
			require.Error(t, e.cached.ReleaseReservation(ctx, "r1"))
			require.Equal(t, 0, e.state(t, "tk").Ends)
			row, _ := e.row(t, "r1")
			require.Zero(t, row.EndEpoch, "a failed push fences nothing")
			if tc.endBefore {
				require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
			}
			land()
			require.Equal(t, 1, e.state(t, "tk").Ends)
			before := e.state(t, "tk").Raw

			require.NoError(t, e.rec.Run(ctx))
			st := e.state(t, "tk")
			assert.Equal(t, 0, st.Ends)
			assert.Equal(t, before["reserved"], st.Raw["reserved"])
			assert.Equal(t, before["sold"], st.Raw["sold"])
			assert.Equal(t, before["version"], st.Raw["version"])
			row, _ = e.row(t, "r1")
			assert.Equal(t, tc.wantEpoch, row.EndEpoch)

			require.NoError(t, e.cached.ReleaseReservation(ctx, "r1"))
			require.NoError(t, e.rec.Run(ctx))
			assert.Equal(t, 3, e.state(t, "tk").Reserved, "r1 released exactly once")
			assert.Equal(t, 7, e.avail(t, "tk"))
		})
	}
}
