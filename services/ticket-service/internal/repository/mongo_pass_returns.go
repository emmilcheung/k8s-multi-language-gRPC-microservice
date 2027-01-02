package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// A refunded order gives back the places it bought, except those already used to
// enter. The notice is kept in ticket_returns, one document per order, because
// it can arrive before the reservation is SOLD. Whoever sees both the notice and
// the SOLD row settles it: the consumer, FinalizeReservation, or a recovery pass.
//
// The return spans the ledger row and the ticket, which cannot be written
// atomically, so it follows the pending ends (mongo_reservation_end.go):
//
//  1. ticket: push pendingReturns{token}. No counter changes.
//  2. ledger: record returnToken and returnQuantity on the SOLD row. Only one
//     attempt can, and the quantity is fixed from then on.
//  3. ticket: in ONE update that requires the row's token, pull the entry and
//     lower sold, so the count goes down once however many callers get here.
//
// The row stays SOLD: older replicas reject any other status. An attempt that
// does not get step 2 raises the row's returnEpoch above the value it read before
// it drops its entry, so its write can never land later.
//
// Redis is credited only by the call whose own step 3 changed the ticket. Every
// other doubt leaves availability low until the reconciler recomputes it.

const (
	// returnsPerPass caps the notices looked at in one recovery pass.
	returnsPerPass = 100
	// returnRecheck is the first wait before recovery looks at a notice again; it
	// doubles up to returnRecheckMax.
	returnRecheck    = 30 * time.Second
	returnRecheckMax = time.Hour
	// returnGiveUpAfter stops the periodic checks of a notice whose order never
	// sold anything here (seated orders, orders without a reservation). The
	// notice is kept, and FinalizeReservation still honours it.
	returnGiveUpAfter = 7 * 24 * time.Hour
)

// passReturn is one document of ticket_returns.
type passReturn struct {
	OrderID      string    `bson:"_id"`
	UsedQuantity int       `bson:"usedQuantity"`
	UsedUnknown  bool      `bson:"usedUnknown"`
	ReceivedAt   time.Time `bson:"receivedAt"`
	// CheckAt is when recovery looks next; absent once settled or given up.
	CheckAt *time.Time `bson:"checkAt,omitempty"`
	Tries   int        `bson:"tries,omitempty"`
	DoneAt  *time.Time `bson:"doneAt,omitempty"`
}

// pendingReturn is one element of the ticket document's pendingReturns array.
type pendingReturn struct {
	ID            string `bson:"_id"` // per-attempt token
	ReservationID string `bson:"reservationId"`
}

func ensureReturnIndexes(ctx context.Context, coll *mongo.Collection) error {
	_, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "checkAt", Value: 1}},
		Options: options.Index().SetName("idx_checkAt").SetSparse(true),
	})
	return err
}

// OnPlacesReturned sets what runs after a return may have changed a ticket's
// sold count. The caching decorator uses it to drop its entries. It must be set
// before the repository is used.
func (r *MongoTicketRepository) OnPlacesReturned(fn func(ctx context.Context, ticketID string)) {
	r.onReturn = fn
}

// RecordPassesRevoked stores that the order's passes were revoked, usedQuantity
// of them after they had been used to enter, and returns the order's other
// places if it can already. The first notice of an order is the one that counts.
// usedUnknown means the used passes cannot be told apart, so nothing is returned.
func (r *MongoTicketRepository) RecordPassesRevoked(ctx context.Context, orderID string, usedQuantity int, usedUnknown bool) error {
	orderID = strings.ToLower(orderID)
	now := time.Now().UTC()
	var rec passReturn
	err := r.returns.FindOneAndUpdate(ctx, bson.M{"_id": orderID},
		bson.M{"$setOnInsert": bson.M{"usedQuantity": usedQuantity, "usedUnknown": usedUnknown,
			"receivedAt": now, "checkAt": now.Add(returnRecheck)}},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&rec)
	if err != nil {
		return fmt.Errorf("record revoked passes: %w", err)
	}
	if rec.UsedQuantity != usedQuantity || rec.UsedUnknown != usedUnknown {
		r.log.Warn("revoked passes notice differs from the first one of this order; the first one stands",
			zap.String("orderId", orderID))
	}
	if rec.DoneAt != nil {
		return nil
	}
	if _, err := r.settleReturn(ctx, &rec); err != nil {
		return fmt.Errorf("return places of order %s: %w", orderID, err)
	}
	return nil
}

// returnAfterSale settles a notice that arrived before the order's reservation
// was SOLD. It never fails the finalise: the recovery pass settles what is left.
func (r *MongoTicketRepository) returnAfterSale(ctx context.Context, orderID string) {
	ctx, cancel := r.followUpContext(ctx)
	defer cancel()
	orderID = strings.ToLower(orderID)
	var rec passReturn
	err := r.returns.FindOne(ctx, bson.M{"_id": orderID, "doneAt": bson.M{"$exists": false}}).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return
	}
	if err == nil {
		_, err = r.settleReturn(ctx, &rec)
	}
	if err != nil {
		r.log.Error("could not return refunded places; recovery will",
			zap.String("orderId", orderID), zap.Error(err))
	}
}

// settleReturn returns the places of rec's order and marks rec done. It reports
// false with no error when the order has no SOLD reservation (yet).
func (r *MongoTicketRepository) settleReturn(ctx context.Context, rec *passReturn) (bool, error) {
	var row TicketReservation
	err := r.reservations.FindOne(ctx, bson.M{"orderId": rec.OrderID, "status": ReservationStatusSold}).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find sold reservation: %w", err)
	}
	// The sale must be counted before any of it is taken back.
	if row.EndToken != "" {
		if _, err := r.applyEnd(ctx, &row); err != nil {
			return false, fmt.Errorf("count the sale: %w", err)
		}
	}

	if row.ReturnToken == "" {
		quantity := row.Quantity - rec.UsedQuantity
		if rec.UsedUnknown || quantity < 0 {
			r.log.Warn("no places returned: the used passes of the order cannot be matched to what it bought",
				zap.String("orderId", rec.OrderID), zap.String("reservationId", row.ID),
				zap.Bool("usedUnknown", rec.UsedUnknown))
			quantity = 0
		}
		if quantity == 0 {
			return true, r.finishReturn(ctx, rec.OrderID)
		}
		if err := r.claimReturn(ctx, &row, quantity); err != nil {
			return false, err
		}
	}
	if err := r.applyReturn(ctx, &row); err != nil {
		return false, err
	}
	return true, r.finishReturn(ctx, rec.OrderID)
}

// claimReturn runs steps 1 and 2 and leaves row as the ledger has it, with the
// token and quantity of whichever attempt recorded them.
func (r *MongoTicketRepository) claimReturn(ctx context.Context, row *TicketReservation, quantity int) error {
	token := uuid.NewString()
	if _, err := r.collection.UpdateOne(ctx, bson.M{"_id": row.TicketID},
		bson.M{"$push": bson.M{"pendingReturns": pendingReturn{ID: token, ReservationID: row.ID}}}); err != nil {
		// This attempt never writes the row, so its entry can simply go.
		r.dropReturn(ctx, row.TicketID, token)
		return fmt.Errorf("record pending return: %w", err)
	}

	id, epoch := row.ID, row.ReturnEpoch
	err := r.reservations.FindOneAndUpdate(ctx,
		bson.M{"_id": id, "status": ReservationStatusSold, "returnToken": bson.M{"$exists": false},
			"returnEpoch": bson.M{"$not": bson.M{"$gt": epoch}}},
		bson.M{"$set": bson.M{"returnToken": token, "returnQuantity": quantity, "updatedAt": time.Now().UTC()}},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(row)
	if err == nil {
		return nil
	}

	// No match, or no answer. Fence the attempt, then see what the row says.
	postCtx, cancel := r.followUpContext(ctx)
	defer cancel()
	if _, fenceErr := r.reservations.UpdateOne(postCtx,
		bson.M{"_id": id, "returnToken": bson.M{"$exists": false}},
		bson.M{"$max": bson.M{"returnEpoch": epoch + 1}}); fenceErr != nil {
		return fmt.Errorf("record return on reservation: %w", errors.Join(err, fenceErr))
	}
	var now TicketReservation
	if findErr := r.reservations.FindOne(postCtx, bson.M{"_id": id}).Decode(&now); findErr != nil {
		return fmt.Errorf("record return on reservation: %w", errors.Join(err, findErr))
	}
	if now.ReturnToken != token {
		r.dropReturn(ctx, row.TicketID, token)
	}
	if now.ReturnToken == "" {
		return fmt.Errorf("record return on reservation %s: %w", id, err)
	}
	*row = now
	return nil
}

// applyReturn is step 3 for a row that carries a return token.
func (r *MongoTicketRepository) applyReturn(ctx context.Context, row *TicketReservation) error {
	ctx, cancel := r.followUpContext(ctx)
	defer cancel()
	// The count may have changed even if the reply is lost.
	if r.onReturn != nil {
		defer r.onReturn(ctx, row.TicketID)
	}

	entry := bson.M{"_id": row.TicketID, "pendingReturns._id": row.ReturnToken}
	var t Ticket
	err := r.collection.FindOneAndUpdate(ctx,
		bson.M{"_id": row.TicketID, "pendingReturns._id": row.ReturnToken, "sold": bson.M{"$gte": row.ReturnQuantity}},
		bson.M{
			"$pull": bson.M{"pendingReturns": bson.M{"reservationId": row.ID}},
			"$inc":  bson.M{"sold": -row.ReturnQuantity, "version": 1},
			"$set":  bson.M{"updatedAt": time.Now().UTC()},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		owed, countErr := r.collection.CountDocuments(ctx, entry)
		if countErr != nil {
			return fmt.Errorf("check pending return: %w", countErr)
		}
		if owed > 0 {
			return fmt.Errorf("sold count of ticket %s is below the quantity to return", row.TicketID)
		}
		return nil // already applied
	}
	if err != nil {
		return fmt.Errorf("lower sold count: %w", err)
	}

	if r.quota != nil {
		if err := r.quota.Return(ctx, t.ID, row.ReturnQuantity, t.Quota-t.Reserved-t.Sold); err != nil {
			r.log.Warn("could not credit returned places in Redis; the reconciler will",
				zap.String("ticketId", t.ID), zap.Error(err))
		}
	}
	return nil
}

// dropReturn removes an entry no row carries. A failure only leaves an entry
// that the return of the same reservation removes later.
func (r *MongoTicketRepository) dropReturn(ctx context.Context, ticketID, token string) {
	ctx, cancel := r.followUpContext(ctx)
	defer cancel()
	if _, err := r.collection.UpdateOne(ctx, bson.M{"_id": ticketID},
		bson.M{"$pull": bson.M{"pendingReturns": bson.M{"_id": token}}}); err != nil {
		r.log.Warn("could not drop unused pending return", zap.String("ticketId", ticketID), zap.Error(err))
	}
}

func (r *MongoTicketRepository) finishReturn(ctx context.Context, orderID string) error {
	ctx, cancel := r.followUpContext(ctx)
	defer cancel()
	if _, err := r.returns.UpdateOne(ctx, bson.M{"_id": orderID},
		bson.M{"$set": bson.M{"doneAt": time.Now().UTC()}, "$unset": bson.M{"checkAt": ""}}); err != nil {
		return fmt.Errorf("mark places returned: %w", err)
	}
	return nil
}

// RecoverPassReturns settles the notices that are due, oldest first and at most
// returnsPerPass of them, and returns how many it settled. One that cannot be
// settled yet is moved back with a doubling wait, so it cannot hold up the rest.
func (r *MongoTicketRepository) RecoverPassReturns(ctx context.Context) (int, error) {
	cur, err := r.returns.Find(ctx, bson.M{"checkAt": bson.M{"$lte": time.Now().UTC()}},
		options.Find().SetSort(bson.D{{Key: "checkAt", Value: 1}}).SetLimit(returnsPerPass))
	if err != nil {
		return 0, fmt.Errorf("recover pass returns: list: %w", err)
	}
	var due []passReturn
	if err := cur.All(ctx, &due); err != nil {
		return 0, fmt.Errorf("recover pass returns: decode: %w", err)
	}

	settled := 0
	var firstErr error
	for i := range due {
		rec := &due[i]
		done, err := r.settleReturn(ctx, rec)
		if done && err == nil {
			settled++
			continue
		}
		if ctx.Err() != nil {
			return settled, ctx.Err()
		}
		if err != nil {
			r.log.Error("could not return refunded places", zap.String("orderId", rec.OrderID), zap.Error(err))
			if firstErr == nil {
				firstErr = err
			}
		}
		if deferErr := r.deferReturn(ctx, rec, err == nil); deferErr != nil && firstErr == nil {
			firstErr = deferErr
		}
	}
	return settled, firstErr
}

// deferReturn moves a notice's next check; nothingSold says that no reservation
// of the order is SOLD.
func (r *MongoTicketRepository) deferReturn(ctx context.Context, rec *passReturn, nothingSold bool) error {
	now := time.Now().UTC()
	wait := returnRecheckMax
	if rec.Tries < 7 {
		wait = min(returnRecheck<<rec.Tries, returnRecheckMax)
	}
	update := bson.M{"$set": bson.M{"checkAt": now.Add(wait)}, "$inc": bson.M{"tries": 1}}
	if nothingSold && now.Sub(rec.ReceivedAt) > returnGiveUpAfter {
		update = bson.M{"$unset": bson.M{"checkAt": ""}}
	}
	// Only a notice that still waits, so a settled one is never revived.
	if _, err := r.returns.UpdateOne(ctx,
		bson.M{"_id": rec.OrderID, "checkAt": bson.M{"$exists": true}}, update); err != nil {
		return fmt.Errorf("defer pass return: %w", err)
	}
	return nil
}
