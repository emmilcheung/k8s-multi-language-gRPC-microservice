//go:build integration

package cache_test

import (
	"context"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestQuotaManager_RealRedis runs the same suite against a real Redis server,
// because the Lua scripts must behave the same outside miniredis.
func TestQuotaManager_RealRedis(t *testing.T) {
	ctx := context.Background()
	// The module waits 10s for Redis, which a busy runner can exceed.
	ctr, err := tcredis.Run(ctx, "redis:7-alpine",
		testcontainers.WithWaitStrategyAndDeadline(time.Minute,
			wait.ForListeningPort("6379/tcp"), wait.ForLog("Ready to accept connections")),
		testcontainers.WithLabels(map[string]string{"owner": "buyer-hold-tests"}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	uri, err := ctr.ConnectionString(ctx)
	require.NoError(t, err)
	opts, err := redis.ParseURL(uri)
	require.NoError(t, err)
	client := redis.NewClient(opts)
	t.Cleanup(func() { _ = client.Close() })

	runQuotaSuite(t, func(t *testing.T) (*cache.RedisQuotaManager, *redis.Client) {
		require.NoError(t, client.FlushAll(ctx).Err())
		return cache.NewRedisQuotaManager(client), client
	})
}
