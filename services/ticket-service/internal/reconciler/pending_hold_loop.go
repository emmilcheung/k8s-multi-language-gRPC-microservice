package reconciler

import (
	"context"
	"time"

	"github.com/acme/ticket-service/internal/repository"
	"go.uber.org/zap"
)

// recoverPassReturns runs one bounded pass over the returns that are due.
func recoverPassReturns(ctx context.Context, rec PassReturnRecoverer, log *zap.Logger) {
	n, err := rec.RecoverPassReturns(ctx)
	if err != nil {
		log.Error("pass return recovery failed", zap.Error(err))
	}
	if n > 0 {
		log.Warn("returned places of refunded orders", zap.Int("orders", n))
	}
}

// RunPendingHoldRecovery settles abandoned pending holds on every interval
// until ctx is cancelled. It is the Redis-less counterpart of the reconciler:
// recovery only touches MongoDB and is safe on any number of replicas at once
// (each settlement is at-most-once), so it needs no leader lock. It does not
// sweep expired reservations, which without Redis is not done either. It also
// settles reservation ends whose counter update was lost, and returns places of
// refunded orders that are still owed.
// It runs one pass immediately, then returns when ctx is done.
func RunPendingHoldRecovery(ctx context.Context, rec PendingHoldRecoverer, interval time.Duration, log *zap.Logger) {
	if interval <= 0 {
		interval = DefaultInterval
	}
	ends, hasEnds := rec.(PendingEndRecoverer)
	returns, hasReturns := rec.(PassReturnRecoverer)
	endAfter := ""
	pass := func() {
		if hasEnds {
			next, n, err := ends.RecoverPendingEnds(ctx, endAfter, 0, repository.DefaultPendingHoldRetryAfter)
			if err != nil {
				log.Error("pending end recovery failed", zap.Error(err))
			}
			if n > 0 {
				log.Warn("settled pending reservation ends", zap.Int("ends", n))
			}
			if ctx.Err() == nil {
				endAfter = next
			}
		}
		if hasReturns {
			recoverPassReturns(ctx, returns, log)
		}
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
