package cache_test

import (
	"testing"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// newTestQuotaManager returns a RedisQuotaManager on its own miniredis.
func newTestQuotaManager(t *testing.T) (*cache.RedisQuotaManager, *redis.Client) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = client.Close()
		mr.Close()
	})
	return cache.NewRedisQuotaManager(client), client
}

func TestQuotaManager_Miniredis(t *testing.T) {
	runQuotaSuite(t, newTestQuotaManager)
}
