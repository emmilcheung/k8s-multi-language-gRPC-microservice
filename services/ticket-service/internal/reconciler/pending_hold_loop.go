package reconciler

import (
	"context"
	"time"

	"github.com/acme/ticket-service/internal/repository"
	"go.uber.org/zap"
)

// RunPendingHoldRecovery settles abandoned pending holds on every interval
// until ctx is cancelled. It is the Redis-less counterpart of the reconciler:
// recovery only touches MongoDB and is safe on any number of replicas at once
// (each settlement is at-most-once), so it needs no leader lock. It does not
// sweep expired reservations, which without Redis is not done either.
// It runs one pass immediately, then returns when ctx is done.
func RunPendingHoldRecovery(ctx context.Context, rec PendingHoldRecoverer, interval time.Duration, log *zap.Logger) {
	if interval <= 0 {
		interval = DefaultInterval
	}
	pass := func() {
		n, err := rec.RecoverPendingHolds(ctx, repository.DefaultPendingHoldRetryAfter)
		switch {
		case err != nil:
			log.Error("pending hold recovery failed", zap.Error(err))
		case n > 0:
			log.Warn("settled pending holds", zap.Int("holds", n))
		}
	}
	pass()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}
