package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// LiveHoldRecheckAfter is how long an entry whose reservation is still active
// is left alone before it is looked at again. It is shorter than any sensible
// reconcile interval, so every pass looks at every live entry (up to its work
// limits) and an entry whose release or finalize was lost is removed by the
// first pass after the loss (see the design document for the bound that
// includes a missed tick or a change of leader). Ledger rows are read in batches, which makes that
// affordable. It only spaces out reads; whether an entry may be removed is
// decided by the ledger, never by this delay.
const LiveHoldRecheckAfter = time.Minute

// BuyerHoldStats is what one RecoverBuyerHolds call did.
type BuyerHoldStats struct {
	// Checked is how many index members were read, including ones whose entry
	// was already gone. Callers use it, not the number of live entries, to tell
	// whether a full page was read and more may be due.
	Checked int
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
	holds, read, err := rec.DueHolds(ctx, ticketID, time.Now(), limit)
	st.Checked = read
	if err != nil {
		return st, err
	}
	rows, rowsErr := r.ledgerRows(ctx, holds)
	if rowsErr != nil {
		r.log.Error("read reservations for buyer holds failed", zap.String("ticketId", ticketID), zap.Error(rowsErr))
	}
	firstErr := rowsErr
	for _, h := range holds {
		var remove bool
		var err error
		switch {
		case rowsErr != nil:
			err = rowsErr // cannot tell: keep, retry soon
		default:
			remove, err = r.holdIsDead(ctx, h, rows[h.ReservationID])
		}
		if err != nil && !errors.Is(err, rowsErr) {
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
		// Move it behind the entries not yet looked at so entries that stay
		// cannot starve the ones behind them.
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

// ledgerRows reads the ledger rows of the given entries with one query per
// batch. A row that has ended never becomes active again, so acting on this
// read is safe; an entry with no row here is fenced one by one.
func (r *MongoTicketRepository) ledgerRows(ctx context.Context, holds []cache.Hold) (map[string]*TicketReservation, error) {
	ids := make([]string, 0, len(holds))
	for _, h := range holds {
		ids = append(ids, h.ReservationID)
	}
	cur, err := r.reservations.Find(ctx, bson.M{"_id": bson.M{"$in": ids}},
		options.Find().SetProjection(bson.M{"holdToken": 1, "status": 1}))
	if err != nil {
		return nil, fmt.Errorf("read reservations for buyer holds: %w", err)
	}
	var found []TicketReservation
	if err := cur.All(ctx, &found); err != nil {
		return nil, fmt.Errorf("read reservations for buyer holds: %w", err)
	}
	rows := make(map[string]*TicketReservation, len(found))
	for i := range found {
		rows[found[i].ID] = &found[i]
	}
	return rows, nil
}

// holdIsDead reports whether the entry's units are certainly not owned by an
// active reservation or one that can still be created. row is the entry's
// ledger row from the batch read, or nil if there was none. On any doubt it
// returns false (and the error).
func (r *MongoTicketRepository) holdIsDead(ctx context.Context, h cache.Hold, row *TicketReservation) (bool, error) {
	if row != nil {
		return rowEndsHold(row, h.Token), nil
	}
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
}

func rowEndsHold(row *TicketReservation, token string) bool {
	if row.HoldToken != token {
		return true // another attempt owns the ID; this one can never commit
	}
	return row.Status != ReservationStatusReserved
}
