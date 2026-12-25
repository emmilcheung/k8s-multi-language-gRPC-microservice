package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// Ending a reservation touches two documents that cannot be written atomically:
// the ledger row (RESERVED to RELEASED or SOLD) and the ticket's counters. The
// row is changed first, so the counters can only lag behind it (too many units
// held, never too few), and a lost counter update must be found and applied
// exactly once. The marker that says "a counter change is owed" is a pending
// end on the ticket, written BEFORE the row changes, in the style of the pending
// holds:
//
//  1. ticket: push pendingEnds{token}. No counter changes, so nothing is
//     visible and an entry that is never used costs nothing.
//  2. ledger: RESERVED -> ended, recording endToken = token. The row's unique
//     transition makes exactly one attempt the one that ended it.
//  3. ticket: in ONE update, pull the entry and change the counters; the filter
//     requires the entry, so the counters change once however many callers,
//     replicas or recovery passes reach this step, and a late caller is a no-op.
//
// Every attempt has its own token. An entry whose attempt has not ended the row
// is resolved against the ledger without any clock: if the row is still
// RESERVED the attempt is fenced (see below, so a write that is still in flight
// can never end the row) and the entry is dropped; if the row was ended by this
// token the counters are applied; if another attempt (or an older replica) ended
// it the entry is dropped. A pushed entry never reappears after its end is complete,
// because an attempt only continues to step 2 once step 1 was acknowledged. Time
// only decides when recovery looks (pendingEndRetryAfter).
//
// The fence has a fixed size. An entry records the row's endEpoch as its attempt
// read it, and the transition matches only while endEpoch has not passed that
// value. Rejecting the attempt raises endEpoch above it, which also rejects
// every other attempt that read the same value; those fail and can be retried.
// Older replicas know only endAborted, a list of rejected tokens: their entries
// (no epoch) are still rejected by adding the token there, and the transition
// still excludes listed tokens, so their rejections bind this version too.

// pendingEndRetryAfter is how old a pending end must be before the reconciler
// looks at it. It is a politeness delay: fencing an attempt that is merely slow
// makes that one call fail, it never makes counters wrong.
const pendingEndRetryAfter = DefaultPendingHoldRetryAfter

const (
	// endsPerTicket caps the entries settled per ticket in one recovery pass.
	endsPerTicket = 100
	// endTicketsPerPass caps the tickets looked at in one recovery pass.
	endTicketsPerPass = 50
)

// pendingEnd is one element of the ticket document's pendingEnds array.
type pendingEnd struct {
	ID            string    `bson:"_id"` // per-attempt token
	ReservationID string    `bson:"reservationId"`
	Quantity      int       `bson:"quantity"`
	Sold          bool      `bson:"sold"` // true: the units become sold, false: they are released
	At            time.Time `bson:"at"`
	// Epoch is the row's endEpoch as the attempt read it; nil on entries written
	// by older replicas.
	Epoch *int64 `bson:"epoch,omitempty"`
}

// endOutcome is what resolveEnd learned about one pending end.
type endOutcome int

const (
	endApplied endOutcome = iota // this call changed the counters
	endAlreadyApplied
	endDropped // the attempt never ended the row; the entry was removed
)

// followUpContext returns the context for a follow-up write of an ended
// reservation: detached from the caller's cancellation, with its full time
// counted from the moment it is created, so a slow earlier step cannot use it up.
func (r *MongoTicketRepository) followUpContext(ctx context.Context) (context.Context, context.CancelFunc) {
	d := r.followUp
	if d <= 0 {
		d = postIncrementTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// endReservation is the shared body of ReleaseReservation and
// FinalizeReservation (target is RELEASED or SOLD).
func (r *MongoTicketRepository) endReservation(ctx context.Context, reservationID string, target ReservationStatus, orderID string) error {
	var row TicketReservation
	err := r.reservations.FindOne(ctx, bson.M{"_id": reservationID}).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ErrReservationNotFound
	}
	if err != nil {
		return fmt.Errorf("find reservation: %w", err)
	}
	if row.Status != ReservationStatusReserved {
		return r.replayEnd(ctx, &row, target)
	}

	// Step 1.
	token := uuid.NewString()
	entry := pendingEnd{ID: token, ReservationID: row.ID, Quantity: row.Quantity,
		Sold: target == ReservationStatusSold, At: time.Now().UTC(), Epoch: &row.EndEpoch}
	if _, pushErr := r.collection.UpdateOne(ctx, bson.M{"_id": row.TicketID},
		bson.M{"$push": bson.M{"pendingEnds": entry}}); pushErr != nil {
		// The entry may exist. This attempt stops here and never writes the row,
		// so it needs no fence: drop it. If the push lands later, recovery
		// resolves it.
		postCtx, postCancel := r.followUpContext(ctx)
		defer postCancel()
		if err := r.dropEnd(postCtx, row.TicketID, token); err != nil {
			r.log.Error("could not drop pending end; recovery will settle it",
				zap.String("ticketId", row.TicketID), zap.String("reservationId", row.ID), zap.Error(err))
		}
		return fmt.Errorf("record pending end: %w", pushErr)
	}

	// Step 2.
	set := bson.M{"status": target, "endToken": token, "updatedAt": time.Now().UTC()}
	if target == ReservationStatusSold {
		set["orderId"] = orderID
	}
	var ended TicketReservation
	err = r.reservations.FindOneAndUpdate(ctx,
		bson.M{"_id": reservationID, "status": ReservationStatusReserved,
			"endEpoch": bson.M{"$not": bson.M{"$gt": row.EndEpoch}}, "endAborted": bson.M{"$ne": token}},
		// A row never returns to RESERVED, so an ended one needs no token list.
		bson.M{"$set": set, "$unset": bson.M{"endAborted": ""}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&ended)
	if errors.Is(err, mongo.ErrNoDocuments) {
		// No match has two causes: another call ended the row, or this attempt
		// was fenced (endEpoch raised past the value it read, or its token in
		// endAborted) and the row may still be RESERVED. Our entry is settled
		// and the answer follows the row's state.
		postCtx, postCancel := r.followUpContext(ctx)
		defer postCancel()
		r.cleanUpEnd(postCtx, row.TicketID, entry)
		var now TicketReservation
		if findErr := r.reservations.FindOne(postCtx, bson.M{"_id": reservationID}).Decode(&now); findErr != nil {
			return fmt.Errorf("find reservation: %w", findErr)
		}
		if now.Status == ReservationStatusReserved {
			return fmt.Errorf("end reservation %s: attempt was fenced, retry", reservationID)
		}
		return r.replayEnd(ctx, &now, target)
	}
	if err != nil {
		// The transition may have been applied with the reply lost. Resolve it
		// now: it either fences the attempt or finds the row ended by it.
		postCtx, postCancel := r.followUpContext(ctx)
		defer postCancel()
		out, resErr := r.resolveEnd(postCtx, row.TicketID, entry)
		if resErr == nil && out != endDropped {
			r.dropHold(ctx, ledgerHold(&row))
			return nil // it did end, and the counters follow it
		}
		if resErr != nil {
			r.log.Error("could not resolve pending end after a failed transition; recovery will settle it",
				zap.String("ticketId", row.TicketID), zap.String("reservationId", row.ID), zap.Error(resErr))
		}
		return fmt.Errorf("update reservation to %s: %w", target, err)
	}

	// Step 3.
	postCtx, postCancel := r.followUpContext(ctx)
	defer postCancel()
	out, applyErr := r.applyEnd(postCtx, &ended)
	if applyErr != nil {
		// The row is ended and the entry stays: a retry or the reconciler applies it.
		if target == ReservationStatusSold {
			return fmt.Errorf("update ticket counters on finalize: %w", applyErr)
		}
		return fmt.Errorf("decrement ticket reserved counter on release: %w", applyErr)
	}

	switch {
	case target == ReservationStatusSold:
		// Availability is not restored: the units were permanently sold.
		r.dropHold(ctx, ledgerHold(&ended))
	case out == endApplied:
		r.releaseHold(ctx, ledgerHold(&ended))
	default:
		// Someone else applied the counters (and the reconciler rebuilds
		// availability from them), so only the buyer's entry is removed.
		r.dropHold(ctx, ledgerHold(&ended))
	}
	return nil
}

// replayEnd answers a call that finds the row already ended, as main does, and
// first settles the counter change that row may still be owed.
func (r *MongoTicketRepository) replayEnd(ctx context.Context, row *TicketReservation, target ReservationStatus) error {
	switch {
	case target == ReservationStatusReleased && row.Status == ReservationStatusSold,
		target == ReservationStatusSold && (row.Status == ReservationStatusReleased || row.Status == ReservationStatusExpired):
		return ErrReservationConflict
	}
	if row.EndToken != "" {
		postCtx, cancel := r.followUpContext(ctx)
		defer cancel()
		// Applying is a no-op when it was already done. Availability is left to
		// the reconciler: we cannot know who credited it.
		if _, err := r.applyEnd(postCtx, row); err != nil {
			return fmt.Errorf("settle counters of ended reservation: %w", err)
		}
	}
	return nil
}

// applyEnd changes the ticket's counters for a row ended by its endToken, once.
func (r *MongoTicketRepository) applyEnd(ctx context.Context, row *TicketReservation) (endOutcome, error) {
	inc := bson.M{"reserved": -row.Quantity, "version": 1}
	if row.Status == ReservationStatusSold {
		inc["sold"] = row.Quantity
	}
	res, err := r.collection.UpdateOne(ctx,
		bson.M{"_id": row.TicketID, "pendingEnds": bson.M{"$elemMatch": bson.M{"_id": row.EndToken}}},
		bson.M{
			"$pull": bson.M{"pendingEnds": bson.M{"_id": row.EndToken}},
			"$inc":  inc,
			"$set":  bson.M{"updatedAt": time.Now().UTC()},
		})
	if err != nil {
		return endAlreadyApplied, err
	}
	if res.MatchedCount == 0 {
		return endAlreadyApplied, nil
	}
	return endApplied, nil
}

// dropEnd removes an entry that no attempt can ever use. No counter changes.
func (r *MongoTicketRepository) dropEnd(ctx context.Context, ticketID, token string) error {
	_, err := r.collection.UpdateOne(ctx, bson.M{"_id": ticketID},
		bson.M{"$pull": bson.M{"pendingEnds": bson.M{"_id": token}}})
	return err
}

// cleanUpEnd resolves an entry after a failed step, logging instead of failing:
// the entry stays on the ticket and recovery resolves it.
func (r *MongoTicketRepository) cleanUpEnd(ctx context.Context, ticketID string, e pendingEnd) {
	if _, err := r.resolveEnd(ctx, ticketID, e); err != nil {
		r.log.Error("could not resolve pending end; recovery will settle it",
			zap.String("ticketId", ticketID), zap.String("reservationId", e.ReservationID), zap.Error(err))
	}
}

// resolveEnd settles the pending end e against the ledger, without relying
// on time or on knowing whether its creator is alive (see the comment at the top
// of this file). Every outcome removes the entry; the counters change only when
// the row was ended by this token, and then at most once.
func (r *MongoTicketRepository) resolveEnd(ctx context.Context, ticketID string, e pendingEnd) (endOutcome, error) {
	reservationID, token := e.ReservationID, e.ID
	fence := bson.M{"$addToSet": bson.M{"endAborted": token}}
	if e.Epoch != nil {
		fence = bson.M{"$max": bson.M{"endEpoch": *e.Epoch + 1}}
	}
	for attempt := 0; attempt < 3; attempt++ {
		var row TicketReservation
		err := r.reservations.FindOne(ctx, bson.M{"_id": reservationID}).Decode(&row)
		switch {
		case errors.Is(err, mongo.ErrNoDocuments):
			return endDropped, r.dropEnd(ctx, ticketID, token)
		case err != nil:
			return endDropped, fmt.Errorf("read reservation: %w", err)
		}
		switch {
		case row.Status == ReservationStatusReserved:
			// Fence: after this the attempt can never end the row.
			res, fenceErr := r.reservations.UpdateOne(ctx,
				bson.M{"_id": reservationID, "status": ReservationStatusReserved}, fence)
			if fenceErr != nil {
				return endDropped, fmt.Errorf("fence pending end: %w", fenceErr)
			}
			if res.MatchedCount > 0 {
				return endDropped, r.dropEnd(ctx, ticketID, token)
			}
			// The row changed under us: look again.
		case row.EndToken == token:
			return r.applyEnd(ctx, &row)
		default:
			return endDropped, r.dropEnd(ctx, ticketID, token)
		}
	}
	return endDropped, fmt.Errorf("pending end %s of reservation %s did not settle", token, reservationID)
}

// RecoverPendingEnds settles pending ends older than retryAfter on up to
// `tickets` tickets whose id is greater than `after`, at most endsPerTicket per
// ticket, and returns the id to continue from next time ("" after the last
// ticket, also when the ticket count is a multiple of tickets) and how many
// entries it resolved. Because the position advances
// whether or not a ticket's entries settled, a ticket that keeps failing cannot
// hold the tickets behind it back. Safety does not depend on retryAfter or on any
// clock.
func (r *MongoTicketRepository) RecoverPendingEnds(ctx context.Context, after string, tickets int, retryAfter time.Duration) (string, int, error) {
	if retryAfter <= 0 {
		retryAfter = pendingEndRetryAfter
	}
	if tickets <= 0 || tickets > endTicketsPerPass {
		tickets = endTicketsPerPass
	}
	cutoff := time.Now().UTC().Add(-retryAfter)
	filter := bson.M{"pendingEnds": bson.M{"$elemMatch": bson.M{"at": bson.M{"$lt": cutoff}}}}
	if after != "" {
		filter["_id"] = bson.M{"$gt": after}
	}
	cur, err := r.collection.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(tickets+1)).
		SetProjection(bson.M{"pendingEnds": 1}))
	if err != nil {
		return after, 0, fmt.Errorf("recover pending ends: list tickets: %w", err)
	}
	var docs []struct {
		ID          string       `bson:"_id"`
		PendingEnds []pendingEnd `bson:"pendingEnds"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return after, 0, fmt.Errorf("recover pending ends: decode: %w", err)
	}

	// One extra ticket was read only to know whether a further page exists.
	next := ""
	if len(docs) > tickets {
		docs = docs[:tickets]
		next = docs[tickets-1].ID
	}

	resolved := 0
	var firstErr error
	for _, d := range docs {
		n := 0
		for _, e := range d.PendingEnds {
			if !e.At.Before(cutoff) || n >= endsPerTicket {
				continue
			}
			n++
			if _, err := r.resolveEnd(ctx, d.ID, e); err != nil {
				r.log.Error("resolve pending end failed", zap.String("ticketId", d.ID),
					zap.String("reservationId", e.ReservationID), zap.Error(err))
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			resolved++
		}
	}
	return next, resolved, firstErr
}
