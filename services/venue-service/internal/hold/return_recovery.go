package hold

import (
	"context"
	"time"

	"github.com/acme/venue-service/internal/repository"
	"go.uber.org/zap"
)

// ReturnRecovery finishes returns of refunded orders' places that could not be
// completed when their revocation arrived.
type ReturnRecovery struct {
	repo     repository.ReservationRepository
	interval time.Duration
	settle   time.Duration
	log      *zap.Logger
}

// NewReturnRecovery creates a ReturnRecovery that runs every interval and keeps
// repeating a return's Redis write until settle has passed.
func NewReturnRecovery(repo repository.ReservationRepository, interval, settle time.Duration, log *zap.Logger) *ReturnRecovery {
	return &ReturnRecovery{repo: repo, interval: interval, settle: settle, log: log}
}

// Start runs the loop until ctx is cancelled.
func (s *ReturnRecovery) Start(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.repo.FinishOrderReturns(ctx, s.settle, nil); err != nil {
				s.log.Warn("order return recovery failed", zap.Error(err))
			}
		}
	}
}
