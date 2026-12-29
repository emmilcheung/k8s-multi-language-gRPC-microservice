package repository

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const MaxCatalogPlans = 500
const CatalogGrace = 12 * time.Hour

// PricePattern is the stored price format. MongoDB and Go both read it: \z, unlike
// $, does not let a trailing newline through in MongoDB.
const PricePattern = `^[0-9]{1,15}(\.[0-9]{1,4})?\z`

// priceLimit is the lowest amount too high for a price. Rounded half up to cents it
// is 10000000000.00, one cent more than orders and price tiers hold: NUMERIC(12,2).
// The client and venue-service have the same limit.
const priceLimit = "9999999999.995"

// PriceRule tells an organizer what ValidPrice accepts.
const PriceRule = `price must be a decimal number from 0 to 9999999999.99 with up to 4 decimal places (e.g. "9.99")`

var priceRE = regexp.MustCompile(PricePattern)
var tooHigh, _ = new(big.Rat).SetString(priceLimit)

// ParsePrice reads a price as it may be stored, also one from before the limit.
func ParsePrice(raw string) (*big.Rat, bool) {
	if !priceRE.MatchString(raw) {
		return nil, false
	}
	return new(big.Rat).SetString(raw)
}

// ValidPrice reports whether an event can be sold at a price: orders can hold it.
func ValidPrice(raw string) bool {
	amount, ok := ParsePrice(raw)
	return ok && amount.Cmp(tooHigh) < 0
}

// priceBound is the stored price half a cent past a limit, below a minimum (side -1)
// or above a maximum (side 1). The amount a buyer sees is rounded half up to cents,
// so a minimum lets prices in from there, and a maximum up to there. A limit between
// two cents counts as the nearest cent inside the range.
func priceBound(limit float64, side int64) *big.Rat {
	bound, ok := new(big.Rat).SetString(strconv.FormatFloat(limit, 'f', -1, 64))
	if !ok { // NaN and infinities never come from a query
		return new(big.Rat)
	}
	bound.Mul(bound, big.NewRat(100*side, 1))
	bound.SetInt(new(big.Int).Div(bound.Num(), bound.Denom())) // rounds down
	bound.Add(bound, big.NewRat(1, 2))
	return bound.Mul(bound, big.NewRat(side, 100))
}

// InPriceRange reports whether the amount a buyer sees for price is within the limits.
// A price that cannot be read is inside no range.
func InPriceRange(price string, low, high *float64) bool {
	if low == nil && high == nil {
		return true
	}
	if !ValidPrice(price) {
		return false
	}
	amount, _ := ParsePrice(price)
	return (low == nil || amount.Cmp(priceBound(*low, -1)) >= 0) &&
		(high == nil || amount.Cmp(priceBound(*high, 1)) < 0)
}

// priceRange is InPriceRange as a MongoDB condition. Without limits it is ValidPrice.
func priceRange(low, high *float64) bson.M {
	bound := func(limit float64, side int64) bson.Decimal128 {
		d, _ := bson.ParseDecimal128(priceBound(limit, side).FloatString(3)) // a plain decimal always parses
		return d
	}
	// MongoDB may evaluate this before the pattern below, so it must not fail either.
	amount := bson.M{"$convert": bson.M{"input": "$price", "to": "decimal", "onError": nil, "onNull": nil}}
	limit, _ := bson.ParseDecimal128(priceLimit)
	bounds := bson.A{bson.M{"$lt": bson.A{amount, limit}}}
	if low != nil {
		bounds = append(bounds, bson.M{"$gte": bson.A{amount, bound(*low, -1)}})
	}
	if high != nil {
		bounds = append(bounds, bson.M{"$lt": bson.A{amount, bound(*high, 1)}})
	}
	return bson.M{"price": bson.M{"$regex": PricePattern}, "$expr": bson.M{"$and": bounds}}
}

// noStart is how an event stored without a start decodes, so both mean undated.
var noStart = time.Time{}

// InCatalogAt mirrors the Mongo predicate for hydrated relevance hits.
func (t *Ticket) InCatalogAt(now time.Time) bool {
	return now.IsZero() || t.Event == nil || t.Event.StartsAt.IsZero() || t.Event.StartsAt.After(now.Add(-CatalogGrace)) ||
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
			dated := bson.M{start: bson.M{"$type": "date", "$ne": noStart}}
			if p.SortValue != "" {
				ms, err := strconv.ParseInt(p.SortValue, 10, 64)
				if err != nil {
					return nil, err
				}
				at := time.UnixMilli(ms).UTC()
				dated = afterKey(start, at, p.SortID)
				dated[start] = bson.M{"$gte": at, "$ne": noStart}
			}
			var err error
			rows, err = find(dated, bson.D{{Key: start, Value: 1}, {Key: "_id", Value: 1}}, n)
			if err != nil || len(rows) == n {
				return rows, err
			}
		}
		undated := bson.M{start: bson.M{"$in": bson.A{nil, noStart}}}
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
		// Leave out a price that no order can have here, before the limit, so that one bad
		// record neither fails the query nor shortens a page.
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"$and": bson.A{filter, priceRange(nil, nil)}}}},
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
