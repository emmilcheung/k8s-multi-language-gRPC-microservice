package cache_test

import (
	"context"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quotaFactory returns a fresh, empty RedisQuotaManager for one test.
type quotaFactory func(t *testing.T) (*cache.RedisQuotaManager, *redis.Client)

func hold(ticket, user, token string, qty int) cache.Hold {
	return cache.Hold{Token: token, TicketID: ticket, UserID: user, ReservationID: "res-" + token, Quantity: qty}
}

var soon = func() time.Time { return time.Now().Add(time.Minute) }

// runQuotaSuite is shared by the miniredis unit run and the real-Redis run.
func runQuotaSuite(t *testing.T, newQM quotaFactory) {
	ctx := context.Background()

	t.Run("Seed sets and is idempotent unless forced", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 5, false))
		require.NoError(t, qm.Seed(ctx, "t", 99, false))
		a, err := qm.Available(ctx, "t")
		require.NoError(t, err)
		assert.Equal(t, 5, a)
		require.NoError(t, qm.Seed(ctx, "t", 20, true))
		a, _ = qm.Available(ctx, "t")
		assert.Equal(t, 20, a)
	})

	t.Run("Available is ErrKeyNotInitialised when absent", func(t *testing.T) {
		qm, _ := newQM(t)
		v, err := qm.Available(ctx, "none")
		assert.ErrorIs(t, err, cache.ErrKeyNotInitialised)
		assert.Equal(t, -1, v)
	})

	t.Run("Reserve debits and counts the buyer", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k1", 3), 5, soon()))
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 7, a)
		n, err := qm.BuyerHeld(ctx, "t", "u")
		require.NoError(t, err)
		assert.Equal(t, 3, n)
	})

	t.Run("Reserve rejects insufficient inventory without side effects", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 2, false))
		err := qm.Reserve(ctx, hold("t", "u", "k1", 3), 10, soon())
		assert.ErrorIs(t, err, cache.ErrQuotaInsufficient)
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 2, a)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 0, n)
	})

	t.Run("Reserve rejects the buyer cap", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 100, false))
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k1", 2), 2, soon()))
		err := qm.Reserve(ctx, hold("t", "u", "k2", 1), 2, soon())
		assert.ErrorIs(t, err, cache.ErrUserLimitExceeded)
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 98, a)
	})

	t.Run("Reserve with a missing availability key records nothing", func(t *testing.T) {
		qm, _ := newQM(t)
		err := qm.Reserve(ctx, hold("t", "u", "k1", 1), 5, soon())
		assert.ErrorIs(t, err, cache.ErrKeyNotInitialised)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 0, n)
	})

	t.Run("Reserve with a token already present does not debit again", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		h := hold("t", "u", "k1", 3)
		require.NoError(t, qm.Reserve(ctx, h, 5, soon()))
		require.NoError(t, qm.Reserve(ctx, h, 5, soon()))
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 7, a)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 3, n)
	})

	t.Run("Release returns units once and clears the entry", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 5, false))
		h := hold("t", "u", "k1", 2)
		require.NoError(t, qm.Reserve(ctx, h, 5, soon()))
		ok, err := qm.Release(ctx, h)
		require.NoError(t, err)
		assert.True(t, ok)
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 5, a)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 0, n)
	})

	t.Run("Release twice or late is a no-op and cannot lower another hold", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		a1, a2 := hold("t", "u", "k1", 2), hold("t", "u", "k2", 3)
		require.NoError(t, qm.Reserve(ctx, a1, 9, soon()))
		require.NoError(t, qm.Reserve(ctx, a2, 9, soon()))
		for i := 0; i < 3; i++ {
			_, err := qm.Release(ctx, a1)
			require.NoError(t, err)
		}
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 7, a)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 3, n, "the other attempt's units must stay counted")
	})

	t.Run("Release of an unknown token changes nothing", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		ok, err := qm.Release(ctx, hold("t", "u", "ghost", 1))
		require.NoError(t, err)
		assert.False(t, ok)
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 10, a)
	})

	t.Run("Release by another user's identity does nothing", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		h := hold("t", "u", "k1", 2)
		require.NoError(t, qm.Reserve(ctx, h, 5, soon()))
		other := h
		other.UserID = "someone-else"
		ok, err := qm.Release(ctx, other)
		require.NoError(t, err)
		assert.False(t, ok)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 2, n)
	})

	t.Run("Release credits nothing when the availability key is gone", func(t *testing.T) {
		qm, rc := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 5, false))
		h := hold("t", "u", "k1", 2)
		require.NoError(t, qm.Reserve(ctx, h, 5, soon()))
		require.NoError(t, rc.Del(ctx, "ticket-service:{t}:available").Err())
		ok, err := qm.Release(ctx, h)
		require.NoError(t, err)
		assert.True(t, ok)
		_, err = qm.Available(ctx, "t")
		assert.ErrorIs(t, err, cache.ErrKeyNotInitialised)
	})

	t.Run("Finalize clears the entry and keeps availability", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 5, false))
		h := hold("t", "u", "k1", 2)
		require.NoError(t, qm.Reserve(ctx, h, 5, soon()))
		ok, err := qm.Finalize(ctx, h)
		require.NoError(t, err)
		assert.True(t, ok)
		ok, err = qm.Finalize(ctx, h)
		require.NoError(t, err)
		assert.False(t, ok)
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 3, a)
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 0, n)
	})

	t.Run("Empty token is a no-op", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 5, false))
		ok, err := qm.Release(ctx, hold("t", "u", "", 2))
		require.NoError(t, err)
		assert.False(t, ok)
		ok, err = qm.Finalize(ctx, hold("t", "u", "", 2))
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("Ids with key separators never collide", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "a:b", 10, false))
		require.NoError(t, qm.Seed(ctx, "a", 10, false))
		require.NoError(t, qm.Reserve(ctx, hold("a:b", "u:{x}", "k1", 2), 5, soon()))
		require.NoError(t, qm.Reserve(ctx, hold("a", "b:u:{x}", "k2", 3), 5, soon()))
		n1, _ := qm.BuyerHeld(ctx, "a:b", "u:{x}")
		n2, _ := qm.BuyerHeld(ctx, "a", "b:u:{x}")
		assert.Equal(t, 2, n1)
		assert.Equal(t, 3, n2)
		_, err := qm.Release(ctx, hold("a:b", "u:{x}", "k1", 2))
		require.NoError(t, err)
		n2, _ = qm.BuyerHeld(ctx, "a", "b:u:{x}")
		assert.Equal(t, 3, n2)
	})

	t.Run("DueHolds lists only due entries and DeferHold moves them", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		now := time.Now()
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "due", 1), 9, now.Add(-time.Second)))
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "later", 1), 9, now.Add(time.Hour)))
		got, _, err := qm.DueHolds(ctx, "t", now, 10)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "due", got[0].Token)
		assert.Equal(t, "res-due", got[0].ReservationID)
		assert.Equal(t, "u", got[0].UserID)
		assert.Equal(t, 1, got[0].Quantity)

		require.NoError(t, qm.DeferHold(ctx, got[0], now.Add(time.Hour)))
		got, _, err = qm.DueHolds(ctx, "t", now, 10)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("DeferHold never adds an entry that was removed", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		h := hold("t", "u", "k1", 1)
		require.NoError(t, qm.Reserve(ctx, h, 9, time.Now().Add(-time.Second)))
		_, err := qm.Finalize(ctx, h)
		require.NoError(t, err)
		require.NoError(t, qm.DeferHold(ctx, h, time.Now().Add(-time.Hour)))
		got, _, err := qm.DueHolds(ctx, "t", time.Now(), 10)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("DueHolds honours the limit, oldest first", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 100, false))
		base := time.Now().Add(-time.Hour)
		for i := 0; i < 5; i++ {
			tok := string(rune('a' + i))
			require.NoError(t, qm.Reserve(ctx, hold("t", "u", tok, 1), 50, base.Add(time.Duration(i)*time.Second)))
		}
		got, _, err := qm.DueHolds(ctx, "t", time.Now(), 2)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "a", got[0].Token)
		assert.Equal(t, "b", got[1].Token)
	})

	t.Run("Losing the buyer's entries forgets those holds and lowers no other count", func(t *testing.T) {
		qm, rc := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		a1, a2 := hold("t", "u", "k1", 2), hold("t", "u", "k2", 1)
		require.NoError(t, qm.Reserve(ctx, a1, 9, soon()))
		require.NoError(t, rc.Del(ctx, "ticket-service:{t}:buyer-holds:u").Err())
		require.NoError(t, qm.Reserve(ctx, a2, 9, soon()))
		ok, err := qm.Release(ctx, a1)
		require.NoError(t, err)
		assert.False(t, ok, "the forgotten hold has nothing left to remove")
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 1, n, "removing a forgotten hold must not lower the newer one")
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 7, a, "no credit for an entry that was not removed")
	})

	t.Run("A lost availability key does not touch the buyer's entries", func(t *testing.T) {
		qm, rc := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k1", 2), 9, soon()))
		require.NoError(t, rc.Del(ctx, "ticket-service:{t}:available").Err())
		n, _ := qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 2, n)
		assert.ErrorIs(t, qm.Reserve(ctx, hold("t", "u", "k2", 1), 9, soon()), cache.ErrKeyNotInitialised)
		n, _ = qm.BuyerHeld(ctx, "t", "u")
		assert.Equal(t, 2, n)
	})

	t.Run("A refused attempt puts back a missing index member", func(t *testing.T) {
		for name, tryHold := range map[string]cache.Hold{
			"over the buyer limit": hold("t", "u", "k2", 2),
			"not enough inventory": hold("t", "u", "k3", 50),
		} {
			t.Run(name, func(t *testing.T) {
				qm, rc := newQM(t)
				require.NoError(t, qm.Seed(ctx, "t", 10, false))
				require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k1", 2), 3, time.Now().Add(-time.Second)))
				require.NoError(t, rc.Del(ctx, "ticket-service:{t}:hold-index").Err())
				got, _, err := qm.DueHolds(ctx, "t", time.Now().Add(time.Hour), 10)
				require.NoError(t, err)
				require.Empty(t, got, "an entry without an index member is not found")

				require.Error(t, qm.Reserve(ctx, tryHold, 3, time.Now().Add(-time.Second)))
				got, _, err = qm.DueHolds(ctx, "t", time.Now(), 10)
				require.NoError(t, err)
				require.Len(t, got, 1, "only the buyer's existing entry, not the refused attempt")
				assert.Equal(t, "k1", got[0].Token)
				assert.Equal(t, "res-k1", got[0].ReservationID)
				assert.Equal(t, 2, got[0].Quantity)
			})
		}
	})

	t.Run("Restoring an index member keeps the one that is still there", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		now := time.Now()
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k1", 1), 9, now.Add(time.Hour)))
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k2", 1), 9, now.Add(-time.Second)))
		got, _, err := qm.DueHolds(ctx, "t", now, 10)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "k2", got[0].Token, "k1 keeps its later due time")
	})

	t.Run("An index member without an entry is dropped when found", func(t *testing.T) {
		qm, rc := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		require.NoError(t, qm.Reserve(ctx, hold("t", "u", "k1", 1), 9, time.Now().Add(-time.Second)))
		require.NoError(t, rc.Del(ctx, "ticket-service:{t}:buyer-holds:u").Err())
		got, _, err := qm.DueHolds(ctx, "t", time.Now(), 10)
		require.NoError(t, err)
		assert.Empty(t, got)
		n, err := rc.ZCard(ctx, "ticket-service:{t}:hold-index").Result()
		require.NoError(t, err)
		assert.Zero(t, n)
	})

	t.Run("Users whose ids look alike keep separate counts and index members", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		past := time.Now().Add(-time.Second)
		require.NoError(t, qm.Reserve(ctx, hold("t", "a", "1:bk", 1), 5, past))
		require.NoError(t, qm.Reserve(ctx, hold("t", "a1:b", "k", 2), 5, past))
		got, _, err := qm.DueHolds(ctx, "t", time.Now(), 10)
		require.NoError(t, err)
		require.Len(t, got, 2)
		byTok := map[string]cache.Hold{}
		for _, h := range got {
			byTok[h.Token] = h
		}
		assert.Equal(t, "a", byTok["1:bk"].UserID)
		assert.Equal(t, "a1:b", byTok["k"].UserID)
		assert.Equal(t, 2, byTok["k"].Quantity)
	})

	t.Run("DueHolds reports the members it read, including ones whose entry is gone", func(t *testing.T) {
		qm, rc := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 10, false))
		past := time.Now().Add(-time.Second)
		require.NoError(t, qm.Reserve(ctx, hold("t", "a", "k1", 1), 5, past))
		require.NoError(t, qm.Reserve(ctx, hold("t", "b", "k2", 1), 5, past))
		require.NoError(t, qm.Reserve(ctx, hold("t", "c", "k3", 1), 5, past))
		require.NoError(t, rc.Del(ctx, "ticket-service:{t}:buyer-holds:a").Err())
		got, read, err := qm.DueHolds(ctx, "t", time.Now(), 3)
		require.NoError(t, err)
		assert.Len(t, got, 2)
		assert.Equal(t, 3, read, "a full page was read although one member was stale")
		_, read, err = qm.DueHolds(ctx, "t", time.Now(), 3)
		require.NoError(t, err)
		assert.Equal(t, 2, read, "the stale member was dropped")
	})

	t.Run("Full lifecycle across buyers", func(t *testing.T) {
		qm, _ := newQM(t)
		require.NoError(t, qm.Seed(ctx, "t", 3, false))
		b1 := hold("t", "b1", "k1", 2)
		require.NoError(t, qm.Reserve(ctx, b1, 3, soon()))
		assert.ErrorIs(t, qm.Reserve(ctx, hold("t", "b2", "k2", 2), 3, soon()), cache.ErrQuotaInsufficient)
		_, err := qm.Release(ctx, b1)
		require.NoError(t, err)
		require.NoError(t, qm.Reserve(ctx, hold("t", "b2", "k2", 2), 3, soon()))
		a, _ := qm.Available(ctx, "t")
		assert.Equal(t, 1, a)
	})
}
