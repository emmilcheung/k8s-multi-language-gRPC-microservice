package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.uber.org/zap"
)

// LiveHoldRecheckAfter is how long an entry whose reservation is still active
// is left alone before it is looked at again. It only spaces out MongoDB reads;
// whether an entry may be removed is decided by the ledger, never by this delay.
const LiveHoldRecheckAfter = 30 * time.Minute

// BuyerHoldStats is what one RecoverBuyerHolds call did.
type BuyerHoldStats struct {
	Checked int // entries examined
	Removed int // entries removed from the buyer's count
	Kept    int // entries left because their reservation is active or the ledger could not say
}

// RecoverBuyerHolds checks up to limit due entries of a ticket's per-buyer Redis
// counts against the reservation ledger, one entry at a time:
//
//   - the ledger row carries the entry's token and is RESERVED: the units are
//     live, the entry stays;
//   - the row carries the token and has ended (released, sold, expired): the
//     Redis step that should have removed it was lost, so it is removed;
//   - the row belongs to another token: this attempt can never commit, removed;
//   - there is no row: the ledger fence (the same one pending-hold recovery
//     uses) is written under the reservation ID, so the attempt can never commit
//     afterwards, and then the entry is removed;
//   - the ledger cannot be read or fenced: the entry stays.
//
// Removal is by token and never touches availability (the reconciler
// recomputes it right after, from MongoDB), so it cannot affect another hold.
// Time only decides which entries are due; it never decides whether one may be
// removed. It is safe to run on several replicas at once and to be interrupted.
func (r *MongoTicketRepository) RecoverBuyerHolds(ctx context.Context, ticketID string, limit int) (BuyerHoldStats, error) {
	var st BuyerHoldStats
	rec, ok := r.quota.(cache.HoldRecovery)
	if !ok || r.quota == nil {
		return st, nil
	}
	holds, err := rec.DueHolds(ctx, ticketID, time.Now(), limit)
	if err != nil {
		return st, err
	}
	var firstErr error
	for _, h := range holds {
		st.Checked++
		remove, err := r.holdIsDead(ctx, h)
		if err != nil {
			r.log.Error("check buyer hold failed", zap.String("ticketId", ticketID),
				zap.String("reservationId", h.ReservationID), zap.Error(err))
			if firstErr == nil {
				firstErr = err
			}
		}
		if remove {
			// Finalize removes the entry and leaves availability alone.
			if _, err := r.quota.Finalize(ctx, h); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			st.Removed++
			continue
		}
		st.Kept++
		// Move it to the back of the index so entries that stay cannot starve
		// the ones behind them.
		after := LiveHoldRecheckAfter
		if err != nil {
			after = DefaultPendingHoldRetryAfter
		}
		if err := rec.DeferHold(ctx, h, time.Now().Add(after)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return st, firstErr
}

// holdIsDead reports whether the entry's units are certainly not owned by an
// active reservation or one that can still be created. On any doubt it returns
// false (and the error).
func (r *MongoTicketRepository) holdIsDead(ctx context.Context, h cache.Hold) (bool, error) {
	var row TicketReservation
	err := r.reservations.FindOne(ctx, bson.M{"_id": h.ReservationID}).Decode(&row)
	switch {
	case err == nil:
		return rowEndsHold(&row, h.Token), nil
	case errors.Is(err, mongo.ErrNoDocuments):
		outcome, status, fenceErr := r.fenceHold(ctx, h.TicketID, pendingHold{
			ID: h.Token, ReservationID: h.ReservationID, UserID: h.UserID, Quantity: h.Quantity,
		})
		switch outcome {
		case holdAborted:
			return true, nil
		case holdCommitted:
			return status != ReservationStatusReserved, nil
		}
		return false, fenceErr
	default:
		return false, fmt.Errorf("read reservation for buyer hold: %w", err)
	}
}

func rowEndsHold(row *TicketReservation, token string) bool {
	if row.HoldToken != token {
		return true // another attempt owns the ID; this one can never commit
	}
	return row.Status != ReservationStatusReserved
}
