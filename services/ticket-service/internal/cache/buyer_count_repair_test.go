package cache_test

import (
	"context"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRepairRig(t *testing.T) (*cache.RedisQuotaManager, *miniredis.Miniredis) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close(); mr.Close() })
	qm := cache.NewRedisQuotaManager(client)
	require.NoError(t, qm.Seed(context.Background(), "t1", 100, true))
	return qm, mr
}

func buyerCount(t *testing.T, qm *cache.RedisQuotaManager, ticket, user string) int {
	t.Helper()
	n := -1
	require.NoError(t, qm.ForEachBuyerCount(context.Background(), func(c cache.BuyerCount) error {
		if c.TicketID == ticket && c.UserID == user {
			n = c.Reserved
		}
		return nil
	}))
	return n
}

func TestRepairBuyerCount_ShouldRefuse_WhileCounterWasTouchedRecently(t *testing.T) {
	qm, mr := newRepairRig(t)
	ctx := context.Background()
	require.NoError(t, qm.Reserve(ctx, "t1", "u1", 2, 5)) // debit with no ledger row yet

	changed, err := qm.RepairBuyerCount(ctx, "t1", "u1", 2, 0)
	require.NoError(t, err)
	assert.False(t, changed, "an in-flight hold's units must not be dropped")
	assert.Equal(t, 2, buyerCount(t, qm, "t1", "u1"))

	mr.FastForward(cache.BuyerSettleWindow + time.Second)
	changed, err = qm.RepairBuyerCount(ctx, "t1", "u1", 2, 1)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, 1, buyerCount(t, qm, "t1", "u1"))
}

func TestRepairBuyerCount_ShouldRefuse_WhenCounterChangedSinceObserved(t *testing.T) {
	qm, mr := newRepairRig(t)
	ctx := context.Background()
	require.NoError(t, qm.Reserve(ctx, "t1", "u1", 2, 5))
	mr.FastForward(cache.BuyerSettleWindow + time.Second)

	changed, err := qm.RepairBuyerCount(ctx, "t1", "u1", 1, 0) // stale observation
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, 2, buyerCount(t, qm, "t1", "u1"))
}

func TestRepairBuyerCount_ShouldNeverRaise_AndBeIdempotent(t *testing.T) {
	qm, mr := newRepairRig(t)
	ctx := context.Background()
	require.NoError(t, qm.Reserve(ctx, "t1", "u1", 2, 5))
	mr.FastForward(cache.BuyerSettleWindow + time.Second)

	changed, err := qm.RepairBuyerCount(ctx, "t1", "u1", 2, 3)
	require.NoError(t, err)
	assert.False(t, changed, "a ledger total above the counter is never applied")

	changed, err = qm.RepairBuyerCount(ctx, "t1", "u1", 2, 1)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = qm.RepairBuyerCount(ctx, "t1", "u1", 2, 1) // replay
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, 1, buyerCount(t, qm, "t1", "u1"))
}

func TestRepairBuyerCount_ShouldRefuse_AfterReleaseOrFinalizeTouch(t *testing.T) {
	qm, mr := newRepairRig(t)
	ctx := context.Background()
	require.NoError(t, qm.Reserve(ctx, "t1", "u1", 3, 5))
	mr.FastForward(cache.BuyerSettleWindow + time.Second)
	require.NoError(t, qm.Finalize(ctx, "t1", "u1", 1)) // counter 2, touched

	changed, err := qm.RepairBuyerCount(ctx, "t1", "u1", 2, 0)
	require.NoError(t, err)
	assert.False(t, changed)

	mr.FastForward(cache.BuyerSettleWindow + time.Second)
	require.NoError(t, qm.Release(ctx, "t1", "u1", 1)) // counter 1, touched
	changed, err = qm.RepairBuyerCount(ctx, "t1", "u1", 1, 0)
	require.NoError(t, err)
	assert.False(t, changed)
}

func TestForEachBuyerCount_ShouldParseTicketAndUser_WhenUserIDContainsColon(t *testing.T) {
	qm, _ := newRepairRig(t)
	require.NoError(t, qm.Reserve(context.Background(), "t1", "tenant:u1", 1, 5))
	assert.Equal(t, 1, buyerCount(t, qm, "t1", "tenant:u1"))
}
