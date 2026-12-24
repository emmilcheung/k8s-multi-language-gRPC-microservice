package integration_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A buyer's count is the sum of their own Redis entries; there is no separately
// stored sum. These tests lose one Redis key at a time and show the count can
// only forget holds (never disagree with them), a buyer is never refused for
// good, and the reconcile passes bring availability back.

func (e *recoveryEnv) loseKey(t *testing.T, key string) {
	t.Helper()
	n, err := e.rc.Del(context.Background(), key).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "the key being lost must exist: %s", key)
}

// Losing only the buyer's entries, then releasing: the count is gone with the
// entries and the buyer can reserve again once availability is rebuilt.
func TestBuyerHolds_ShouldNotRefuseBuyer_WhenBuyerEntriesAreLostThenReleased(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 2)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))
	e.loseKey(t, buyerHoldsKey("tk", "u"))
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "r1"))
	for i := 0; i < 3; i++ {
		e.pass(t, "tk")
	}
	e.requireState(t, 0, 0, 10, 0)
	assert.Zero(t, e.entries(t, "tk"))
	require.NoError(t, e.reserve(t, rq("tk", "r2", "u", 2)), "the buyer must not stay over the limit")
	e.requireState(t, 2, 0, 8, 2)
}

// Losing the buyer's entries while a second create is paused at its ledger
// insert: the older reservation's later release must not lower the count for
// the newer one. The count may be lower than what the buyer holds, never higher.
func TestBuyerHolds_ShouldNotLowerOtherHold_WhenBuyerEntriesAreLostMidCreate(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "old", "u", 1)))
	e.loseKey(t, buyerHoldsKey("tk", "u"))

	srv := e.server()
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "new"))
	errCh := make(chan error, 1)
	go func() {
		_, err := srv.ReserveQuota(context.Background(), rq("tk", "new", "u", 1))
		errCh <- err
	}()
	<-g.hit
	assert.Equal(t, 1, e.buyerCount(t, "tk", "u"), "only the newer attempt is counted")

	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "old"))
	assert.Equal(t, 1, e.buyerCount(t, "tk", "u"), "releasing the older hold must not lower the newer one")

	close(g.release)
	require.NoError(t, <-errCh)
	e.pass(t, "tk")
	e.requireState(t, 1, 0, 9, 1)
	e.requireQuiet(t, "tk", "u")
}

// The same loss, but the buyer's entries disappear after the second create's
// own entry was written: both holds are forgotten. The count is lower than the
// real holdings (the buyer can reserve more for a while); it is not wrong the
// other way, and releases then change nothing.
func TestBuyerHolds_ShouldForgetBothHolds_WhenBuyerEntriesAreLostWhileCreatePaused(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "old", "u", 1)))

	srv := e.server()
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "new"))
	errCh := make(chan error, 1)
	go func() {
		_, err := srv.ReserveQuota(context.Background(), rq("tk", "new", "u", 1))
		errCh <- err
	}()
	<-g.hit
	e.loseKey(t, buyerHoldsKey("tk", "u"))
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "old"))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))

	close(g.release)
	require.NoError(t, <-errCh)
	e.pass(t, "tk")
	e.requireState(t, 1, 0, 9, 0)
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "new"))
	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)
}

// One key at a time is lost with a live hold, a stranded hold (release lost) and
// a create in progress. Whatever the combination, a few normal operations and
// passes leave the count at no more than the buyer really holds, availability
// equal to MongoDB, and the buyer able to reserve again once everything ends.
func TestBuyerHolds_ShouldConverge_WhenOneRedisKeyIsLost(t *testing.T) {
	keys := []struct {
		name  string
		keyOf func(ticket string) string
	}{
		{"availability", availableKey},
		{"buyer entries", func(tk string) string { return buyerHoldsKey(tk, "u") }},
		{"index", holdIndexKey},
	}

	for _, state := range []string{"live", "stranded", "creating"} {
		for _, k := range keys {
			t.Run(fmt.Sprintf("%s hold, lost %s", state, k.name), func(t *testing.T) {
				e := newRecoveryEnv(t)
				e.seed(t, "tk", 10, 3)
				var createErr chan error
				var gateRelease func()
				switch state {
				case "live":
					require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))
				case "stranded":
					require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))
					e.quotaHook.lose("release")
					require.NoError(t, e.repo.ReleaseReservation(context.Background(), "r1"))
					e.quotaHook.lose()
				case "creating":
					srv := e.server()
					g := e.gate.arm(cmdHas("insert", "ticket_reservations", "r1"))
					createErr = make(chan error, 1)
					gateRelease = func() { close(g.release) }
					go func() {
						_, err := srv.ReserveQuota(context.Background(), rq("tk", "r1", "u", 2))
						createErr <- err
					}()
					<-g.hit
				}
				e.loseKey(t, k.keyOf("tk"))

				// The buyer tries again (this may be refused; a refused attempt
				// still puts back the index members of their entries).
				_ = e.reserve(t, rq("tk", "r2", "u", 3))
				for i := 0; i < 2; i++ {
					e.pass(t, "tk")
				}
				if createErr != nil {
					gateRelease()
					require.Error(t, <-createErr, "recovery fenced the create, so it fails") // and its clean-up must not break the count
				}
				for i := 0; i < 2; i++ {
					e.pass(t, "tk")
				}

				// Redis agrees with MongoDB and the count never exceeds real holdings.
				reserved := e.reserved(t, "tk")
				assert.Equal(t, 10-reserved, e.avail(t, "tk"), "availability must match MongoDB")
				assert.LessOrEqual(t, e.buyerCount(t, "tk", "u"), reserved, "the count may forget holds but never invent them")
				e.requireQuiet(t, "tk", "u")

				// When everything ends the buyer holds nothing and is not refused.
				for _, id := range []string{"r1", "r2"} {
					_ = e.repo.ReleaseReservation(context.Background(), id)
				}
				e.pass(t, "tk")
				e.pass(t, "tk")
				e.requireState(t, 0, 0, 10, 0)
				require.NoError(t, e.reserve(t, rq("tk", "r3", "u", 3)))
				e.requireState(t, 3, 0, 7, 3)
			})
		}
	}
}
