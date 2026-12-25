package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Index members whose entry is already gone (a release removed it between the
// index read and the entry read, or the buyer's entries were lost) leave the
// index when they are found. A pass must go on reading while full pages of
// members are being read, even if few of them still had an entry; otherwise a
// stranded entry behind them waits for the next pass.

// staleMembers adds n index members that name a buyer with no entries, due
// before everything else.
func (e *recoveryEnv) staleMembers(t *testing.T, ticketID string, n int) {
	t.Helper()
	zs := make([]redis.Z, n)
	for i := range zs {
		zs[i] = redis.Z{Score: float64(i + 1), Member: fmt.Sprintf("5:ghost%s%d", "-tok-", i)}
	}
	require.NoError(t, e.rc.ZAdd(context.Background(), holdIndexKey(ticketID), zs...).Err())
}

// entryWithRow records a due entry for buyer user and its ledger row.
func (e *recoveryEnv) entryWithRow(t *testing.T, ticketID, user string, i int, status repository.ReservationStatus) cache.Hold {
	t.Helper()
	ctx := context.Background()
	h := cache.Hold{Token: fmt.Sprintf("tok-%s-%d", user, i), TicketID: ticketID, UserID: user,
		ReservationID: fmt.Sprintf("res-%s-%d", user, i), Quantity: 1}
	require.NoError(t, e.quota.Reserve(ctx, h, 5, time.Now().Add(-time.Second)))
	_, err := e.resv.InsertOne(ctx, bson.M{"_id": h.ReservationID, "ticketId": ticketID, "userId": user, "quantity": int32(1),
		"status": status, "holdToken": h.Token, "createdAt": time.Now(), "updatedAt": time.Now()})
	require.NoError(t, err)
	return h
}

// 201 buyers, only the last one's release lost; one index member ahead of them
// is stale (its entry was removed after the index was read). The stale member
// shrinks the first page from 200 valid entries to 199, yet the pass has to
// reach the stranded entry in the same pass.
func TestBuyerHolds_ShouldReachStrandedEntry_WhenFirstPageHasStaleMember(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 1000, 5)
	e.staleMembers(t, "tk", 1)
	for i := 0; i < 200; i++ {
		e.entryWithRow(t, "tk", fmt.Sprintf("b%03d", i), 0, repository.ReservationStatusReserved)
	}
	e.entryWithRow(t, "tk", "b200", 0, repository.ReservationStatusReleased) // the lost release

	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "b200"), "the stranded entry is removed in this pass")
	assert.Equal(t, 1, e.buyerCount(t, "tk", "b000"), "live entries stay")
	assert.Equal(t, 200, e.entries(t, "tk"))
}

// Several whole pages of stale members ahead of a stranded entry.
func TestBuyerHolds_ShouldReachStrandedEntry_WhenWholePagesAreStale(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 1000, 5)
	e.staleMembers(t, "tk", 450)
	e.entryWithRow(t, "tk", "u", 0, repository.ReservationStatusReleased)
	require.Equal(t, 1, e.buyerCount(t, "tk", "u"))

	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))
	n, err := e.rc.ZCard(context.Background(), holdIndexKey("tk")).Result()
	require.NoError(t, err)
	assert.Zero(t, n, "stale members are dropped as they are found")
}

// Stale members count against the ticket's allowance of 1,000 reads, so a pass
// cannot be kept busy without bound; the entry behind them is reached by the
// next pass.
func TestBuyerHolds_ShouldBoundStaleMembersPerPass_AndFinishNextPass(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 1000, 5)
	e.staleMembers(t, "tk", 1500)
	e.entryWithRow(t, "tk", "u", 0, repository.ReservationStatusReleased)

	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 1, e.buyerCount(t, "tk", "u"), "1,000 reads were used up by stale members")
	n, err := e.rc.ZCard(context.Background(), holdIndexKey("tk")).Result()
	require.NoError(t, err)
	assert.EqualValues(t, 501, n)

	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))
}
