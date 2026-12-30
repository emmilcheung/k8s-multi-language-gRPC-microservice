package cache

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRedisQuotaReturn(t *testing.T) {
	ctx := context.Background()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	quota := NewRedisQuotaManager(client)

	// An absent counter stays absent, for the reconciler to seed.
	require.NoError(t, quota.Return(ctx, "tk", 3, 10))
	_, err = quota.Available(ctx, "tk")
	require.ErrorIs(t, err, ErrKeyNotInitialised)

	for _, tc := range []struct {
		name                              string
		before, quantity, ceiling, wanted int
	}{
		{"credits the places", 2, 3, 5, 5},
		{"leaves a buyer's debit in place", 1, 3, 5, 4},
		{"tops up to what is free", 4, 3, 5, 5},
		{"already counted by a reseed", 5, 3, 5, 5},
		{"never lowers", 7, 3, 5, 7},
		{"nothing is free", 0, 3, -2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, quota.Seed(ctx, "tk", tc.before, true))
			require.NoError(t, quota.Return(ctx, "tk", tc.quantity, tc.ceiling))
			got, err := quota.Available(ctx, "tk")
			require.NoError(t, err)
			require.Equal(t, tc.wanted, got)
		})
	}
}
