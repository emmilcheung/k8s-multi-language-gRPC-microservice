package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/search"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"go.uber.org/zap"
)

const maxOrderedHits = 1000

var ErrCatalogCursor = errors.New("invalid cursor for this order")
var ErrCatalogLimit = errors.New("too many matches to order")

type CatalogRow struct {
	Ticket *repository.Ticket
	Cursor string
	amount *big.Rat
}

// OrderedTickets uses the index for membership only. The cursor pins that
// choice across pages; only an initial search can fall back to title matching.
func (s *TicketService) OrderedTickets(ctx context.Context, p repository.PaginationParams) ([]CatalogRow, bool, error) {
	prefix := "d1"
	if p.Sort == "PRICE" {
		prefix = "p1"
	} else if p.Sort != "DATE" {
		return nil, false, ErrCatalogCursor
	}
	source := "m"
	if p.After != "" {
		parts := strings.Split(p.After, ":")
		if len(parts) != 4 || parts[0] != prefix || (parts[1] != "m" && parts[1] != "o") || parts[3] == "" {
			return nil, false, ErrCatalogCursor
		}
		source, p.SortValue, p.SortID = parts[1], parts[2], parts[3]
		if p.Sort == "PRICE" {
			if !ValidPrice(p.SortValue) {
				return nil, false, ErrCatalogCursor
			}
		} else if p.SortValue != "-" {
			if _, err := strconv.ParseInt(p.SortValue, 10, 64); err != nil {
				return nil, false, ErrCatalogCursor
			}
		}
	}
	if source == "o" && (s.searchClient == nil || p.Search == "") {
		return nil, false, errors.New("cannot continue indexed search")
	}
	if s.searchClient != nil && p.Search != "" && (p.After == "" || source == "o") {
		hits, err := s.searchClient.Query(ctx, search.QueryParams{
			MembershipOnly: true, Search: p.Search, Category: p.Category, Limit: maxOrderedHits + 1,
		})
		if err != nil && source == "o" {
			return nil, false, err
		}
		if err == nil {
			if len(hits) > maxOrderedHits {
				return nil, false, ErrCatalogLimit
			}
			if len(hits) == 0 {
				return nil, false, nil
			}
			source = "o"
			p.MatchIDs = make([]string, len(hits))
			for i, h := range hits {
				p.MatchIDs[i] = h.ID
			}
			p.Search = ""
		}
	}
	if p.Limit <= 0 {
		p.Limit = 20
	}
	limit := min(p.Limit, 100)
	p.Limit = limit + 1
	tickets, err := s.repo.FindAll(ctx, p)
	if err != nil {
		return nil, false, err
	}
	key := prefix + ":" + source + ":"
	var rows []CatalogRow
	if p.Sort == "DATE" {
		for _, t := range tickets {
			value := "-"
			if t.Event != nil && !t.Event.StartsAt.IsZero() {
				value = strconv.FormatInt(t.Event.StartsAt.UnixMilli(), 10)
			}
			rows = append(rows, CatalogRow{Ticket: t, Cursor: key + value + ":" + t.ID})
		}
	} else {
		rows, err = s.priceRows(ctx, p, key, tickets)
		if err != nil {
			return nil, false, err
		}
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	return rows, more, nil
}

func catalogAmount(raw string) (*big.Rat, error) {
	if !ValidPrice(raw) {
		return nil, fmt.Errorf("invalid catalog amount %q", raw)
	}
	n, _ := new(big.Rat).SetString(raw)
	return n, nil
}

// lowestOffer picks the lowest price on sale: a section price, or the ticket price
// when a section without its own price is open.
func lowestOffer(o *venuev1.PlanOffer, ticketPrice string) (string, error) {
	price := o.LowestZonePrice
	if !o.SellsAtEventPrice {
		return price, nil
	}
	base, err := catalogAmount(ticketPrice)
	if err != nil || price == "" {
		return ticketPrice, err
	}
	zone, err := catalogAmount(price)
	if err != nil {
		return "", err
	}
	if base.Cmp(zone) < 0 {
		price = ticketPrice
	}
	return price, nil
}

func (s *TicketService) priceRows(ctx context.Context, p repository.PaginationParams, prefix string, plain []*repository.Ticket) ([]CatalogRow, error) {
	p.LinkedOnly = true
	linked, err := s.repo.FindAll(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(linked) > repository.MaxCatalogPlans {
		return nil, ErrCatalogLimit
	}
	offers := map[string]*venuev1.PlanOffer{}
	if len(linked) > 0 {
		client, ok := s.venueServiceClient.(offerClient)
		if !ok {
			return nil, ErrVenueServiceUnavailable
		}
		req := &venuev1.ListPlanOffersRequest{}
		for _, t := range linked {
			req.PlanIds = append(req.PlanIds, t.SeatingPlanID)
		}
		resp, err := client.ListPlanOffers(ctx, req)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, ErrVenueServiceUnavailable
		}
		for _, o := range resp.Offers {
			offers[o.PlanId] = o
		}
	}
	var after *big.Rat
	if p.SortValue != "" {
		after, err = catalogAmount(p.SortValue)
		if err != nil {
			return nil, err
		}
	}
	rows := make([]CatalogRow, 0, len(plain)+len(linked))
	for _, t := range append(plain, linked...) {
		price, err := t.Price, error(nil)
		if t.SeatingPlanID != "" {
			o := offers[t.SeatingPlanID]
			if o == nil {
				continue
			}
			price, err = lowestOffer(o, t.Price)
		}
		var value *big.Rat
		if err == nil {
			value, err = catalogAmount(price)
		}
		if err != nil {
			// One bad record loses its own place, not the whole order.
			s.log.Warn("leaving a ticket out of price order", zap.String("ticketId", t.ID), zap.Error(err))
			continue
		}
		// Limits arrive as floats, so round the price the same way: 19.99 is within 19.99.
		amount, _ := value.Float64()
		if (p.MinPrice != nil && amount < *p.MinPrice) || (p.MaxPrice != nil && amount > *p.MaxPrice) {
			continue
		}
		if after != nil && (value.Cmp(after) < 0 || (value.Cmp(after) == 0 && t.ID <= p.SortID)) {
			continue
		}
		rows = append(rows, CatalogRow{Ticket: t, Cursor: prefix + price + ":" + t.ID, amount: value})
	}
	slices.SortFunc(rows, func(a, b CatalogRow) int {
		return cmp.Or(a.amount.Cmp(b.amount), strings.Compare(a.Ticket.ID, b.Ticket.ID))
	})
	return rows, nil
}
