package repository

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const MaxCatalogPlans = 500
const CatalogGrace = 12 * time.Hour

// InCatalogAt mirrors the Mongo predicate for hydrated relevance hits.
func (t *Ticket) InCatalogAt(now time.Time) bool {
	return now.IsZero() || t.Event == nil || t.Event.StartsAt.After(now.Add(-CatalogGrace)) ||
		(t.Event.EndsAt != nil && t.Event.EndsAt.After(now))
}

func afterKey(field string, value any, id string) bson.M {
	return bson.M{"$or": bson.A{
		bson.M{field: bson.M{"$gt": value}},
		bson.M{field: value, "_id": bson.M{"$gt": id}},
	}}
}

func (r *MongoTicketRepository) sortedTickets(ctx context.Context, filter bson.M, p PaginationParams, n int) ([]*Ticket, error) {
	find := func(extra bson.M, order bson.D, limit int) ([]*Ticket, error) {
		cursor, err := r.collection.Find(ctx, bson.M{"$and": bson.A{filter, extra}}, options.Find().SetSort(order).SetLimit(int64(limit)))
		if err != nil {
			return nil, err
		}
		var rows []*Ticket
		err = cursor.All(ctx, &rows)
		return rows, err
	}
	byID := bson.D{{Key: "_id", Value: 1}}
	switch p.Sort {
	case "DATE":
		// MongoDB sorts null first. Finish the dated range before reading undated rows.
		var rows []*Ticket
		const start = "event.starts_at"
		if p.SortValue != "-" {
			dated := bson.M{start: bson.M{"$type": "date"}}
			if p.SortValue != "" {
				ms, err := strconv.ParseInt(p.SortValue, 10, 64)
				if err != nil {
					return nil, err
				}
				at := time.UnixMilli(ms).UTC()
				dated = afterKey(start, at, p.SortID)
				dated[start] = bson.M{"$gte": at}
			}
			var err error
			rows, err = find(dated, bson.D{{Key: start, Value: 1}, {Key: "_id", Value: 1}}, n)
			if err != nil || len(rows) == n {
				return rows, err
			}
		}
		undated := bson.M{start: nil}
		if p.SortValue == "-" {
			undated["_id"] = bson.M{"$gt": p.SortID}
		}
		last, err := find(undated, byID, n-len(rows))
		return append(rows, last...), err
	case "PRICE":
		if p.LinkedOnly {
			return find(bson.M{"seatingPlanId": bson.M{"$nin": bson.A{nil, ""}}}, byID, MaxCatalogPlans+1)
		}
		filter["seatingPlanId"] = bson.M{"$in": bson.A{nil, ""}}
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: filter}},
			{{Key: "$addFields", Value: bson.M{"amount": bson.M{"$toDecimal": "$price"}}}},
		}
		if p.SortValue != "" {
			amount, err := bson.ParseDecimal128(p.SortValue)
			if err != nil {
				return nil, err
			}
			pipeline = append(pipeline, bson.D{{Key: "$match", Value: afterKey("amount", amount, p.SortID)}})
		}
		pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.D{{Key: "amount", Value: 1}, {Key: "_id", Value: 1}}}}, bson.D{{Key: "$limit", Value: n}})
		cursor, err := r.collection.Aggregate(ctx, pipeline)
		if err != nil {
			return nil, err
		}
		var rows []*Ticket
		err = cursor.All(ctx, &rows)
		return rows, err
	default:
		return nil, fmt.Errorf("unknown ticket order %q", p.Sort)
	}
}
